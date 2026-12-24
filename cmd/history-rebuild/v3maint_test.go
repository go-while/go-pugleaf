package main

// Tests of the v3 maintenance modes (plan history-v3 section 9): top-up, -trim and -validate-only
// by key sets, -analyze-only, -convert-pagesize. Every fixture lives below t.TempDir(); ./data is
// never used.

import (
	"context"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// v3mHistory opens (and creates) a v3 history index in hd; Close is registered as cleanup
func v3mHistory(t *testing.T, hd string) *history.History {
	t.Helper()
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.HistoryDir = hd
	cfg.BatchTimeout = 50
	cfg.Format = history.HistoryFormatV3
	cfg.AllowInit = true
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	if !h.IsV3() {
		t.Fatal("history index not in v3 mode")
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func v3mClose(t *testing.T, h *history.History) {
	t.Helper()
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st := h.GetStats(); st.Errors != 0 {
		t.Fatalf("history errors: %+v", st)
	}
}

// v3mLookup reopens the index and returns the locations of every id
func v3mLookup(t *testing.T, hd string, ids ...string) map[string][]history.Location {
	t.Helper()
	h := v3mHistory(t, hd)
	out := map[string][]history.Location{}
	for _, id := range ids {
		locs, err := h.LookupLocations(id)
		if err != nil {
			t.Fatalf("LookupLocations(%s): %v", id, err)
		}
		out[id] = locs
	}
	v3mClose(t, h)
	return out
}

func v3mCheck(t *testing.T, got map[string][]history.Location, want map[string][]history.Location) {
	t.Helper()
	for id, w := range want {
		g := got[id]
		if (w == nil) != (g == nil) || !reflect.DeepEqual(append([]history.Location{}, g...), append([]history.Location{}, w...)) {
			t.Errorf("%s: locations %v (nil %t), want %v (nil %t)", id, g, g == nil, w, w == nil)
		}
	}
}

func locs(l ...history.Location) []history.Location { return append([]history.Location{}, l...) }

// TestV3TopUp: the default mode adds the locations the index lacks with key-level adds: a
// missing group, a number 0, another number, a remembered reject; present locations are not
// written again; empty message-ids are skipped
func TestV3TopUp(t *testing.T) {
	db := xrefTestDB(t)
	a := xrefTestGroup(t, db, "v3m.a", map[int64]string{1: "<a1@t>", 2: "<a2@t>", 3: "<x@t>", 4: "<r@t>", 5: ""})
	b := xrefTestGroup(t, db, "v3m.b", map[int64]string{7: "<x@t>"})
	hd := filepath.Join(db.GetDataDir(), "history")
	h := v3mHistory(t, hd)
	h.AddArticleAt("<a1@t>", a, 1)
	h.AddArticleAt("<a2@t>", a, 0)
	h.AddArticleAt("<x@t>", a, 30)
	h.AddReject("<r@t>")
	xrefWaitPending(t, h)

	stats := runGroups(context.Background(), db, h, db.GetDataDir(), hd, 2, 100000, false, true, false)
	if stats.Errors != 0 || stats.HistoryPresent != 1 || stats.HistoryQueued != 4 || stats.ArticlesProcessed != 5 {
		t.Fatalf("stats %+v", *stats)
	}
	v3mClose(t, h)
	got := v3mLookup(t, hd, "<a1@t>", "<a2@t>", "<x@t>", "<r@t>")
	v3mCheck(t, got, map[string][]history.Location{
		"<a1@t>": locs(loc(a, 1)),
		"<a2@t>": locs(loc(a, 2)),
		"<x@t>":  locs(loc(a, 3), loc(b, 7)),
		"<r@t>":  locs(loc(a, 4)),
	})
	if _, err := os.Stat(filepath.Join(hd, rebuildProgressFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("progress file left after a complete run: %v", err)
	}
}

// v3TrimFixture: groups A, B, C with group DBs, D whose group DB path is a directory
// (unreadable), E without a group DB file, F with a group DB but no locations in the index, Z not
// in the main DB; a v3 index with locations of every kind
type v3TrimFixture struct {
	db                  *database.Database
	dataDir, hd, tmp    string
	a, b, c, d, e, f, z int64
}

func newV3TrimFixture(t *testing.T) *v3TrimFixture {
	t.Helper()
	db := xrefTestDB(t)
	fx := &v3TrimFixture{db: db, dataDir: db.GetDataDir(), tmp: filepath.Join(t.TempDir(), "scratch")}
	fx.hd = filepath.Join(fx.dataDir, "history")
	fx.a = xrefTestGroup(t, db, "v3t.a", map[int64]string{1: "<a1@t>", 2: "<a2@t>", 3: "<x@t>"})
	fx.b = xrefTestGroup(t, db, "v3t.b", map[int64]string{7: "<x@t>", 8: "<b8@t>", 9: "<wg@t>"})
	fx.c = xrefTestGroup(t, db, "v3t.c", map[int64]string{1: "<c1@t>", 2: "<c2@t>"})
	fx.f = xrefTestGroup(t, db, "v3t.f", map[int64]string{1: "<f1@t>"})
	for _, name := range []string{"v3t.d", "v3t.e"} {
		if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: true}); err != nil {
			t.Fatal(err)
		}
		ng, err := db.MainDBGetNewsgroup(name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "v3t.d" {
			fx.d = ng.ID
			if err := os.MkdirAll(groupDBFilePath(fx.dataDir, name), 0700); err != nil {
				t.Fatal(err)
			}
		} else {
			fx.e = ng.ID
		}
	}
	fx.z = max(fx.a, fx.b, fx.c, fx.d, fx.e, fx.f) + 1000

	h := v3mHistory(t, fx.hd)
	for _, w := range []struct {
		id       string
		gid, num int64
	}{
		{"<a1@t>", fx.a, 1}, {"<a1@t>", fx.z, 4},
		{"<a2@t>", fx.a, 0},
		{"<x@t>", fx.a, 3}, {"<x@t>", fx.b, 99},
		{"<gone@t>", fx.a, 5},
		{"<wg@t>", fx.a, 7},
		{"<c1@t>", fx.c, 1},
		{"<cgone@t>", fx.c, 9},
		{"<d@t>", fx.d, 4},
		{"<e@t>", fx.e, 2},
		{"<orphan@t>", fx.z, 3},
	} {
		h.AddArticleAt(w.id, w.gid, w.num)
	}
	h.AddReject("<rej@t>")
	v3mClose(t, h)
	return fx
}

func (fx *v3TrimFixture) opts(validate bool) *v3TrimOptions {
	return &v3TrimOptions{DataDir: fx.dataDir, HistoryDir: fx.hd, TmpDir: fx.tmp, MemBytes: v3DefaultMemBytes, Validate: validate}
}

var v3mIDs = []string{"<a1@t>", "<a2@t>", "<x@t>", "<gone@t>", "<wg@t>", "<c1@t>", "<cgone@t>", "<d@t>", "<e@t>", "<orphan@t>", "<rej@t>", "<b8@t>"}

// TestV3TrimAndValidate: validate counts every case; trim removes stale locations and those of a
// group gone from the main DB, keeps number-0 and stale-number locations of present articles,
// the locations of an unreadable or missing group DB and of a group whose scan fails midway
func TestV3TrimAndValidate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		chunk int
		mem   int64
	}{
		{name: "default"},
		{name: "chunked-external-sort", chunk: 1, mem: 2 * v3TrimRecSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newV3TrimFixture(t)
			failC := func(gid, row int64) error {
				if gid == fx.c && row == 2 {
					return errors.New("simulated failure midway")
				}
				return nil
			}
			o := fx.opts(true)
			o.ChunkRows, o.scanHook = tc.chunk, failC
			if tc.mem > 0 {
				o.MemBytes = tc.mem
			}
			st, err := runV3Trim(context.Background(), o, fx.db, nil)
			if err != nil {
				t.Fatalf("validate: %v", err)
			}
			want := v3TrimStats{Validate: true, RowsScanned: 10, LocsScanned: 12, RejRows: 1, GroupsChecked: 3, GroupsSkipped: 2,
				GroupsAborted: 1, GroupsMissing: 1, KeptLocs: 4, Found: 4, NoNumber: 1, WrongNumber: 1, Stale: 2, GoneGroupLocs: 2,
				Missing: 2, NotInEntry: 1, Errors: 1}
			st.GroupArticles, st.StartTime, st.EndTime = 0, want.StartTime, want.EndTime
			if *st != want {
				t.Fatalf("validate stats\n%+v\nwant\n%+v", *st, want)
			}
			before := v3mLookup(t, fx.hd, v3mIDs...)

			// trim with the scan of C failing midway (-force: group Z is gone from the main DB on
			// purpose)
			h := v3mHistory(t, fx.hd)
			o = fx.opts(false)
			o.ChunkRows, o.scanHook, o.Force = tc.chunk, failC, true
			if tc.mem > 0 {
				o.MemBytes = tc.mem
			}
			st, err = runV3Trim(context.Background(), o, fx.db, h)
			if err != nil {
				t.Fatalf("trim: %v", err)
			}
			if st.Removed != 4 || st.Stale != 2 || st.GoneGroupLocs != 2 || st.GroupsAborted != 1 || st.GroupsSkipped != 2 ||
				st.KeptLocs != 4 || st.Found != 4 || st.Errors != 1 {
				t.Fatalf("trim stats %+v", *st)
			}
			v3mClose(t, h)
			got := v3mLookup(t, fx.hd, v3mIDs...)
			v3mCheck(t, got, map[string][]history.Location{
				"<a1@t>":     locs(loc(fx.a, 1)),
				"<a2@t>":     locs(loc(fx.a, 0)),                // number 0 of a present article: kept
				"<x@t>":      locs(loc(fx.a, 3), loc(fx.b, 99)), // stale number of a present article: kept
				"<gone@t>":   nil,
				"<wg@t>":     nil,
				"<c1@t>":     locs(loc(fx.c, 1)), // scan failed midway: kept
				"<cgone@t>":  locs(loc(fx.c, 9)),
				"<d@t>":      locs(loc(fx.d, 4)), // unreadable group DB: kept
				"<e@t>":      locs(loc(fx.e, 2)), // no group DB file: kept
				"<orphan@t>": nil,                // group gone from the main DB
				"<rej@t>":    {},                 // rejects are left to the reject prune
				"<b8@t>":     nil,                // trim never adds
			})
			if !reflect.DeepEqual(before["<cgone@t>"], got["<cgone@t>"]) {
				t.Fatal("validate changed the index")
			}

			// trim again with a complete scan of C: its stale location goes
			h = v3mHistory(t, fx.hd)
			o = fx.opts(false)
			o.ChunkRows = tc.chunk
			st, err = runV3Trim(context.Background(), o, fx.db, h)
			if err != nil {
				t.Fatalf("trim: %v", err)
			}
			if st.Removed != 1 || st.Stale != 1 || st.GroupsAborted != 0 || st.Errors != 0 {
				t.Fatalf("second trim stats %+v", *st)
			}
			v3mClose(t, h)
			got = v3mLookup(t, fx.hd, "<c1@t>", "<cgone@t>")
			v3mCheck(t, got, map[string][]history.Location{"<c1@t>": locs(loc(fx.c, 1)), "<cgone@t>": nil})

			// validate after the trims: no stale locations left; <wg@t> (row deleted) is now missing in
			// B, and <c2@t> of the now fully read C was never in the index
			o = fx.opts(true)
			o.ChunkRows = tc.chunk
			st, err = runV3Trim(context.Background(), o, fx.db, nil)
			if err != nil {
				t.Fatalf("validate: %v", err)
			}
			if st.Stale != 0 || st.GoneGroupLocs != 0 || st.Missing != 4 || st.NotInEntry != 0 || st.Found != 5 || st.GroupArticles != 9 || st.Errors != 0 {
				t.Fatalf("validate after trim %+v", *st)
			}
			if _, err := os.Lstat(filepath.Join(fx.tmp, v3TrimWorkDir)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("work directory left behind (%v)", err)
			}
		})
	}
}

// TestV3TrimRefusals: no -tmp, -tmp inside the history directory, a v2 directory, an index with
// another salt
func TestV3TrimRefusals(t *testing.T) {
	fx := newV3TrimFixture(t)
	o := fx.opts(true)
	o.TmpDir = ""
	if _, err := runV3Trim(context.Background(), o, fx.db, nil); err == nil || !strings.Contains(err.Error(), "-tmp") {
		t.Fatalf("no -tmp: %v", err)
	}
	o = fx.opts(true)
	o.TmpDir = filepath.Join(fx.hd, "scratch")
	if _, err := runV3Trim(context.Background(), o, fx.db, nil); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("-tmp inside: %v", err)
	}
	o = fx.opts(false)
	if _, err := runV3Trim(context.Background(), o, fx.db, &v3mOtherSalt{}); err == nil || !strings.Contains(err.Error(), "salt") {
		t.Fatalf("other salt: %v", err)
	}
	o = fx.opts(true)
	o.HistoryDir = t.TempDir()
	if _, err := runV3Trim(context.Background(), o, fx.db, nil); err == nil || !strings.Contains(err.Error(), "VERSION") {
		t.Fatalf("v2 directory: %v", err)
	}
	saved := v3MaintDiskFree
	v3MaintDiskFree = func(string) (uint64, uint64, error) { return 1, 1, nil }
	_, err := runV3Trim(context.Background(), fx.opts(true), fx.db, nil)
	v3MaintDiskFree = saved
	if err == nil || !strings.Contains(err.Error(), "not enough free space on -tmp") {
		t.Fatalf("no free space on -tmp: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fx.tmp, v3TrimWorkDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused run left its work directory (%v)", err)
	}
}

// TestV3TrimTmpDir: without -tmp the default temp directory is used only up to v3TrimRAMTmpMax;
// a -tmp on a tmpfs is refused above it
func TestV3TrimTmpDir(t *testing.T) {
	savedEst, savedTmpfs := v3TrimSpillEstimate, v3IsTmpfsFn
	t.Cleanup(func() { v3TrimSpillEstimate, v3IsTmpfsFn = savedEst, savedTmpfs })
	var need uint64
	v3TrimSpillEstimate = func(string) (int64, int64, uint64) { return 0, 0, need }
	tmpfs := false
	v3IsTmpfsFn = func(string) (bool, error) { return tmpfs, nil }
	hd := t.TempDir()

	need = v3TrimRAMTmpMax + 1
	if _, _, err := v3TrimTmpDir("", "", hd); err == nil || !strings.Contains(err.Error(), "give -tmp DIR outside the history dataset (not a tmpfs)") {
		t.Fatalf("over the limit without -tmp: %v", err)
	}
	given := filepath.Join(t.TempDir(), "scratch")
	tmpfs = true
	if _, _, err := v3TrimTmpDir(given, "", hd); err == nil || !strings.Contains(err.Error(), "is a tmpfs") {
		t.Fatalf("-tmp on a tmpfs over the limit: %v", err)
	}
	tmpfs = false
	if dir, cleanup, err := v3TrimTmpDir(given, "", hd); err != nil || dir != given {
		t.Fatalf("-tmp on disk: %q %v", dir, err)
	} else {
		cleanup()
	}

	need = v3TrimRAMTmpMax
	tmpfs = true
	if dir, cleanup, err := v3TrimTmpDir(given, "", hd); err != nil || dir != given {
		t.Fatalf("-tmp on a tmpfs within the limit: %q %v", dir, err)
	} else {
		cleanup()
	}
	dir, cleanup, err := v3TrimTmpDir("", "", hd)
	if err != nil || !strings.HasPrefix(filepath.Base(dir), "history-rebuild-") {
		t.Fatalf("within the limit without -tmp: %q %v", dir, err)
	}
	cleanup()
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("default temp directory left behind (%v)", err)
	}
}

// TestV3ValidateFreshRoot: on a fresh root (v3 index, empty catalog, missing or empty <data>/db)
// -validate-only reports and exits 0, -trim refuses (unmounted-dataset protection) and writes
// nothing
func TestV3ValidateFreshRoot(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
	for _, dbDir := range []string{"missing", "empty"} {
		t.Run(dbDir, func(t *testing.T) {
			dataDir := t.TempDir()
			database.NO_CACHE_BOOT = true
			cfg := database.DefaultDBConfig()
			cfg.DataDir = dataDir
			cfg.BackupDir = filepath.Join(dataDir, "backups")
			db, err := database.OpenDatabase(cfg)
			if err != nil {
				t.Fatalf("OpenDatabase: %v", err)
			}
			if !shutdownDatabase(db) {
				t.Fatal("database shutdown failed")
			}
			if err := os.RemoveAll(filepath.Join(dataDir, "db")); err != nil {
				t.Fatal(err)
			}
			if dbDir == "empty" {
				if err := os.Mkdir(filepath.Join(dataDir, "db"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			hd := filepath.Join(dataDir, "history")
			h := v3mHistory(t, hd)
			h.AddArticleAt("<fresh1@t>", 1, 1)
			h.AddArticleAt("<fresh2@t>", 2, 0)
			v3mClose(t, h)

			if code := v3TrimMain(dataDir, hd, "", "1G", true, false, false); code != 0 {
				t.Fatalf("-validate-only exit %d, want 0", code)
			}
			if code := v3TrimMain(dataDir, hd, "", "1G", false, false, false); code != 1 {
				t.Fatalf("-trim exit %d, want 1 (refused)", code)
			}
			got := v3mLookup(t, hd, "<fresh1@t>", "<fresh2@t>")
			v3mCheck(t, got, map[string][]history.Location{"<fresh1@t>": locs(loc(1, 1)), "<fresh2@t>": locs(loc(2, 0))})
		})
	}
}

// TestCheckV2IndexPresent: -trim and -validate-only refuse a directory without VERSION and
// without v2 files (empty, placeholders only, hist3 files only) instead of creating an index
func TestCheckV2IndexPresent(t *testing.T) {
	hd := filepath.Join(t.TempDir(), "history")
	if err := os.MkdirAll(hd, 0755); err != nil {
		t.Fatal(err)
	}
	if err := checkV2IndexPresent(hd); err == nil || !strings.Contains(err.Error(), "no history index") {
		t.Fatalf("empty directory: %v", err)
	}
	if err := v3Placeholders(hd); err != nil {
		t.Fatal(err)
	}
	if err := checkV2IndexPresent(hd); err == nil {
		t.Fatal("placeholder directories taken for a v2 index")
	}
	if entries, _ := os.ReadDir(hd); len(entries) != 16 {
		t.Fatalf("the check created files: %d entries", len(entries))
	}
	v2 := filepath.Join(t.TempDir(), "history")
	h := xrefTestHistory(t, v2) // a v2 index (Format Auto, no checker)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkV2IndexPresent(v2); err != nil {
		t.Fatalf("v2 index: %v", err)
	}
}

// TestV3GroupDBCheck: the default mode's open refuses an empty history directory beside group
// DBs with articles (an unmounted dataset) unless -history-init; without articles it creates v3
func TestV3GroupDBCheck(t *testing.T) {
	db := xrefTestDB(t)
	xrefTestGroup(t, db, "v3c.empty", nil)
	var check history.GroupDBChecker = db // the database's walker, as main passes it
	if has, err := check.GroupDBsHaveArticles(); err != nil || has {
		t.Fatalf("no articles: %v %v", has, err)
	}
	open := func(hd string, allowInit bool) (*history.History, error) {
		history.ENABLE_HISTORY = true
		cfg := history.DefaultConfig()
		cfg.HistoryDir = hd
		cfg.BatchTimeout = 50
		cfg.GroupDBs = check
		cfg.AllowInit = allowInit
		return history.NewHistory(cfg, nil)
	}
	h, err := open(filepath.Join(t.TempDir(), "history"), false)
	if err != nil {
		t.Fatalf("no articles: %v", err)
	}
	if !h.IsV3() {
		t.Fatal("new index is not v3")
	}
	v3mClose(t, h)

	xrefTestGroup(t, db, "v3c.full", map[int64]string{1: "<c@t>"})
	if has, err := check.GroupDBsHaveArticles(); err != nil || !has {
		t.Fatalf("articles: %v %v", has, err)
	}
	hd := filepath.Join(t.TempDir(), "history")
	if h, err := open(hd, false); err == nil {
		_ = h.Close()
		t.Fatal("empty history directory beside group DBs with articles was initialized")
	}
	if entries, _ := os.ReadDir(hd); len(entries) > 1 { // the init lock file only
		t.Fatalf("refused open left %d entries", len(entries))
	}
	h, err = open(hd, true)
	if err != nil {
		t.Fatalf("-history-init: %v", err)
	}
	if !h.IsV3() {
		t.Fatal("-history-init index is not v3")
	}
	v3mClose(t, h)
}

type v3mOtherSalt struct{}

func (v3mOtherSalt) KeyOf(string) (int64, bool)                      { return 1, true }
func (v3mOtherSalt) RemoveLocationByKey(k, groupID, num int64) error { return nil }

// TestV3Sorter: the external sort returns every record in order, in RAM and from run files
func TestV3Sorter(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	var recs []v3TrimRec
	for i := 0; i < 1000; i++ {
		recs = append(recs, v3TrimRec{gid: rnd.Int63n(5) + 1, k: rnd.Int63() - rnd.Int63(), num: rnd.Int63n(3)})
	}
	want := slices.Clone(recs)
	slices.SortFunc(want, v3CmpTrimRec)
	saved := v3SortMaxFanIn
	defer func() { v3SortMaxFanIn = saved }()
	for _, tc := range []struct{ maxRecs, fanIn int }{{1, 64}, {1, 3}, {7, 2}, {7, 64}, {1000, 64}, {5000, 64}} {
		maxRecs := tc.maxRecs
		v3SortMaxFanIn = tc.fanIn
		if got := v3SortFanIn(); got > tc.fanIn || got < 2 {
			t.Fatalf("fan-in %d with cap %d", got, tc.fanIn)
		}
		dir := t.TempDir()
		seq := 0
		s := newV3Sorter(dir, &seq, maxRecs)
		for _, r := range recs {
			if err := s.add(r); err != nil {
				t.Fatal(err)
			}
		}
		it, err := s.finish()
		if err != nil {
			t.Fatal(err)
		}
		var got []v3TrimRec
		for {
			r, ok, err := it.next()
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			got = append(got, r)
		}
		if err := it.close(); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("maxRecs %d fan-in %d: records out of order or lost (%d of %d)", maxRecs, tc.fanIn, len(got), len(want))
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("maxRecs %d fan-in %d: %d run files left", maxRecs, tc.fanIn, len(entries))
		}
	}
}

// TestV3AnalyzeDir: rows, locations, rejects and the histogram, read in key-range chunks; a
// missing file is reported
func TestV3AnalyzeDir(t *testing.T) {
	hd := filepath.Join(t.TempDir(), "history")
	h := v3mHistory(t, hd)
	h.AddArticleAt("<one@t>", 1, 1)
	h.AddArticleAt("<two@t>", 1, 2)
	h.AddArticleAt("<two@t>", 2, 0)
	h.AddArticleAt("<three@t>", 1, 3)
	h.AddArticleAt("<three@t>", 2, 3)
	h.AddArticleAt("<three@t>", 3, 3)
	h.AddArticleAt("<gone@t>", 5, 1)
	h.RemoveArticleAt("<gone@t>", 5, 1)
	h.AddReject("<rej@t>")
	v3mClose(t, h)
	for _, chunk := range []int{1, 0} {
		res, err := analyzeV3Dir(context.Background(), hd, chunk)
		if err != nil {
			t.Fatal(err)
		}
		if res.MissingFiles != 0 || res.LocRows != 3 || res.RejRows != 1 || res.Locations != 6 || res.NoNumber != 1 || res.BadRows != 0 || res.MaxLocs != 3 {
			t.Fatalf("chunk %d: %+v", chunk, res)
		}
		if !reflect.DeepEqual(res.LocsHistogram, map[int]int64{1: 1, 2: 1, 3: 1}) {
			t.Fatalf("histogram %v", res.LocsHistogram)
		}
		if res.Files[0].PageSize != history.V3PageSize || res.Bytes == 0 {
			t.Fatalf("file 0: %+v", res.Files[0])
		}
	}
	if err := os.Remove(filepath.Join(hd, history.V3FileName(7))); err != nil {
		t.Fatal(err)
	}
	res, err := analyzeV3Dir(context.Background(), hd, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.MissingFiles != 1 || !res.Files[7].Missing {
		t.Fatalf("missing file not reported: %+v", res)
	}
	// the v2 analysis refuses a v3 directory
	if _, err := analyzeHistoryDir(hd); err == nil {
		t.Fatal("analyzeHistoryDir read a v3 directory")
	}
}

// TestV3ConvertPageSize: every v3 file is rewritten with the page size and keeps its rows; a file
// open elsewhere is busy; a file is not converted without the free space for the VACUUM copy
func TestV3ConvertPageSize(t *testing.T) {
	hd := filepath.Join(t.TempDir(), "history")
	h := v3mHistory(t, hd)
	var ids []string
	for i := 0; i < 300; i++ {
		id := "<ps." + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + "." + string(rune('a'+i/26)) + "@t>"
		ids = append(ids, id)
		h.AddArticleAt(id, int64(1+i%3), int64(i+1))
	}
	h.AddReject("<rej@t>")
	xrefWaitPending(t, h)
	if n := convertV3PageSize(context.Background(), hd, 4096); n != 16 {
		t.Fatalf("index open: %d files not converted, want 16", n)
	}
	v3mClose(t, h)
	before := v3mLookup(t, hd, append(ids, "<rej@t>")...)

	saved := v3MaintDiskFree
	v3MaintDiskFree = func(string) (uint64, uint64, error) { return 1, 1, nil }
	n := convertV3PageSize(context.Background(), hd, 4096)
	v3MaintDiskFree = saved
	if n != 16 {
		t.Fatalf("no free space: %d files not converted, want 16", n)
	}
	if n := convertV3PageSize(context.Background(), hd, 4096); n != 0 {
		t.Fatalf("%d files not converted", n)
	}
	for f := 0; f < history.V3NumFiles; f++ {
		ps, ok, err := database.ReadSQLitePageSize(filepath.Join(hd, history.V3FileName(f)))
		if err != nil || !ok || ps != 4096 {
			t.Fatalf("file %x page size %d %v %v", f, ps, ok, err)
		}
	}
	if n := convertV3PageSize(context.Background(), hd, history.V3PageSize); n != 0 {
		t.Fatalf("back: %d files not converted", n)
	}
	after := v3mLookup(t, hd, append(ids, "<rej@t>")...)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("lookups differ after the conversion")
	}
}

// TestV3ModeDetection: VERSION decides; an unreadable or broken VERSION is an error, never v2;
// MANIFEST beside VERSION stops the v3 modes
func TestV3ModeDetection(t *testing.T) {
	hd := filepath.Join(t.TempDir(), "history")
	if v, err := v3ReadVersion(hd); v != nil || err != nil {
		t.Fatalf("missing directory: %v %v", v, err)
	}
	if err := os.MkdirAll(hd, 0755); err != nil {
		t.Fatal(err)
	}
	if v, err := v3ReadVersion(hd); v != nil || err != nil {
		t.Fatalf("empty directory: %v %v", v, err)
	}
	if err := os.WriteFile(filepath.Join(hd, history.V3VersionFile), []byte("garbage\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := v3ReadVersion(hd); err == nil {
		t.Fatal("broken VERSION accepted")
	}
	if err := os.Remove(filepath.Join(hd, history.V3VersionFile)); err != nil {
		t.Fatal(err)
	}
	h := v3mHistory(t, hd)
	v3mClose(t, h)
	if v, err := v3ReadVersion(hd); v == nil || err != nil {
		t.Fatalf("v3 directory: %v %v", v, err)
	}
	if err := v3CheckNoJob(hd); err != nil {
		t.Fatal(err)
	}
	man := history.V3Manifest{Kind: history.V3ManifestRebuild, RunID: "x"}
	if err := os.WriteFile(filepath.Join(hd, history.V3ManifestFile), []byte(history.V3FormatManifest(man)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := v3CheckNoJob(hd); err == nil || !strings.Contains(err.Error(), "-v3-rebuild") {
		t.Fatalf("MANIFEST kind=rebuild: %v", err)
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(filepath.Join(hd, history.V3VersionFile), 0); err != nil {
			t.Fatal(err)
		}
		if _, err := v3ReadVersion(hd); err == nil {
			t.Fatal("unreadable VERSION taken for a v2 directory")
		}
	}
}

// TestV3ReadFilesHideSalt: a VERSION or MANIFEST with the salt under a misspelled key is refused
// without the salt in the error (the readers go through history.V3SafeErr)
func TestV3ReadFilesHideSalt(t *testing.T) {
	const salt = "00112233445566778899aabbccddeeff"
	hd := t.TempDir()
	version := history.V3VersionLine + "\nformat 1\nfiles 16\nsalz " + salt + "\ncreated 2026-12-24T00:00:00Z\n"
	manifest := "pugleaf-history v3 manifest\nkind migrate\nrun-id x\nsalz " + salt + "\ncreated 2026-12-24T00:00:00Z\n"
	if err := os.WriteFile(filepath.Join(hd, history.V3VersionFile), []byte(version), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hd, history.V3ManifestFile), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	_, verr := v3ReadVersion(hd)
	_, merr := v3ReadManifest(hd)
	for name, err := range map[string]error{"VERSION": verr, "MANIFEST": merr} {
		if err == nil {
			t.Fatalf("%s with a misspelled salt key accepted", name)
		}
		if strings.Contains(strings.ToLower(err.Error()), salt[:16]) {
			t.Errorf("%s error shows the salt: %v", name, err)
		}
	}
}
