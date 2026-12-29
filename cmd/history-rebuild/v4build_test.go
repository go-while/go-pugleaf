package main

import (
	"context"
	"database/sql"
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
	if err := runV4Build(context.Background(), fx.dataDir, fx.hd, history.V4MinBucketSize); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("a build while the index is open: %v", err)
	}
}

func TestV4Build(t *testing.T) {
	fx := newV3Fixture(t, false)
	ctx := context.Background()
	build := func() error { return runV4Build(ctx, fx.dataDir, fx.hd, history.V4MinBucketSize) }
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

	// the way back, and a second build over the old files
	if err := os.Rename(filepath.Join(fx.hd, v4OldVersionFile), filepath.Join(fx.hd, history.V3VersionFile)); err != nil {
		t.Fatal(err)
	}
	v3CheckAnswers(t, fx)
	if err := build(); err != nil {
		t.Fatal(err)
	}
	v4CheckAnswers(t, fx)
}
