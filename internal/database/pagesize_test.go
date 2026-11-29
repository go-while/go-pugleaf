package database

// Tests of plan sqlite-pagesize-64k: new databases get the configured page size, cache sizes
// are in KiB, and ConvertPageSize / DBConfig.ConvertPageSize convert group databases only
// with exclusive access, leaving a usable WAL database on every other path. Every database
// lives below t.TempDir().

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/mattn/go-sqlite3"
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
	res, err := ConvertPageSize(context.Background(), path, ConvertOptions{PageSize: psOld, JournalMode: "WAL"})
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

// A new main database gets DefaultMainDBPageSize, new group databases DefaultSQLitePageSize;
// the caches stay the same memory (KiB), the WAL checkpoint the same bytes.
func TestPageSizeNewDatabases(t *testing.T) {
	db := w0DB(t)
	var ps, cache int
	if err := db.GetMainDB().QueryRow("PRAGMA page_size").Scan(&ps); err != nil {
		t.Fatal(err)
	}
	if err := db.GetMainDB().QueryRow("PRAGMA cache_size").Scan(&cache); err != nil {
		t.Fatal(err)
	}
	if ps != DefaultMainDBPageSize || cache != -16384 {
		t.Errorf("main DB: page_size=%d cache_size=%d, want %d and -16384", ps, cache, DefaultMainDBPageSize)
	}
	var walPages int64
	if err := db.GetMainDB().QueryRow("PRAGMA wal_autocheckpoint").Scan(&walPages); err != nil {
		t.Fatal(err)
	}
	if want := int64(mainWALAutoCheckpointBytes / DefaultMainDBPageSize); walPages != want {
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

// A conversion that fails (VACUUM fails, or the context is cancelled) leaves the database as
// it was, in WAL mode, and the open and the writer go on.
func TestPageSizeConvertFailure(t *testing.T) {
	db := psFreshDB(t, true, 0)
	group := w0Name("pagesize.fail")
	path := psSeed(t, db, group)
	before := psRead(t, path)

	// VACUUM fails (vacuumSQL names a schema that does not exist)
	vacuumSQL = "VACUUM nosuchschema"
	t.Cleanup(func() { vacuumSQL = "VACUUM" })
	res, err := ConvertPageSize(context.Background(), path, ConvertOptions{PageSize: DefaultSQLitePageSize, JournalMode: "WAL"})
	if err == nil || res.Status != ConvertFailed {
		t.Fatalf("failing VACUUM: status %v err %v, want failed", res.Status, err)
	}
	psSame(t, psRead(t, path), before, psOld)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err = ConvertPageSize(ctx, path, ConvertOptions{PageSize: DefaultSQLitePageSize, JournalMode: "WAL"})
	if err == nil || res.Status != ConvertFailed {
		t.Fatalf("cancelled: status %v err %v, want failed", res.Status, err)
	}
	psSame(t, psRead(t, path), before, psOld)

	// through GetGroupDB, VACUUM still failing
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

// One on-load conversion at a time per process: while another runs, the group opens as it is
// and is converted on a later open.
func TestPageSizeConvertOneAtATime(t *testing.T) {
	db := psFreshDB(t, true, 0)
	group := w0Name("pagesize.serial")
	path := psSeed(t, db, group)
	before := psRead(t, path)
	convertMu.Lock()
	g, err := db.GetGroupDB(group)
	convertMu.Unlock()
	if err != nil {
		t.Fatalf("GetGroupDB while another conversion runs: %v", err)
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
	psSame(t, psRead(t, path), before, psOld)
	g, err = db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
	psSame(t, psRead(t, path), before, DefaultSQLitePageSize)
}

// SetSQLiteTempDir sets the directory once; a later call never changes it.
func TestPageSizeSetSQLiteTempDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tmp")
	if err := SetSQLiteTempDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := SetSQLiteTempDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	sqliteTempDirMu.Lock()
	got := sqliteTempDir
	sqliteTempDirMu.Unlock()
	if got != dir {
		t.Fatalf("temp directory %q, want %q (set once)", got, dir)
	}
}

// A busy or locked group database is temporary for the batch writer: it retries every second
// without a limit while the database is live, instead of dropping the batch.
func TestPageSizeBatchRetriesBusyGroupDB(t *testing.T) {
	for _, code := range []sqlite3.ErrNo{sqlite3.ErrBusy, sqlite3.ErrLocked} {
		err := fmt.Errorf("failed to migrate group database x: %w", fmt.Errorf("pragma: %w", sqlite3.Error{Code: code}))
		if retry, delay := batchGroupDBRetry(err, 1000); !retry || delay != time.Second {
			t.Errorf("batchGroupDBRetry(%v, 1000) = %v, %v; want true, 1s", code, retry, delay)
		}
	}

	// a group held in DELETE mode with an exclusive lock by another connection: the open fails
	// with a busy error, getBatchGroupDB keeps the batch and succeeds once the lock is gone
	db := psFreshDB(t, false, 0)
	group := w0Name("pagesize.locked")
	path := psSeed(t, db, group)
	saved := groupConnPragmas.Load()
	short := make([]string, 0, len(*saved))
	for _, p := range *saved {
		if strings.HasPrefix(p, "PRAGMA busy_timeout") {
			p = "PRAGMA busy_timeout = 50"
		}
		short = append(short, p)
	}
	groupConnPragmas.Store(&short)
	t.Cleanup(func() { groupConnPragmas.Store(saved) })

	holder, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	hc, err := holder.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer hc.Close()
	var mode string
	if err := hc.QueryRowContext(context.Background(), "PRAGMA journal_mode = DELETE").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("holder journal_mode DELETE: %q %v", mode, err)
	}
	if _, err := hc.ExecContext(context.Background(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetGroupDB(group); !isSQLiteBusy(err) {
		t.Fatalf("GetGroupDB while locked: %v, want a busy/locked error", err)
	}

	sq := &SQ3batch{db: db}
	done := make(chan error, 1)
	dropped := make(chan struct{}, 1)
	go func() {
		g, err := sq.getBatchGroupDB(&group, 1, func(_, _ error) { dropped <- struct{}{} })
		if err == nil {
			err = db.ForceCloseGroupDB(g)
		}
		done <- err
	}()
	time.Sleep(2500 * time.Millisecond) // a few busy attempts (1 s apart) while the lock is held
	if _, err := hc.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("getBatchGroupDB after the lock was released: %v", err)
		}
	case <-time.After(testWait):
		t.Fatal("getBatchGroupDB did not return after the lock was released")
	}
	select {
	case <-dropped:
		t.Fatal("the batch was dropped while the group database was locked")
	default:
	}
}

// IsGroupDBTemporary: an init timeout and busy/locked errors (also wrapped) are temporary.
func TestPageSizeIsGroupDBTemporary(t *testing.T) {
	for _, err := range []error{
		fmt.Errorf("group database x: %w", errGroupDBInitTimeout),
		fmt.Errorf("open: %w", sqlite3.Error{Code: sqlite3.ErrBusy}),
		fmt.Errorf("lookup: %w", sqlite3.Error{Code: sqlite3.ErrLocked}),
	} {
		if !IsGroupDBTemporary(err) {
			t.Errorf("IsGroupDBTemporary(%v) = false, want true", err)
		}
	}
	for _, err := range []error{nil, errGroupDBClosed, errGroupDBInitFailed, sqlite3.Error{Code: sqlite3.ErrFull}} {
		if IsGroupDBTemporary(err) {
			t.Errorf("IsGroupDBTemporary(%v) = true, want false", err)
		}
	}
}

// The group pragma list sets page_size before journal_mode and cache_size after it: SQLite
// turns the KiB cache_size into pages with the page size it knows then.
func TestPageSizeGroupPragmaOrder(t *testing.T) {
	w0DB(t).ensureGroupConnPragmas()
	list := *groupConnPragmas.Load()
	idx := map[string]int{}
	for i, p := range list {
		for _, name := range []string{"page_size", "journal_mode", "cache_size"} {
			if strings.HasPrefix(p, "PRAGMA "+name) {
				idx[name] = i
			}
		}
	}
	if len(idx) != 3 || idx["page_size"] >= idx["journal_mode"] || idx["journal_mode"] >= idx["cache_size"] {
		t.Fatalf("group pragma order %v (list %q), want page_size < journal_mode < cache_size", idx, list)
	}
}

// A waiter on a FAILED entry gets errGroupDBInitFailed with the creator's cause: temporary when
// the cause is busy/locked, not otherwise. With the file held exclusively, every concurrent
// open of the group fails with an error IsGroupDBTemporary accepts.
func TestPageSizeInitFailedKeepsCause(t *testing.T) {
	busy := &GroupDB{state: stateFAILED, initErr: fmt.Errorf("migrate: %w", sqlite3.Error{Code: sqlite3.ErrBusy})}
	if err := busy.initFailedErr("g"); !errors.Is(err, errGroupDBInitFailed) || !IsGroupDBTemporary(err) {
		t.Fatalf("busy cause: %v, want errGroupDBInitFailed and temporary", err)
	}
	other := &GroupDB{state: stateFAILED, initErr: errors.New("disk I/O error")}
	if err := other.initFailedErr("g"); !errors.Is(err, errGroupDBInitFailed) || IsGroupDBTemporary(err) {
		t.Fatalf("other cause: %v, want errGroupDBInitFailed and not temporary", err)
	}

	db := psFreshDB(t, false, 0)
	group := w0Name("pagesize.waiters")
	path := psSeed(t, db, group)
	saved := groupConnPragmas.Load()
	short := make([]string, 0, len(*saved))
	for _, p := range *saved {
		if strings.HasPrefix(p, "PRAGMA busy_timeout") {
			p = "PRAGMA busy_timeout = 200"
		}
		short = append(short, p)
	}
	groupConnPragmas.Store(&short)
	t.Cleanup(func() { groupConnPragmas.Store(saved) })

	holder, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	hc, err := holder.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer hc.Close()
	var mode string
	if err := hc.QueryRowContext(context.Background(), "PRAGMA journal_mode = DELETE").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("holder journal_mode DELETE: %q %v", mode, err)
	}
	if _, err := hc.ExecContext(context.Background(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}

	const openers = 4
	errs := make(chan error, openers)
	start := make(chan struct{})
	for i := 0; i < openers; i++ {
		go func() {
			<-start
			g, err := db.GetGroupDB(group)
			if err == nil {
				g.Return()
			}
			errs <- err
		}()
	}
	close(start)
	for i := 0; i < openers; i++ {
		if err := <-errs; !IsGroupDBTemporary(err) {
			t.Errorf("open %d while the file is held: %v, want a temporary error", i, err)
		}
	}
	if _, err := hc.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB after the lock was released: %v", err)
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
}
