package database

// Tests of plan sqlite-pagesize-64k: new databases get the configured page size, cache sizes
// are in KiB, and ConvertPageSize / DBConfig.ConvertPageSize convert group databases only
// with exclusive access, leaving a usable WAL database on every other path. Every database
// lives below t.TempDir().

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history"
)

// psFreshDB returns a *Database with its own data root (no main DB: group databases only),
// following TestW1SQLiteShutdownDuringInit. It is shut down at the end of the test.
func psFreshDB(t *testing.T, convert bool, maxMB int) *Database {
	t.Helper()
	shared := w0DB(t)
	cfg := *shared.dbconfig
	cfg.DataDir = t.TempDir()
	cfg.ConvertPageSize = convert
	cfg.ConvertPageSizeMaxMB = maxMB
	cfg.ConvertPageSizeMinMB = 0 // the seeded files are small
	fresh := &Database{dbconfig: &cfg, groupDB: make(map[string]*GroupDB), WG: &sync.WaitGroup{}, Batch: shared.Batch}
	t.Cleanup(func() {
		if err := fresh.Shutdown(); err != nil {
			t.Logf("Shutdown: %v", err)
		}
	})
	return fresh
}

const psArticles = 400

// psOld is the page size the tests seed group databases with: any valid size other than the
// default, so the conversion to DefaultSQLitePageSize has something to do.
var psOld = psOtherPageSize(DefaultSQLitePageSize)

func psOtherPageSize(def int) int {
	if def == 4096 {
		return 65536
	}
	return 4096
}

// psMsgID is the message-id of article num in the seeded group.
func psMsgID(num int) string { return fmt.Sprintf("<ps.%d@pagesize.invalid>", num) }

// psSeed creates the group database with psArticles articles (4 KiB bodies) and their thread
// rows through GetGroupDB, closes it and rewrites it with psOld pages. It returns the file.
func psSeed(t *testing.T, db *Database, group string) string {
	t.Helper()
	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB(%s): %v", group, err)
	}
	body := strings.Repeat("pagesize body line\n", 4096/19)
	tx, err := g.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= psArticles; i++ {
		if _, err := tx.Exec(
			`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, path, headers_json, body_text)
			 VALUES (?, ?, 'pagesize', 'tester@pagesize.invalid', CURRENT_TIMESTAMP, '', '', 1, 1, 'not-for-mail', '', ?)`,
			i, psMsgID(i), body); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert article %d: %v", i, err)
		}
		if _, err := tx.Exec(`INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (?, NULL, ?, 0, 0)`, i, i); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert thread %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatalf("ForceCloseGroupDB: %v", err)
	}
	path := GroupDBFile(db.dbconfig.DataDir, group)
	if ps := psHeaderPageSize(t, path); ps != DefaultSQLitePageSize {
		t.Fatalf("new group database: page size %d, want %d", ps, DefaultSQLitePageSize)
	}
	res, err := ConvertPageSize(context.Background(), path, ConvertOptions{PageSize: psOld, JournalMode: "WAL", TempDir: t.TempDir()})
	if err != nil || res.Status != ConvertDone {
		t.Fatalf("seed: convert to %d: status %v err %v", psOld, res.Status, err)
	}
	if ps := psHeaderPageSize(t, path); ps != psOld {
		t.Fatalf("seed: page size %d after converting to %d", ps, psOld)
	}
	return path
}

func psHeaderPageSize(t *testing.T, path string) int {
	t.Helper()
	ps, ok, err := ReadSQLitePageSize(path)
	if err != nil || !ok {
		t.Fatalf("ReadSQLitePageSize(%s): %d %v %v", path, ps, ok, err)
	}
	return ps
}

// psState is what must survive a conversion.
type psState struct {
	Articles, Threads int64
	LookupNum         int64
	Indexes           string
	JournalMode       string
	PageSize          int
	QuickCheck        string
}

// psRead reads the state of the file through a plain connection of its own.
func psRead(t *testing.T, path string) psState {
	t.Helper()
	sdb, err := sql.Open("sqlite3", path+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	var st psState
	for _, q := range []struct {
		sql  string
		dest interface{}
	}{
		{"SELECT COUNT(*) FROM articles", &st.Articles},
		{"SELECT COUNT(*) FROM threads", &st.Threads},
		{"SELECT article_num FROM articles WHERE message_id = '" + psMsgID(psArticles/2) + "'", &st.LookupNum},
		{"SELECT group_concat(name, ',') FROM (SELECT name FROM sqlite_master WHERE type = 'index' ORDER BY name)", &st.Indexes},
		{"PRAGMA journal_mode", &st.JournalMode},
		{"PRAGMA page_size", &st.PageSize},
		{"PRAGMA quick_check", &st.QuickCheck},
	} {
		if err := sdb.QueryRow(q.sql).Scan(q.dest); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	return st
}

// psSame fails unless got has the rows, indexes and lookup of want, in WAL mode with page size ps.
func psSame(t *testing.T, got, want psState, ps int) {
	t.Helper()
	if got.Articles != want.Articles || got.Threads != want.Threads || got.LookupNum != want.LookupNum || got.Indexes != want.Indexes {
		t.Fatalf("contents changed:\n got  %+v\n want %+v", got, want)
	}
	if got.Articles != psArticles || got.LookupNum != psArticles/2 || got.Indexes == "" {
		t.Fatalf("unexpected contents: %+v", got)
	}
	if got.JournalMode != "wal" || got.PageSize != ps || got.QuickCheck != "ok" {
		t.Fatalf("journal_mode=%q page_size=%d quick_check=%q, want wal, %d, ok", got.JournalMode, got.PageSize, got.QuickCheck, ps)
	}
}

func TestPageSizeValid(t *testing.T) {
	for n, want := range map[int]bool{0: false, 512: false, 2048: false, 4096: true, 8192: true, 16384: true, 32768: true, 65536: true, 131072: false, 5000: false, -4096: false} {
		if got := ValidSQLitePageSize(n); got != want {
			t.Errorf("ValidSQLitePageSize(%d) = %v, want %v", n, got, want)
		}
	}
	dir := t.TempDir()
	if _, ok, err := ReadSQLitePageSize(filepath.Join(dir, "missing.db")); ok || err != nil {
		t.Errorf("missing file: ok=%v err=%v", ok, err)
	}
	junk := filepath.Join(dir, "junk.db")
	if err := os.WriteFile(junk, []byte(strings.Repeat("x", 200)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadSQLitePageSize(junk); ok || err != nil {
		t.Errorf("non-SQLite file: ok=%v err=%v", ok, err)
	}
	for _, p := range []string{filepath.Join(dir, "missing.db"), junk} {
		res, err := ConvertPageSize(context.Background(), p, ConvertOptions{})
		if err != nil || res.Status != ConvertMissing {
			t.Errorf("ConvertPageSize(%s) = %v, %v; want missing", p, res.Status, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "missing.db")); !os.IsNotExist(err) {
		t.Errorf("ConvertPageSize created the missing file: %v", err)
	}
}

// New main and group databases get DefaultSQLitePageSize; the caches stay the same memory (KiB).
func TestPageSizeNewDatabases(t *testing.T) {
	db := w0DB(t)
	var ps, cache int
	if err := db.GetMainDB().QueryRow("PRAGMA page_size").Scan(&ps); err != nil {
		t.Fatal(err)
	}
	if err := db.GetMainDB().QueryRow("PRAGMA cache_size").Scan(&cache); err != nil {
		t.Fatal(err)
	}
	if ps != DefaultSQLitePageSize || cache != -16384 {
		t.Errorf("main DB: page_size=%d cache_size=%d, want %d and -16384", ps, cache, DefaultSQLitePageSize)
	}
	var walPages int64
	if err := db.GetMainDB().QueryRow("PRAGMA wal_autocheckpoint").Scan(&walPages); err != nil {
		t.Fatal(err)
	}
	if want := int64(mainWALAutoCheckpointBytes / DefaultSQLitePageSize); walPages != want {
		t.Errorf("main DB: wal_autocheckpoint=%d, want %d (%d bytes)", walPages, want, mainWALAutoCheckpointBytes)
	}
	g, err := db.GetGroupDB(w0Name("pagesize.new"))
	if err != nil {
		t.Fatal(err)
	}
	defer g.Return()
	if err := g.DB.QueryRow("PRAGMA page_size").Scan(&ps); err != nil {
		t.Fatal(err)
	}
	if err := g.DB.QueryRow("PRAGMA cache_size").Scan(&cache); err != nil {
		t.Fatal(err)
	}
	if ps != DefaultSQLitePageSize || cache != -8000 {
		t.Errorf("group DB: page_size=%d cache_size=%d, want %d and -8000 (KiB)", ps, cache, DefaultSQLitePageSize)
	}
	psCheckWAL(t, g.DB, DefaultSQLitePageSize)
}

// A group database with psOld pages is converted to DefaultSQLitePageSize on its first open; rows, indexes and the
// lookup by message-id are unchanged, the database is in WAL mode afterwards.
func TestPageSizeConvertOnOpen(t *testing.T) {
	db := psFreshDB(t, true, 0)
	group := w0Name("pagesize.convert")
	path := psSeed(t, db, group)
	before := psRead(t, path)
	psSame(t, before, before, psOld)

	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB after conversion: %v", err)
	}
	var ps int
	if err := g.DB.QueryRow("PRAGMA page_size").Scan(&ps); err != nil {
		t.Fatal(err)
	}
	if ps != DefaultSQLitePageSize {
		t.Fatalf("pool sees page size %d, want %d", ps, DefaultSQLitePageSize)
	}
	// the writer goes on: one more article
	if _, err := g.DB.Exec(`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, path, headers_json, body_text)
		VALUES (?, '<ps.extra@pagesize.invalid>', 's', 'f', CURRENT_TIMESTAMP, '', '', 1, 1, 'p', '', 'b')`, psArticles+1); err != nil {
		t.Fatalf("insert after conversion: %v", err)
	}
	if _, err := g.DB.Exec(`DELETE FROM articles WHERE article_num = ?`, psArticles+1); err != nil {
		t.Fatal(err)
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
	psSame(t, psRead(t, path), before, DefaultSQLitePageSize)
	if _, err := os.Stat(path + "-journal"); !os.IsNotExist(err) {
		t.Errorf("rollback journal left behind: %v", err)
	}
	db.pageSizeSkipMu.Lock()
	n := len(db.pageSizeSkip)
	db.pageSizeSkipMu.Unlock()
	if n != 0 {
		t.Errorf("skip list has %d entries after a conversion", n)
	}
}

// Another connection holding the file in WAL mode makes the conversion skip without error;
// the open still works, and a later open (holder gone) converts.
func TestPageSizeConvertBusy(t *testing.T) {
	db := psFreshDB(t, true, 0)
	group := w0Name("pagesize.busy")
	path := psSeed(t, db, group)
	before := psRead(t, path)

	holder, err := sql.Open("sqlite3", path+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	var n int64
	if err := holder.QueryRow("SELECT COUNT(*) FROM articles").Scan(&n); err != nil {
		t.Fatal(err)
	}

	res, err := ConvertPageSize(context.Background(), path, ConvertOptions{PageSize: DefaultSQLitePageSize, JournalMode: "WAL"})
	if err != nil || res.Status != ConvertBusy {
		t.Fatalf("ConvertPageSize while held: status %v err %v, want busy", res.Status, err)
	}

	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB while held: %v", err)
	}
	var ps int
	if err := g.DB.QueryRow("PRAGMA page_size").Scan(&ps); err != nil {
		t.Fatal(err)
	}
	if ps != psOld {
		t.Fatalf("busy file: page size %d, want %d (unchanged)", ps, psOld)
	}
	// the checkpoint follows the page size of the opened file, not the configured one
	psCheckWAL(t, g.DB, psOld)
	db.pageSizeSkipMu.Lock()
	st, seen := db.pageSizeSkip[group]
	db.pageSizeSkipMu.Unlock()
	if !seen || st != ConvertBusy {
		t.Fatalf("skip list: %v %v, want busy", st, seen)
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
	psSame(t, psRead(t, path), before, psOld)

	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	g, err = db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB after the holder closed: %v", err)
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
	psSame(t, psRead(t, path), before, DefaultSQLitePageSize)
	db.pageSizeSkipMu.Lock()
	_, seen = db.pageSizeSkip[group]
	db.pageSizeSkipMu.Unlock()
	if seen {
		t.Fatal("group still in the skip list after it was converted")
	}
}

// A conversion that fails (temp directory not writable, VACUUM interrupted) leaves the
// database as it was, in WAL mode, and the open and the writer go on.
func TestPageSizeConvertFailure(t *testing.T) {
	db := psFreshDB(t, true, 0)
	group := w0Name("pagesize.fail")
	path := psSeed(t, db, group)
	before := psRead(t, path)

	roDir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(roDir, 0o500); err != nil {
		t.Fatal(err)
	}
	res, err := ConvertPageSize(context.Background(), path, ConvertOptions{PageSize: DefaultSQLitePageSize, JournalMode: "WAL", TempDir: roDir})
	if err == nil || res.Status != ConvertFailed {
		t.Fatalf("read-only temp dir: status %v err %v, want failed", res.Status, err)
	}
	psSame(t, psRead(t, path), before, psOld)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err = ConvertPageSize(ctx, path, ConvertOptions{PageSize: DefaultSQLitePageSize, JournalMode: "WAL"})
	if err == nil || res.Status != ConvertFailed {
		t.Fatalf("cancelled: status %v err %v, want failed", res.Status, err)
	}
	psSame(t, psRead(t, path), before, psOld)

	// through GetGroupDB: <data>/db (the temp dir) read-only; the group directory below it
	// exists and stays writable for the WAL files
	dbDir := filepath.Join(db.dbconfig.DataDir, "db")
	if err := os.Chmod(dbDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dbDir, 0o755) })
	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB after a failed conversion: %v", err)
	}
	if _, err := g.DB.Exec(`UPDATE articles SET subject = 'still writable' WHERE article_num = 1`); err != nil {
		t.Fatalf("write after a failed conversion: %v", err)
	}
	db.pageSizeSkipMu.Lock()
	st := db.pageSizeSkip[group]
	db.pageSizeSkipMu.Unlock()
	if st != ConvertFailed {
		t.Fatalf("skip list: %v, want failed", st)
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
	psSame(t, psRead(t, path), before, psOld)
}

// -convert-pagesize-max-mb: a larger file is left alone and not tried again in the run.
func TestPageSizeConvertMaxSize(t *testing.T) {
	db := psFreshDB(t, true, 1)
	group := w0Name("pagesize.max")
	path := psSeed(t, db, group)
	before := psRead(t, path)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() <= 1<<20 {
		t.Fatalf("seeded file has %d bytes, the test needs more than 1 MiB", st.Size())
	}
	res, err := ConvertPageSize(context.Background(), path, ConvertOptions{PageSize: DefaultSQLitePageSize, MaxBytes: st.Size() - 1})
	if err != nil || res.Status != ConvertTooLarge {
		t.Fatalf("MaxBytes: status %v err %v, want too large", res.Status, err)
	}
	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
	psSame(t, psRead(t, path), before, psOld)
	db.pageSizeSkipMu.Lock()
	skip := db.pageSizeSkip[group]
	db.pageSizeSkipMu.Unlock()
	if skip != ConvertTooLarge {
		t.Fatalf("skip list: %v, want too large", skip)
	}
}

// psCheckWAL fails unless the connections of gdb checkpoint every
// history.WALAutoCheckpointBytes with pageSize pages.
func psCheckWAL(t *testing.T, gdb *sql.DB, pageSize int) {
	t.Helper()
	var pages int64
	if err := gdb.QueryRow("PRAGMA wal_autocheckpoint").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if want := history.WALAutoCheckpointBytes / int64(pageSize); pages != want {
		t.Errorf("wal_autocheckpoint=%d with page size %d, want %d", pages, pageSize, want)
	}
}

// -convert-pagesize-min-mb: a smaller file is left alone, counted and not tried again.
func TestPageSizeConvertMinSize(t *testing.T) {
	db := psFreshDB(t, true, 0)
	db.dbconfig.ConvertPageSizeMinMB = DefaultConvertPageSizeMinMB
	group := w0Name("pagesize.min")
	path := psSeed(t, db, group)
	before := psRead(t, path)
	res, err := ConvertPageSize(context.Background(), path, ConvertOptions{PageSize: DefaultSQLitePageSize, MinBytes: 1 << 40})
	if err != nil || res.Status != ConvertTooSmall {
		t.Fatalf("MinBytes: status %v err %v, want too small", res.Status, err)
	}
	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
	psSame(t, psRead(t, path), before, psOld)
	db.pageSizeSkipMu.Lock()
	skip := db.pageSizeSkip[group]
	db.pageSizeSkipMu.Unlock()
	if skip != ConvertTooSmall {
		t.Fatalf("skip list: %v, want too small", skip)
	}
	db.logPageSizeSkips()
}
