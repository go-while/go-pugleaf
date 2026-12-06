package database

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// progressDSN never yields a URI authority ("file://host/..."): a path starting with "//" is
// cleaned to one slash; '?' and '#' in the path are escaped.
func TestProgressDSNPath(t *testing.T) {
	for path, wantPrefix := range map[string]string{
		"//srv/data/progress.db/progress.db": "file:/srv/data/progress.db/progress.db?",
		"/var/lib//x/progress.db":            "file:/var/lib/x/progress.db?",
		"data/progress.db/progress.db":       "file:data/progress.db/progress.db?",
		"/tmp/a?b#c/progress.db":             "file:/tmp/a%3Fb%23c/progress.db?",
	} {
		got := progressDSN(path)
		if !strings.HasPrefix(got, wantPrefix) || strings.HasPrefix(got, "file://") {
			t.Errorf("progressDSN(%q) = %q, want prefix %q", path, got, wantPrefix)
		}
	}
}

// progress.db is opened with WAL, a busy timeout, synchronous=NORMAL on every connection of
// its pool (the fetcher's many parallel groups and processes no longer get SQLITE_BUSY at once).
func TestProgressDBPragmas(t *testing.T) {
	p, err := NewProgressDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	var mode string
	if err := p.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v; want wal", mode, err)
	}
	// every connection of the pool: hold them all at once, so each is a separate one
	for i := 0; i < progressMaxConns; i++ {
		c, err := p.db.Conn(t.Context())
		if err != nil {
			t.Fatalf("conn %d: %v", i, err)
		}
		defer func() { _ = c.Close() }()
		var busy, synchronous int
		if err := c.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&busy); err != nil || busy != 30000 {
			t.Fatalf("conn %d: busy_timeout = %d, %v; want 30000", i, busy, err)
		}
		if err := c.QueryRowContext(t.Context(), "PRAGMA synchronous").Scan(&synchronous); err != nil || synchronous != 1 {
			t.Fatalf("conn %d: synchronous = %d, %v; want 1 (NORMAL)", i, synchronous, err)
		}
	}
}

// progressCacheDB opens a progress database with the provider cache on and counts its reads
// of the progress table.
func progressCacheDB(t *testing.T) (*ProgressDB, *atomic.Int64) {
	t.Helper()
	p, err := NewProgressDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	reads := new(atomic.Int64)
	p.readHook = func() { reads.Add(1) }
	return p, reads
}

func wantLast(t *testing.T, p *ProgressDB, provider, group string, want int64) {
	t.Helper()
	got, err := p.GetLastArticle(provider, group)
	if err != nil || got != want {
		t.Fatalf("GetLastArticle(%s, %s) = %d, %v; want %d", provider, group, got, err, want)
	}
}

func wantDBLast(t *testing.T, p *ProgressDB, provider, group string, want int64) {
	t.Helper()
	var got int64
	if err := p.db.QueryRow(query_GetLastArticle, provider, group).Scan(&got); err != nil || got != want {
		t.Fatalf("progress row (%s, %s) = %d, %v; want %d", provider, group, got, err, want)
	}
}

// Without the provider cache every read is a query (the default of every tool but the fetcher).
func TestProgressCacheOff(t *testing.T) {
	p, reads := progressCacheDB(t)
	if err := p.UpdateProgress("prov", "a.group", 5); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		wantLast(t, p, "prov", "a.group", 5)
	}
	if n := reads.Load(); n != 3 {
		t.Fatalf("%d progress reads from the database, want 3", n)
	}
}

// With the provider cache the first read loads the provider's whole table; every later read,
// also of a group without a row, is served from memory; writes go to the database and the map.
func TestProgressCacheServesReads(t *testing.T) {
	p, reads := progressCacheDB(t)
	const prov = "prov"
	// rows written before the cache is on (an earlier run)
	for g, last := range map[string]int64{"a.one": 10, "a.two": 20, "a.rescan": -1} {
		if err := p.UpdateProgress(prov, g, last); err != nil {
			t.Fatal(err)
		}
	}
	p.EnableProviderCache()
	// a write before the first read: the provider is not loaded, the load reads the row
	if err := p.UpdateProgress(prov, "a.three", 30); err != nil {
		t.Fatal(err)
	}
	if n := reads.Load(); n != 0 {
		t.Fatalf("%d reads before the first GetLastArticle, want 0", n)
	}
	for i := 0; i < 5; i++ {
		wantLast(t, p, prov, "a.one", 10)
		wantLast(t, p, prov, "a.two", 20)
		wantLast(t, p, prov, "a.three", 30)
		wantLast(t, p, prov, "a.rescan", -1) // the date rescan marker comes back as it is
	}
	// a group without a row: 0, and the row is made in the database and the map
	wantLast(t, p, prov, "a.new", 0)
	wantDBLast(t, p, prov, "a.new", 0)
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d progress reads from the database, want 1 (the load)", n)
	}

	// every progress write updates the database and the map
	if err := p.UpdateProgress(prov, "a.one", 11); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, prov, "a.one", 11)
	wantDBLast(t, p, prov, "a.one", 11)
	if err := p.UpdateFetchProgress(prov, "a.two", 25, map[string]string{"<f@test.invalid>": "timeout"}); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, prov, "a.two", 25)
	wantDBLast(t, p, prov, "a.two", 25)
	if err := p.CheckpointStalled(prov, "a.three", 35, nil, 3, time.Now()); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, prov, "a.three", 35)
	wantDBLast(t, p, prov, "a.three", 35)
	if err := p.RecordFetchFailures(prov, "a.three", map[string]string{"<g@test.invalid>": "timeout"}); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, prov, "a.three", 35) // retries only: the cursor stays
	// the date rescan: a temporary cursor, then the restore (DownloadArticlesFromDate)
	if err := p.UpdateProgress(prov, "a.one", -1); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, prov, "a.one", -1)
	if err := p.UpdateProgress(prov, "a.one", 11); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, prov, "a.one", 11)
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d progress reads from the database after the writes, want still 1", n)
	}
}

// A write that fails leaves the map (and the database) as they were.
func TestProgressCacheFailedWrite(t *testing.T) {
	p, _ := progressCacheDB(t)
	const prov, group = "prov", "a.fail"
	p.EnableProviderCache()
	if err := p.UpdateProgress(prov, group, 10); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, prov, group, 10) // loaded
	if _, err := p.db.Exec("CREATE TRIGGER fail_progress BEFORE UPDATE ON progress BEGIN SELECT RAISE(ABORT, 'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	if err := p.UpdateProgress(prov, group, 20); err == nil {
		t.Fatal("UpdateProgress succeeded despite the trigger")
	}
	if err := p.UpdateFetchProgress(prov, group, 30, map[string]string{"<x@test.invalid>": "timeout"}); err == nil {
		t.Fatal("UpdateFetchProgress succeeded despite the trigger")
	}
	if err := p.CheckpointStalled(prov, group, 40, nil, 3, time.Now()); err == nil {
		t.Fatal("CheckpointStalled succeeded despite the trigger")
	}
	wantLast(t, p, prov, group, 10)
	wantDBLast(t, p, prov, group, 10)
	if _, err := p.db.Exec("DROP TRIGGER fail_progress"); err != nil {
		t.Fatal(err)
	}
	if err := p.UpdateProgress(prov, group, 50); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, prov, group, 50)
}

// Two providers have their own maps, each loaded on its first read; a write of one never
// changes the other.
func TestProgressCacheTwoProviders(t *testing.T) {
	p, reads := progressCacheDB(t)
	const group = "a.shared"
	if err := p.UpdateProgress("prov-a", group, 100); err != nil {
		t.Fatal(err)
	}
	if err := p.UpdateProgress("prov-b", group, 7); err != nil {
		t.Fatal(err)
	}
	p.EnableProviderCache()
	wantLast(t, p, "prov-a", group, 100)
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d reads after provider A's first read, want 1", n)
	}
	wantLast(t, p, "prov-b", group, 7)
	if n := reads.Load(); n != 2 {
		t.Fatalf("%d reads after provider B's first read, want 2", n)
	}
	if err := p.UpdateFetchProgress("prov-a", group, 150, nil); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, "prov-a", group, 150)
	wantLast(t, p, "prov-b", group, 7)
	wantDBLast(t, p, "prov-b", group, 7)
	if err := p.UpdateProgress("prov-b", group, 9); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, "prov-a", group, 150)
	wantLast(t, p, "prov-b", group, 9)
	if n := reads.Load(); n != 2 {
		t.Fatalf("%d reads after the writes, want still 2", n)
	}
}

// DropProviderCache (the fetcher at the end of a pass, before it releases the provider lock):
// the next read loads the table again and sees what another process wrote meanwhile; the
// other provider's map stays.
func TestProgressCacheDrop(t *testing.T) {
	p, reads := progressCacheDB(t)
	const group = "a.drop"
	for _, prov := range []string{"prov-a", "prov-b"} {
		if err := p.UpdateProgress(prov, group, 10); err != nil {
			t.Fatal(err)
		}
	}
	p.EnableProviderCache()
	wantLast(t, p, "prov-a", group, 10)
	wantLast(t, p, "prov-b", group, 10)
	p.DropProviderCache("prov-a")
	// written by another process (a -reset-progress) while nobody holds prov-a's lock
	if _, err := p.db.Exec(`UPDATE progress SET last_article=3 WHERE backend_name='prov-a' AND newsgroup_name=?`, group); err != nil {
		t.Fatal(err)
	}
	if _, err := p.db.Exec(`INSERT INTO progress (backend_name, newsgroup_name, last_article) VALUES ('prov-a', 'a.new', 7)`); err != nil {
		t.Fatal(err)
	}
	wantLast(t, p, "prov-a", group, 3)
	wantLast(t, p, "prov-a", "a.new", 7) // a row made after the first load is not written over with 0
	if n := reads.Load(); n != 3 {
		t.Fatalf("%d progress reads, want 3 (prov-a, prov-b, prov-a again)", n)
	}
	wantLast(t, p, "prov-b", group, 10)
	if n := reads.Load(); n != 3 {
		t.Fatalf("%d progress reads after reading prov-b, want still 3", n)
	}
	p.DropProviderCache("never-loaded") // no-op
}

// Parallel reads and writes of many groups (the fetcher's check and download workers): one
// load, and the map ends with each group's last committed cursor (run with -race).
func TestProgressCacheConcurrent(t *testing.T) {
	p, reads := progressCacheDB(t)
	const prov, groups, writes = "prov", 16, 20
	p.EnableProviderCache()
	var wg sync.WaitGroup
	for g := 0; g < groups; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			name := "a.g" + string(rune('a'+g))
			for i := 1; i <= writes; i++ {
				if _, err := p.GetLastArticle(prov, name); err != nil {
					t.Errorf("GetLastArticle(%s): %v", name, err)
					return
				}
				if err := p.UpdateFetchProgress(prov, name, int64(i), nil); err != nil {
					t.Errorf("UpdateFetchProgress(%s, %d): %v", name, i, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	for g := 0; g < groups; g++ {
		name := "a.g" + string(rune('a'+g))
		wantLast(t, p, prov, name, writes)
		wantDBLast(t, p, prov, name, writes)
	}
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d progress reads from the database, want 1", n)
	}
}
