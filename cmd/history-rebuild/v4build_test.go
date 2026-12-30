package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history"
)

// v4CheckAnswers opens the index as the services do and compares every message-id of the fixture
func v4CheckAnswers(t *testing.T, fx *v3Fixture) {
	t.Helper()
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.HistoryDir = fx.hd
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if h.IsV3() {
		t.Fatal("still a v3 index")
	}
	for mid, w := range fx.want {
		want := []int64{}
		for _, l := range w.locs {
			want = append(want, l.GroupID)
		}
		got, err := h.LookupGroups(mid)
		slices.Sort(got)
		slices.Sort(want)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: groups %v (%v), want %v", mid, got, err, want)
		}
	}
	if got, err := h.LookupGroups("<not-there@t>"); got != nil || err != nil {
		t.Errorf("unknown id: %v %v", got, err)
	}
	if err := runV4Build(context.Background(), fx.dataDir, fx.hd, history.V4MinBucketSize, false); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("a build while the index is open: %v", err)
	}
}

func TestV4Build(t *testing.T) {
	fx := newV3Fixture(t, false)
	ctx := context.Background()
	build := func() error { return runV4Build(ctx, fx.dataDir, fx.hd, history.V4MinBucketSize, false) }
	if err := build(); err == nil || !strings.Contains(err.Error(), "-v3-migrate") {
		t.Fatalf("a v2 directory: %v", err)
	}
	v3Run(t, fx.opts())

	// a v3 row that does not fit stops the build; the v3 index stays in use
	salt := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false)
	k := history.V3Key(salt[:], "<big@t>")
	db, err := sql.Open("sqlite3", filepath.Join(fx.hd, history.V3FileName(history.V3File(k))))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO loc(k, v) VALUES(?, ?)", k, history.V3EncodeLocs([]history.Location{loc(history.V4MaxGroupID+1, 1)})); err != nil {
		t.Fatal(err)
	}
	if err := build(); err == nil || !strings.Contains(err.Error(), "group id") {
		t.Fatalf("a group id over the limit: %v", err)
	}
	if _, err := db.Exec("DELETE FROM loc WHERE k = ?", k); err != nil {
		t.Fatal(err)
	}
	v3CheckAnswers(t, fx)

	if err := build(); err != nil {
		t.Fatal(err)
	}
	v4CheckAnswers(t, fx)
	if ok, err := analyzeV4(fx.hd); !ok || err != nil {
		t.Fatalf("analyze: %v %v", ok, err)
	}
	if _, err := v3ReadVersion(fx.hd); err == nil {
		t.Fatal("a v3 mode accepts the v4 directory")
	}
	if err := build(); err != nil { // nearly empty: does not grow
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(fx.hd, history.V4FileName(0))); err != nil || fi.Size() != (1<<v4MinLog2Buckets+1)*history.V4MinBucketSize {
		t.Fatalf("size after a second build: %v %v", fi, err)
	}

	// the way back, and a second build over the old files, with room only when they are removed first
	defer func(f func(string) (uint64, uint64, error)) { v3MaintDiskFree = f }(v3MaintDiskFree)
	v3MaintDiskFree = func(string) (uint64, uint64, error) {
		if _, err := os.Stat(filepath.Join(fx.hd, history.V4FileName(15))); err == nil {
			return 1 << 20, 1, nil
		}
		return 1 << 30, 1, nil
	}
	if err := os.Rename(filepath.Join(fx.hd, v4OldVersionFile), filepath.Join(fx.hd, history.V3VersionFile)); err != nil {
		t.Fatal(err)
	}
	v3CheckAnswers(t, fx)
	if err := build(); err != nil {
		t.Fatal(err)
	}
	v4CheckAnswers(t, fx)
}

// v4Convert closes the fixture's v3 index into a v4 one
func v4Convert(t *testing.T, dataDir, hd string) {
	t.Helper()
	if err := runV4Build(context.Background(), dataDir, hd, history.V4MinBucketSize, false); err != nil {
		t.Fatal(err)
	}
}

func v4Open(t *testing.T, hd string) *history.History {
	t.Helper()
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.HistoryDir = hd
	cfg.BatchTimeout = 50
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if !h.IsV4() {
		t.Fatal("not a v4 index")
	}
	return h
}

func v4Groups(t *testing.T, hd string, want map[string][]int64) {
	t.Helper()
	h := v4Open(t, hd)
	for id, groups := range want {
		got, err := h.LookupGroups(id)
		slices.Sort(got)
		slices.Sort(groups)
		if err != nil || !reflect.DeepEqual(got, groups) {
			t.Errorf("%s: groups %#v (%v), want %#v", id, got, err, groups)
		}
	}
	v3mClose(t, h)
}

// TestV4TrimMovedLocation: a location that was read twice, because it moved between two buckets, is one location
func TestV4TrimMovedLocation(t *testing.T) {
	st := &v3TrimStats{}
	tr := &v3Trim{o: &v3TrimOptions{}, st: st, isV4: true}
	p := newV3PeekIter(&v3MemIter{recs: []v3TrimRec{{gid: 1, k: 5}, {gid: 1, k: 5}, {gid: 1, k: 6}, {gid: 2, k: 6}}})
	if err := tr.merge("g", &v3GroupIter{p: p, gid: 1}, &v3MemIter{recs: []v3TrimRec{{gid: 1, k: 5, num: 1}, {gid: 1, k: 6, num: 2}}}); err != nil {
		t.Fatal(err)
	}
	if st.Found != 2 || st.Stale != 0 || !p.ok || p.cur.gid != 2 {
		t.Fatalf("%+v", *st)
	}
}

// TestV4TrimEstimate: a bucket that can not be read must not make the index look empty
func TestV4TrimEstimate(t *testing.T) {
	hd := t.TempDir()
	v3mClose(t, v3mHistory(t, hd))
	v4Convert(t, "", hd)
	if _, spill, _ := v3TrimSpillEstimate(hd); spill != 0 {
		t.Fatalf("empty index: %d", spill)
	}
	f, err := os.OpenFile(filepath.Join(hd, history.V4FileName(15)), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte{1}, history.V4MinBucketSize+100); err != nil {
		t.Fatal(err)
	}
	if _, spill, _ := v3TrimSpillEstimate(hd); spill < 1<<20 {
		t.Fatalf("unreadable bucket: %d", spill)
	}
}

func TestV4TopUp(t *testing.T) {
	db := xrefTestDB(t)
	a := xrefTestGroup(t, db, "v4m.a", map[int64]string{1: "<a1@t>", 2: "<a2@t>", 3: "<x@t>", 4: "<r@t>", 5: ""})
	b := xrefTestGroup(t, db, "v4m.b", map[int64]string{7: "<x@t>"})
	hd := filepath.Join(db.GetDataDir(), "history")
	h := v3mHistory(t, hd)
	h.AddArticleAt("<a1@t>", a, 1)
	h.AddArticleAt("<x@t>", a, 30)
	h.AddReject("<r@t>")
	v3mClose(t, h)
	v4Convert(t, db.GetDataDir(), hd)

	h = v4Open(t, hd)
	st := runGroups(context.Background(), db, h, db.GetDataDir(), hd, 2, 100000, false, true, false)
	v3mClose(t, h)
	if st.Errors != 0 || st.HistoryPresent != 1 || st.HistoryQueued != 4 {
		t.Fatalf("top-up: %+v", *st)
	}
	v4Groups(t, hd, map[string][]int64{"<a1@t>": {a}, "<a2@t>": {a}, "<x@t>": {a, b}, "<r@t>": {a}})
}

// TestV4TrimAndValidate is TestV3TrimAndValidate on a v4 index of the same content, also after it was doubled: then it
// holds one key bit less
func TestV4TrimAndValidate(t *testing.T) {
	for _, grow := range []bool{false, true} {
		t.Run(fmt.Sprintf("grown=%v", grow), func(t *testing.T) {
			fx := newV3TrimFixture(t)
			v4Convert(t, fx.dataDir, fx.hd)
			if grow {
				if err := runV4Build(context.Background(), fx.dataDir, fx.hd, history.V4MinBucketSize, true); err != nil {
					t.Fatal(err)
				}
			}
			validate := func(want v3TrimStats) {
				t.Helper()
				st, err := runV3Trim(context.Background(), fx.opts(true), fx.db, nil)
				if err != nil {
					t.Fatal(err)
				}
				want.Validate, want.V4, want.StartTime, want.EndTime, want.GroupArticles = true, true, st.StartTime, st.EndTime, st.GroupArticles
				if *st != want {
					t.Fatalf("validate\n%+v\nwant\n%+v", *st, want)
				}
			}
			validate(v3TrimStats{RowsScanned: 12, LocsScanned: 12, RejRows: 1, GroupsChecked: 4, GroupsSkipped: 2, GroupsMissing: 1,
				KeptLocs: 2, Found: 5, NoNumber: 1, WrongNumber: 1, Stale: 3, GoneGroupLocs: 2, Missing: 3, NotInEntry: 1})

			h := v4Open(t, fx.hd)
			if _, err := runV3Trim(context.Background(), fx.opts(false), fx.db, h); err == nil || !strings.Contains(err.Error(), "-force") {
				t.Fatalf("locations of an unknown group: %v", err)
			}
			o := fx.opts(false)
			o.Force = true
			st, err := runV3Trim(context.Background(), o, fx.db, h)
			if err != nil || st.Removed != 5 || st.Errors != 0 {
				t.Fatalf("trim: %+v, %v", *st, err)
			}
			v3mClose(t, h)
			v4Groups(t, fx.hd, map[string][]int64{"<a1@t>": {fx.a}, "<a2@t>": {fx.a}, "<x@t>": {fx.a, fx.b}, "<gone@t>": nil, "<wg@t>": nil,
				"<c1@t>": {fx.c}, "<cgone@t>": nil, "<d@t>": {fx.d}, "<e@t>": {fx.e}, "<orphan@t>": nil, "<rej@t>": {}, "<b8@t>": nil})
			validate(v3TrimStats{RowsScanned: 7, LocsScanned: 7, RejRows: 1, GroupsChecked: 4, GroupsSkipped: 2, KeptLocs: 2, Found: 5, NoNumber: 1, WrongNumber: 1, Missing: 4})
		})
	}
}
