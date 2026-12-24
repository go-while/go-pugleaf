package history

// History index v3 mode (plan history-v3, slice v3-backend): classification, fresh and
// interrupted init, refusals, the writer rules and accounting, reads and the reject prune.

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func v3TestDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "history")
}

// v3TestChecker is a GroupDBChecker that counts its calls
type v3TestChecker struct {
	has   bool
	err   error
	calls atomic.Int32
}

func (c *v3TestChecker) GroupDBsHaveArticles() (bool, error) {
	c.calls.Add(1)
	return c.has, c.err
}

// v3TestConfig is histTestConfig with the opt-in to a fresh v3 init
func v3TestConfig(dir string) *HistoryConfig {
	cfg := histTestConfig(dir)
	cfg.AllowInit = true
	return cfg
}

// v3TestOpen opens an enabled instance and closes it via t.Cleanup
func v3TestOpen(t *testing.T, cfg *HistoryConfig) *History {
	t.Helper()
	histTestEnable(t, true)
	h, err := NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

// v3TestNew opens a fresh v3 instance
func v3TestNew(t *testing.T) (*History, string) {
	t.Helper()
	dir := v3TestDir(t)
	h := v3TestOpen(t, v3TestConfig(dir))
	if !h.IsV3() {
		t.Fatal("fresh instance with AllowInit is not in v3 mode")
	}
	return h, dir
}

// v3TestOpenErr expects NewHistory to fail with an error containing want
func v3TestOpenErr(t *testing.T, cfg *HistoryConfig, want string) error {
	t.Helper()
	histTestEnable(t, true)
	h, err := NewHistory(cfg, nil)
	if err == nil {
		h.Close()
		t.Fatalf("NewHistory succeeded (v3=%v), want an error containing %q", h.IsV3(), want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("NewHistory error = %v, want it to contain %q", err, want)
	}
	return err
}

func v3TestLocs(t *testing.T, h *History, id string) []Location {
	t.Helper()
	locs, err := h.LookupLocations(id)
	if err != nil {
		t.Fatalf("LookupLocations(%s): %v", id, err)
	}
	return locs
}

// v3TestRawCounts returns the loc and rej rows of id read directly from its file
func v3TestRawCounts(t *testing.T, h *History, id string) (loc, rej int) {
	t.Helper()
	k, _ := h.KeyOf(id)
	db := h.db.DBPools[V3File(k)].DB
	if err := db.QueryRow("SELECT count(*) FROM loc WHERE k=?", k).Scan(&loc); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM rej WHERE k=?", k).Scan(&rej); err != nil {
		t.Fatal(err)
	}
	return loc, rej
}

func v3TestEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func v3TestReadVersion(t *testing.T, dir string) V3Version {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, V3VersionFile))
	if err != nil {
		t.Fatal(err)
	}
	v, err := V3ParseVersionFile(string(data))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestV3FreshInit(t *testing.T) {
	h, dir := v3TestNew(t)

	info, err := os.Stat(filepath.Join(dir, V3VersionFile))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("VERSION mode = %o, want 600", perm)
	}
	ver := v3TestReadVersion(t, dir)
	if ver.Salt == ([V3SaltSize]byte{}) {
		t.Error("salt is all zero")
	}
	for _, name := range v3TestEntries(t, dir) {
		switch {
		case name == V3ManifestFile, strings.HasSuffix(name, ".new"), strings.HasSuffix(name, ".tmp"), strings.HasPrefix(name, "hashdb_"):
			t.Errorf("unexpected entry after init: %s", name)
		}
	}
	for i := 0; i < V3NumFiles; i++ {
		path := filepath.Join(dir, V3FileName(i))
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("file %d: %v", i, err)
		}
		if ps := psShardPageSizePath(t, path); ps != V3PageSize {
			t.Errorf("%s page size = %d, want %d", path, ps, V3PageSize)
		}
	}
	// every pool connection: WAL and synchronous=NORMAL (1)
	var mode string
	var syncMode int
	if err := h.db.DBPools[0].DB.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v; want wal", mode, err)
	}
	if err := h.db.DBPools[0].DB.QueryRow("PRAGMA synchronous").Scan(&syncMode); err != nil || syncMode != 1 {
		t.Errorf("synchronous = %d, %v; want 1 (NORMAL)", syncMode, err)
	}

	const id = "<fresh@v3.test>"
	k, ok := h.KeyOf(id)
	if !ok || k != V3Key(ver.Salt[:], id) {
		t.Fatalf("KeyOf = %d, %v; want the salted key", k, ok)
	}
	h.AddArticleAt(id, 7, 70)
	histTestWaitIdle(t, h)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	// reopen without opt-in and with a callback that must not be asked: VERSION decides
	cfg := histTestConfig(dir)
	check := &v3TestChecker{has: true}
	cfg.GroupDBs = check
	h2 := v3TestOpen(t, cfg)
	if n := check.calls.Load(); n != 0 {
		t.Errorf("group database check called %d times although VERSION exists", n)
	}
	if !h2.IsV3() {
		t.Fatal("reopened instance is not v3")
	}
	if k2, _ := h2.KeyOf(id); k2 != k {
		t.Errorf("key after reopen = %d, want %d (same salt)", k2, k)
	}
	if got := v3TestLocs(t, h2, id); !reflect.DeepEqual(got, []Location{{7, 70}}) {
		t.Errorf("locations after reopen = %v", got)
	}
}

// psShardPageSizePath reads the page size of a database file with a raw connection
func psShardPageSizePath(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ps int
	if err := db.QueryRow("PRAGMA page_size").Scan(&ps); err != nil {
		t.Fatal(err)
	}
	return ps
}

func TestV3InitDecision(t *testing.T) {
	errCheck := errors.New("check failed")
	cases := []struct {
		name    string
		format  int
		allow   bool
		legacy  bool // RequireV3ForFreshInit=false (saved and restored)
		hasArts *v3TestChecker
		wantV3  bool
		wantErr string
	}{
		{name: "check false", hasArts: &v3TestChecker{}, wantV3: true},
		{name: "check true", hasArts: &v3TestChecker{has: true}, wantErr: "group databases exist"},
		{name: "check true with AllowInit", allow: true, hasArts: &v3TestChecker{has: true}, wantV3: true},
		{name: "check error", hasArts: &v3TestChecker{err: errCheck}, wantErr: "check failed"},
		{name: "v3 without check", format: HistoryFormatV3, wantErr: "-history-init"},
		{name: "v3 with AllowInit", format: HistoryFormatV3, allow: true, wantV3: true},
		{name: "auto without check", wantErr: "-history-init"},
		{name: "auto without check, legacy fallback", legacy: true, wantV3: false},
		{name: "v2 requested", format: HistoryFormatV2, allow: true, hasArts: &v3TestChecker{}, wantV3: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.legacy {
				old := RequireV3ForFreshInit
				RequireV3ForFreshInit = false
				t.Cleanup(func() { RequireV3ForFreshInit = old })
			}
			dir := v3TestDir(t)
			cfg := histTestConfig(dir)
			cfg.Format, cfg.AllowInit = tc.format, tc.allow
			if tc.hasArts != nil {
				cfg.GroupDBs = tc.hasArts
			}
			if tc.wantErr != "" {
				v3TestOpenErr(t, cfg, tc.wantErr)
				for _, name := range v3TestEntries(t, dir) {
					if name != V3InitLockFile {
						t.Errorf("refused init left %s", name)
					}
				}
				return
			}
			h := v3TestOpen(t, cfg)
			if h.IsV3() != tc.wantV3 {
				t.Fatalf("IsV3 = %v, want %v", h.IsV3(), tc.wantV3)
			}
			_, err := os.Stat(filepath.Join(dir, V2FileName(0)))
			if tc.wantV3 == (err == nil) {
				t.Errorf("v2 file exists = %v with v3 = %v", err == nil, tc.wantV3)
			}
			h.AddArticleAt("<decision@v3.test>", 1, 2)
			histTestWaitIdle(t, h)
			if got := v3TestLocs(t, h, "<decision@v3.test>"); !reflect.DeepEqual(got, []Location{{1, 2}}) {
				t.Errorf("locations = %v", got)
			}
		})
	}
}

// TestV3IgnoredEntries: lock files, temp files, v2-pre-migration/ and lost+found/ do not make a
// directory non-empty
func TestV3IgnoredEntries(t *testing.T) {
	dir := v3TestDir(t)
	for _, d := range []string{V3V2ArchiveDir, "lost+found"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{V3InitLockFile, pruneLockFileName, V3VersionFile + ".tmp", V3ManifestFile + ".tmp"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := histTestConfig(dir)
	cfg.GroupDBs = &v3TestChecker{}
	if h := v3TestOpen(t, cfg); !h.IsV3() {
		t.Fatal("not v3")
	}
}

func TestV3Refusals(t *testing.T) {
	writeManifest := func(t *testing.T, dir, kind string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		m := V3Manifest{Kind: kind, RunID: "run-1", Created: time.Now()}
		m.Salt[0] = 1
		if err := os.WriteFile(filepath.Join(dir, V3ManifestFile), []byte(V3FormatManifest(m)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	touch := func(t *testing.T, dir, name string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("manifest migrate", func(t *testing.T) {
		dir := v3TestDir(t)
		writeManifest(t, dir, V3ManifestMigrate)
		v3TestOpenErr(t, v3TestConfig(dir), "migration in progress or interrupted: run history-rebuild -v3-migrate")
		cfg := histTestConfig(dir)
		cfg.Format = HistoryFormatV2
		v3TestOpenErr(t, cfg, "run history-rebuild -v3-migrate")
	})
	t.Run("manifest rebuild", func(t *testing.T) {
		dir := v3TestDir(t)
		writeManifest(t, dir, V3ManifestRebuild)
		v3TestOpenErr(t, v3TestConfig(dir), "rebuild in progress")
	})
	t.Run("manifest init in v2 mode", func(t *testing.T) {
		dir := v3TestDir(t)
		writeManifest(t, dir, V3ManifestInit)
		cfg := histTestConfig(dir)
		cfg.Format = HistoryFormatV2
		v3TestOpenErr(t, cfg, "v3 init in progress")
	})
	t.Run("v3 files without VERSION", func(t *testing.T) {
		dir := v3TestDir(t)
		touch(t, dir, V3FileName(0))
		v3TestOpenErr(t, v3TestConfig(dir), V3FileName(0))
	})
	t.Run("unknown file", func(t *testing.T) {
		dir := v3TestDir(t)
		touch(t, dir, "notes.txt")
		v3TestOpenErr(t, v3TestConfig(dir), "notes.txt")
	})
	t.Run("v2 and v3 files", func(t *testing.T) {
		dir := v3TestDir(t)
		touch(t, dir, V2FileName(3))
		touch(t, dir, V3NewFileName(3))
		v3TestOpenErr(t, v3TestConfig(dir), "v2 and v3 files")
	})
	t.Run("v2 files in v3 mode", func(t *testing.T) {
		dir := v3TestDir(t)
		cfg := histTestConfig(dir)
		cfg.Format = HistoryFormatV2
		h := v3TestOpen(t, cfg)
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		cfg = v3TestConfig(dir)
		cfg.Format = HistoryFormatV3
		v3TestOpenErr(t, cfg, "holds a v2 index")
	})
	t.Run("missing hist3 file with VERSION", func(t *testing.T) {
		h, dir := v3TestNew(t)
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, V3FileName(5))
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		v3TestOpenErr(t, v3TestConfig(dir), "never recreated")
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing file was recreated: %v", err)
		}
	})
	t.Run("v2 mode with VERSION", func(t *testing.T) {
		h, dir := v3TestNew(t)
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		cfg := histTestConfig(dir)
		cfg.Format = HistoryFormatV2
		v3TestOpenErr(t, cfg, "v2 mode refused")
	})
	t.Run("VERSION unreadable (directory)", func(t *testing.T) {
		dir := v3TestDir(t)
		if err := os.MkdirAll(filepath.Join(dir, V3VersionFile), 0755); err != nil {
			t.Fatal(err)
		}
		v3TestOpenErr(t, v3TestConfig(dir), "read ")
		if _, err := os.Stat(filepath.Join(dir, V3FileName(0))); err == nil {
			t.Error("an unreadable VERSION was treated as a fresh directory")
		}
	})
	t.Run("VERSION unreadable (permissions)", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every file")
		}
		h, dir := v3TestNew(t)
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, V3VersionFile)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(path, 0600) })
		v3TestOpenErr(t, v3TestConfig(dir), "permission denied")
	})
	t.Run("VERSION with a bad salt", func(t *testing.T) {
		dir := v3TestDir(t)
		const badSalt = "0123456789abcdef0123456789abcd" // 15 bytes
		text := V3VersionLine + "\nformat 1\nfiles 16\nsalt " + badSalt + "\ncreated 2026-12-03T00:00:00Z\n"
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, V3VersionFile), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		err := v3TestOpenErr(t, v3TestConfig(dir), "invalid salt line")
		if strings.Contains(err.Error(), badSalt) {
			t.Errorf("error shows the salt: %v", err)
		}
	})
}

// TestV3InterruptedInit: MANIFEST kind=init with one file renamed and partial .new files is
// finished by the next open, with the manifest's salt, without the opt-in
func TestV3InterruptedInit(t *testing.T) {
	dir := v3TestDir(t)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	m := V3Manifest{Kind: V3ManifestInit, RunID: "init-test", Created: time.Now()}
	for i := range m.Salt {
		m.Salt[i] = byte(i + 1)
	}
	if err := os.WriteFile(filepath.Join(dir, V3ManifestFile), []byte(V3FormatManifest(m)), 0600); err != nil {
		t.Fatal(err)
	}
	// file 1 finished and renamed before the crash, with a marker row
	done := filepath.Join(dir, V3FileName(1))
	if err := v3CreateFile(done); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", done)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO loc(k,v) VALUES(?,?)", int64(1)<<60|42, V3EncodeLocs([]Location{{1, 1}})); err != nil {
		t.Fatal(err)
	}
	db.Close()
	// partial staging files
	for _, name := range []string{V3NewFileName(3), V3NewFileName(3) + "-wal", V3NewFileName(4)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("partial"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	cfg := histTestConfig(dir)
	check := &v3TestChecker{has: true}
	cfg.GroupDBs = check // not asked: no fresh init
	h := v3TestOpen(t, cfg)
	if !h.IsV3() {
		t.Fatal("not v3")
	}
	if n := check.calls.Load(); n != 0 {
		t.Errorf("group database check called %d times for an interrupted init", n)
	}
	if ver := v3TestReadVersion(t, dir); ver.Salt != m.Salt {
		t.Error("VERSION salt differs from the manifest salt")
	}
	for _, name := range v3TestEntries(t, dir) {
		if name == V3ManifestFile || strings.Contains(name, ".new") {
			t.Errorf("left after the finished init: %s", name)
		}
	}
	var n int
	if err := h.db.DBPools[1].DB.QueryRow("SELECT count(*) FROM loc").Scan(&n); err != nil || n != 1 {
		t.Errorf("renamed file 1 has %d rows, %v; want its marker row", n, err)
	}
	const id = "<interrupted@v3.test>"
	if k, _ := h.KeyOf(id); k != V3Key(m.Salt[:], id) {
		t.Error("key does not use the manifest salt")
	}
	h.AddArticleAt(id, 2, 3)
	histTestWaitIdle(t, h)
	if got := v3TestLocs(t, h, id); !reflect.DeepEqual(got, []Location{{2, 3}}) {
		t.Errorf("locations = %v", got)
	}
}

// TestV3WriterRules: the v2 rules within one batch and across batches
func TestV3WriterRules(t *testing.T) {
	type op struct {
		kind  uint8
		id    string
		group int64
		num   int64
	}
	pre := []op{
		{opAdd, "<j>", 10, 1},
		{opReject, "<k>", 0, 0},
		{opAdd, "<l>", 12, 5},
	}
	batch := []op{
		{opAdd, "<a>", 1, 10}, {opReject, "<a>", 0, 0}, // add then reject: reject is a no-op
		{opReject, "<b>", 0, 0}, {opAdd, "<b>", 2, 20}, // reject then add: the add replaces it
		{opAdd, "<c>", 3, 30}, {opRemove, "<c>", 3, 0}, // add then remove: nothing left
		{opAdd, "<d>", 4, 5}, {opAdd, "<d>", 4, 7}, {opAdd, "<d>", 4, 0}, // renumber, then a plain add changes nothing
		{opAdd, "<e>", 5, 0}, {opAdd, "<e>", 5, 9}, // a numbered add fills an unknown number
		{opAdd, "<f>", 6, 1}, {opAdd, "<f>", 7, 2}, {opAdd, "<f>", 8, 3}, {opRemove, "<f>", 7, 99}, // order kept, stale number removed
		{opReject, "<g>", 0, 0},                                                // reject only
		{opAdd, "<h>", 9, 1}, {opRemove, "<h>", 9, 1}, {opReject, "<h>", 0, 0}, // locations gone, then reject
		{opReject, "<i>", 0, 0}, {opRemove, "<i>", 1, 0}, // a remove keeps the reject
		{opReject, "<j>", 0, 0},  // stored id: reject is a no-op
		{opAdd, "<k>", 11, 0},    // remembered reject replaced
		{opRemove, "<l>", 12, 6}, // remove with another number still removes the group
		{opRemove, "<m>", 13, 1}, // unknown id: no-op
		{opAdd, "<n>", 14, -3},   // negative number = unknown
	}
	want := map[string]struct {
		locs   []Location
		loc    int
		rej    int
		exists bool
	}{
		"<a>": {[]Location{{1, 10}}, 1, 0, true},
		"<b>": {[]Location{{2, 20}}, 1, 0, true},
		"<c>": {nil, 0, 0, false},
		"<d>": {[]Location{{4, 7}}, 1, 0, true},
		"<e>": {[]Location{{5, 9}}, 1, 0, true},
		"<f>": {[]Location{{6, 1}, {8, 3}}, 1, 0, true},
		"<g>": {[]Location{}, 0, 1, true},
		"<h>": {[]Location{}, 0, 1, true},
		"<i>": {[]Location{}, 0, 1, true},
		"<j>": {[]Location{{10, 1}}, 1, 0, true},
		"<k>": {[]Location{{11, 0}}, 1, 0, true},
		"<l>": {nil, 0, 0, false},
		"<m>": {nil, 0, 0, false},
		"<n>": {[]Location{{14, 0}}, 1, 0, true},
	}

	dir := v3TestDir(t)
	cfg := v3TestConfig(dir)
	cfg.BatchSize = len(batch) // the whole batch in one flush
	cfg.BatchTimeout = 600000
	h := v3TestOpen(t, cfg)
	queue := func(ops []op) {
		for _, o := range ops {
			switch o.kind {
			case opAdd:
				h.AddArticleAt(o.id, o.group, o.num)
			case opRemove:
				h.RemoveArticleAt(o.id, o.group, o.num)
			case opReject:
				h.AddReject(o.id)
			}
		}
	}
	queue(pre)
	// fill the first flush with no-op adds of a separate id
	for i := len(pre); i < len(batch); i++ {
		h.AddArticleAt("<filler>", 99, 1)
	}
	histTestWaitIdle(t, h)
	flushes := h.GetStats().Flushes
	queue(batch)
	histTestWaitIdle(t, h)
	if got := h.GetStats().Flushes - flushes; got != 1 {
		t.Fatalf("batch took %d flushes, want 1", got)
	}
	for id, w := range want {
		got := v3TestLocs(t, h, id)
		if !reflect.DeepEqual(got, w.locs) || (got == nil) != (w.locs == nil) {
			t.Errorf("%s: locations = %#v, want %#v", id, got, w.locs)
		}
		if ok, err := h.Exists(id); err != nil || ok != w.exists {
			t.Errorf("%s: Exists = %v, %v; want %v", id, ok, err, w.exists)
		}
		groups, err := h.LookupGroups(id)
		if err != nil || (groups == nil) != (w.locs == nil) || len(groups) != len(w.locs) {
			t.Errorf("%s: LookupGroups = %#v, %v", id, groups, err)
		}
		if loc, rej := v3TestRawCounts(t, h, id); loc != w.loc || rej != w.rej {
			t.Errorf("%s: rows loc=%d rej=%d, want %d %d", id, loc, rej, w.loc, w.rej)
		}
	}
}

// TestV3Accounting: TotalCommitted counts every committed op (no-ops included), Errors none
func TestV3Accounting(t *testing.T) {
	h, _ := v3TestNew(t)
	h.AddArticleAt("<acc-1>", 1, 1)
	h.AddReject("<acc-2>")
	histTestWaitIdle(t, h)
	before := h.GetStats()
	ops := 0
	for i := 0; i < 3; i++ {
		h.AddArticleAt("<acc-1>", 1, 1) // no-op
		h.AddReject("<acc-1>")          // no-op: stored
		h.RemoveArticleAt("<acc-x>", 1, 1)
		h.AddReject("<acc-2>")
		h.AddArticle("<acc-3>", 2)
		h.RemoveArticle("<acc-3>", 2)
		ops += 6
	}
	histTestWaitIdle(t, h)
	after := h.GetStats()
	if d := after.TotalCommitted - before.TotalCommitted; d != int64(ops) {
		t.Errorf("TotalCommitted grew by %d, want %d", d, ops)
	}
	if after.Errors != before.Errors {
		t.Errorf("Errors grew by %d", after.Errors-before.Errors)
	}
	if d := after.TotalAdds - before.TotalAdds; d != 6 {
		t.Errorf("TotalAdds grew by %d, want 6", d)
	}
	if d := after.TotalRemoves - before.TotalRemoves; d != 6 {
		t.Errorf("TotalRemoves grew by %d, want 6", d)
	}
	if d := after.TotalRejects - before.TotalRejects; d != 6 {
		t.Errorf("TotalRejects grew by %d, want 6", d)
	}
}

// v3TestIDsInOneFile returns n distinct message-ids whose keys are in the same file
func v3TestIDsInOneFile(t *testing.T, h *History, prefix string, n int) []string {
	t.Helper()
	var ids []string
	file := -1
	for i := 0; len(ids) < n && i < 100000; i++ {
		id := fmt.Sprintf("<%s-%d@v3.test>", prefix, i)
		k, _ := h.KeyOf(id)
		if file < 0 {
			file = V3File(k)
		}
		if V3File(k) == file {
			ids = append(ids, id)
		}
	}
	if len(ids) < n {
		t.Fatal("not enough ids in one file")
	}
	return ids
}

// TestV3DecodeError: a stored blob that does not decode fails its ops (Errors, admission
// error), leaves the row and lets the other ops of the file commit; the process goes on
func TestV3DecodeError(t *testing.T) {
	dir := v3TestDir(t)
	cfg := v3TestConfig(dir)
	cfg.BatchSize = 3
	cfg.BatchTimeout = 600000
	h := v3TestOpen(t, cfg)
	h.EnableArticleAdmission()
	ids := v3TestIDsInOneFile(t, h, "decode", 2)
	bad, good := ids[0], ids[1]
	k, _ := h.KeyOf(bad)
	db := h.db.DBPools[V3File(k)].DB
	corrupt := []byte{0x80} // incomplete varint
	if _, err := db.Exec("INSERT INTO loc(k,v) VALUES(?,?)", k, corrupt); err != nil {
		t.Fatal(err)
	}
	before := h.GetStats()
	h.AddArticleAt(bad, 1, 1)
	h.AddReject(bad)
	h.AddArticleAt(good, 1, 2)
	histTestWaitIdle(t, h)
	after := h.GetStats()
	if d := after.Errors - before.Errors; d != 2 {
		t.Errorf("Errors grew by %d, want 2 (the two ops of the bad key)", d)
	}
	if d := after.TotalCommitted - before.TotalCommitted; d != 1 {
		t.Errorf("TotalCommitted grew by %d, want 1", d)
	}
	var v []byte
	if err := db.QueryRow("SELECT v FROM loc WHERE k=?", k).Scan(&v); err != nil || string(v) != string(corrupt) {
		t.Errorf("bad row = %x, %v; want it untouched", v, err)
	}
	if loc, rej := v3TestRawCounts(t, h, bad); loc != 1 || rej != 0 {
		t.Errorf("bad key rows loc=%d rej=%d, want 1 0", loc, rej)
	}
	if got := v3TestLocs(t, h, good); !reflect.DeepEqual(got, []Location{{1, 2}}) {
		t.Errorf("good id locations = %v", got)
	}
	if _, err := h.LookupLocations(bad); !errors.Is(err, ErrV3Locs) {
		t.Errorf("LookupLocations(bad) error = %v, want ErrV3Locs", err)
	}
	if ok, err := h.Exists(bad); err != nil || !ok {
		t.Errorf("Exists(bad) = %v, %v; want true", ok, err)
	}
	if err := h.Close(); !errors.Is(err, ErrV3Locs) {
		t.Errorf("Close = %v, want the recorded decode error", err)
	}
	if got := len(h.admission); got != 0 {
		t.Errorf("%d admission slots still held", got)
	}
}

func TestV3KeyOps(t *testing.T) {
	h, _ := v3TestNew(t)
	const id = "<keyop@v3.test>"
	k, _ := h.KeyOf(id)
	h.AddReject(id)
	histTestWaitIdle(t, h)
	before := h.GetStats()
	if err := h.AddLocationByKey(k, 3, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.AddLocationByKey(k, 3, 33); err != nil {
		t.Fatal(err)
	}
	if err := h.AddLocationByKey(k, 4, 44); err != nil {
		t.Fatal(err)
	}
	if err := h.RemoveLocationByKey(k, 4, 999); err != nil {
		t.Fatal(err)
	}
	histTestWaitIdle(t, h)
	if got := v3TestLocs(t, h, id); !reflect.DeepEqual(got, []Location{{3, 33}}) {
		t.Errorf("locations = %v, want [{3 33}]", got)
	}
	if loc, rej := v3TestRawCounts(t, h, id); loc != 1 || rej != 0 {
		t.Errorf("rows loc=%d rej=%d, want 1 0 (the add replaced the reject)", loc, rej)
	}
	after := h.GetStats()
	if d := after.TotalCommitted - before.TotalCommitted; d != 4 {
		t.Errorf("TotalCommitted grew by %d, want 4", d)
	}
	if d := after.TotalAdds - before.TotalAdds; d != 3 {
		t.Errorf("TotalAdds grew by %d, want 3", d)
	}
	if d := after.TotalRemoves - before.TotalRemoves; d != 1 {
		t.Errorf("TotalRemoves grew by %d, want 1", d)
	}
	if err := h.RemoveLocationByKey(k, 3, 0); err != nil {
		t.Fatal(err)
	}
	histTestWaitIdle(t, h)
	if got := v3TestLocs(t, h, id); got != nil {
		t.Errorf("locations after removing the last = %v, want nil", got)
	}
	if err := h.AddLocationByKey(k, 0, 1); err == nil {
		t.Error("group 0 accepted")
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := h.AddLocationByKey(k, 1, 1); !errors.Is(err, ErrHistoryClosed) {
		t.Errorf("after Close: %v, want ErrHistoryClosed", err)
	}

	h2, _ := histTestNew(t, nil) // v2
	if err := h2.AddLocationByKey(1, 1, 1); !errors.Is(err, ErrHistoryNotV3) {
		t.Errorf("v2: %v, want ErrHistoryNotV3", err)
	}
	if _, ok := h2.KeyOf(id); ok {
		t.Error("KeyOf in v2 mode reports ok")
	}
	var hn *History
	if err := hn.RemoveLocationByKey(1, 1, 1); !errors.Is(err, ErrHistoryNotV3) {
		t.Errorf("nil: %v, want ErrHistoryNotV3", err)
	}
}

// TestV3Reads: Exists, LookupLocations and LookupLocationsBatch over many keys (chunked IN
// lists within one file), duplicates, empty ids, rejects and unknown ids
func TestV3Reads(t *testing.T) {
	dir := v3TestDir(t)
	cfg := v3TestConfig(dir)
	cfg.BatchSize = 2000
	h := v3TestOpen(t, cfg)
	// more than v3InChunk keys in one file
	stored := v3TestIDsInOneFile(t, h, "read", v3InChunk+37)
	for i, id := range stored {
		h.AddArticleAt(id, int64(i%5+1), int64(i+1))
		if i%3 == 0 {
			h.AddArticleAt(id, 100, int64(i+2))
		}
	}
	const rejected, unknown = "<read-rejected@v3.test>", "<read-unknown@v3.test>"
	h.AddReject(rejected)
	histTestWaitIdle(t, h)

	wantLocs := func(i int) []Location {
		locs := []Location{{int64(i%5 + 1), int64(i + 1)}}
		if i%3 == 0 {
			locs = append(locs, Location{100, int64(i + 2)})
		}
		return locs
	}
	if ok, err := h.Exists(unknown); err != nil || ok {
		t.Errorf("Exists(unknown) = %v, %v", ok, err)
	}
	if ok, err := h.Exists(rejected); err != nil || !ok {
		t.Errorf("Exists(rejected) = %v, %v", ok, err)
	}
	if got := v3TestLocs(t, h, unknown); got != nil {
		t.Errorf("LookupLocations(unknown) = %#v, want nil", got)
	}
	if got := v3TestLocs(t, h, rejected); got == nil || len(got) != 0 {
		t.Errorf("LookupLocations(rejected) = %#v, want non-nil empty", got)
	}
	if got, err := h.LookupGroups(rejected); err != nil || got == nil || len(got) != 0 {
		t.Errorf("LookupGroups(rejected) = %#v, %v; want non-nil empty", got, err)
	}
	if got, err := h.LookupGroups(stored[3]); err != nil || !reflect.DeepEqual(got, []int64{4, 100}) {
		t.Errorf("LookupGroups = %v, %v", got, err)
	}

	input := append([]string{"", rejected, unknown, rejected}, stored...)
	input = append(input, stored[:10]...) // duplicates
	before := h.GetStats()
	got, err := h.LookupLocationsBatch(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(stored)+1 {
		t.Errorf("batch returned %d ids, want %d", len(got), len(stored)+1)
	}
	if r, ok := got[rejected]; !ok || r == nil || len(r) != 0 {
		t.Errorf("batch rejected = %#v, %v; want non-nil empty", r, ok)
	}
	if _, ok := got[unknown]; ok {
		t.Error("batch returned the unknown id")
	}
	for i, id := range stored {
		if !reflect.DeepEqual(got[id], wantLocs(i)) {
			t.Fatalf("batch %s = %v, want %v", id, got[id], wantLocs(i))
		}
	}
	after := h.GetStats()
	if d := after.TotalLookups - before.TotalLookups; d != int64(len(stored)+2) {
		t.Errorf("lookups grew by %d, want %d", d, len(stored)+2)
	}
	if d := after.Duplicates - before.Duplicates; d != int64(len(stored)+1) {
		t.Errorf("duplicates grew by %d, want %d", d, len(stored)+1)
	}
	// each id gets its own slice
	got[stored[0]][0].ArticleNum = -1
	if again, _ := h.LookupLocationsBatch([]string{stored[0]}); again[stored[0]][0].ArticleNum == -1 {
		t.Error("batch result shares memory")
	}
	if got, err := h.LookupLocationsBatch([]string{"", ""}); got != nil || err != nil {
		t.Errorf("batch of empty ids = %v, %v; want nil, nil", got, err)
	}

	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Exists(rejected); !errors.Is(err, ErrHistoryClosed) {
		t.Errorf("Exists after Close: %v", err)
	}
	if _, err := h.LookupLocations(rejected); !errors.Is(err, ErrHistoryClosed) {
		t.Errorf("LookupLocations after Close: %v", err)
	}
	if _, err := h.LookupLocationsBatch([]string{rejected}); !errors.Is(err, ErrHistoryClosed) {
		t.Errorf("LookupLocationsBatch after Close: %v", err)
	}
}

func TestV3PruneRejects(t *testing.T) {
	h, _ := v3TestNew(t)
	const old, fresh, stored = "<prune-old@v3.test>", "<prune-fresh@v3.test>", "<prune-stored@v3.test>"
	rejTestSetDay(h, -40)
	h.AddReject(old)
	many := v3TestIDsInOneFile(t, h, "prune-many", pruneRejectBatch+20) // more than one portion in one file
	for _, id := range many {
		h.AddReject(id)
	}
	histTestWaitIdle(t, h)
	rejTestSetDay(h, -1)
	rejTestAddAndWait(t, h, fresh)
	h.AddArticleAt(stored, 3, 17)
	histTestWaitIdle(t, h)
	rejTestSetDay(h, 0)

	if n, err := h.PruneRejects(0, nil); err != nil || n != 0 {
		t.Fatalf("PruneRejects(0) = %d, %v", n, err)
	}
	n, err := h.PruneRejects(30, nil)
	if err != nil || n != int64(len(many)+1) {
		t.Fatalf("PruneRejects(30) = %d, %v; want %d", n, err, len(many)+1)
	}
	for _, id := range append([]string{old}, many...) {
		if ok, err := h.Exists(id); err != nil || ok {
			t.Fatalf("Exists(%s) = %v, %v; want false (pruned)", id, ok, err)
		}
	}
	if ok, err := h.Exists(fresh); err != nil || !ok {
		t.Errorf("Exists(fresh) = %v, %v", ok, err)
	}
	if got := v3TestLocs(t, h, stored); !reflect.DeepEqual(got, []Location{{3, 17}}) {
		t.Errorf("stored = %v", got)
	}
	if got := h.GetStats().RejectsPruned; got != int64(len(many)+1) {
		t.Errorf("RejectsPruned = %d", got)
	}
	stop := make(chan struct{})
	close(stop)
	if n, err := h.PruneRejectsBefore(unixDay(rejTestNow)+1, stop); err != nil || n != 0 {
		t.Errorf("stopped walk = %d, %v", n, err)
	}
	if n, err := h.PruneRejectsBefore(unixDay(rejTestNow)+1, nil); err != nil || n != 1 {
		t.Errorf("PruneRejectsBefore = %d, %v; want 1", n, err)
	}
}

func TestV3BackgroundPrune(t *testing.T) {
	rejTestFastPrune(t)
	h, _ := v3TestNew(t)
	h.SetRejectDaysFunc(func() int { return 30 })
	const m = "<prune-background@v3.test>"
	rejTestSetDay(h, -40)
	rejTestAddAndWait(t, h, m)
	rejTestSetDay(h, rejTestClockAhead)
	deadline := time.Now().Add(testWait)
	for {
		if ok, err := h.Exists(m); err != nil {
			t.Fatal(err)
		} else if !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the prune goroutine did not remove the expired reject")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestV3V2ModeKept: an existing v2 directory stays v2 in auto mode, also when v3 init would be
// allowed, and no VERSION appears
func TestV3V2ModeKept(t *testing.T) {
	h, dir := histTestNew(t, nil)
	h.AddArticleAt("<v2kept@test>", 1, 5)
	histTestWaitIdle(t, h)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := v3TestConfig(dir)
	cfg.GroupDBs = &v3TestChecker{}
	h2 := v3TestOpen(t, cfg)
	if h2.IsV3() {
		t.Fatal("v2 directory opened in v3 mode")
	}
	if got := v3TestLocs(t, h2, "<v2kept@test>"); !reflect.DeepEqual(got, []Location{{1, 5}}) {
		t.Errorf("locations = %v", got)
	}
	if row, found := histTestRawRow(t, dir, "<v2kept@test>"); !found || row.String != "1:5" {
		t.Errorf("v2 row = %q, %v", row.String, found)
	}
	if slices.Contains(v3TestEntries(t, dir), V3VersionFile) {
		t.Error("VERSION written in v2 mode")
	}
}

func TestV3ReadQueryShapes(t *testing.T) {
	for _, n := range []int{1, 2, 4, 5, 64, 65, v3InChunk} {
		size := v3PadSize(n)
		if size < n || v3ReadQueries[size] == "" {
			t.Errorf("v3PadSize(%d) = %d", n, size)
		}
	}
	if q := v3ReadQuery(2); q != "SELECT 1, k, v FROM loc WHERE k IN (?1,?2) UNION ALL SELECT 0, k, day FROM rej WHERE k IN (?1,?2)" {
		t.Errorf("v3ReadQuery(2) = %s", q)
	}
}
