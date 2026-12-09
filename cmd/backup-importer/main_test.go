package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/processor"
)

// testWait is the hang guard of this package's tests: it only stops a hung test, a passing test
// never waits on it. Override with PUGLEAF_TEST_DEADLINE (a Go duration, e.g. 120s); default 60 s.
var testWait = testWaitFromEnv(60 * time.Second)

func testWaitFromEnv(def time.Duration) time.Duration {
	if v := os.Getenv("PUGLEAF_TEST_DEADLINE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}

func TestMain(m *testing.M) {
	// the settings runWith uses, also for the tests' own opens; the batch interval is lowered
	// before any database is opened (it is read at open)
	database.NO_CACHE_BOOT = true
	database.DBidleTimeOut = 15 * time.Second
	oldInterval := database.BatchInterval
	database.BatchInterval = 100 * time.Millisecond
	code := m.Run()
	database.BatchInterval = oldInterval
	os.Exit(code)
}

// The schema of a group database of the rocksolid-us-2025-09-03 backup (go-pugleaf v0.4.7), as
// `sqlite3 -readonly .schema` printed it for db/0051ae6ea5160d4a435d967935e21c86/comp_compilers.db
// (2026-12-09): migrations 0001_single_db_schema.sql and 0008_single_spam_hide_performance_indexes.sql,
// spam and hide added by the former 0002 migration. Only the tables and the indexes that matter
// here; the fixtures hold made-up articles, never real ones.
const oldGroupSchema = `
CREATE TABLE schema_migrations (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	filename TEXT NOT NULL UNIQUE,
	db_type TEXT NOT NULL DEFAULT '',
	applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE articles (
    article_num INTEGER PRIMARY KEY, -- NNTP article number in group
    message_id TEXT NOT NULL UNIQUE,
    subject TEXT,
    from_header TEXT,
    date_sent DATETIME,
    date_string TEXT,
    "references" TEXT,
    bytes INTEGER,
    lines INTEGER,
    reply_count INTEGER DEFAULT 0,
    path TEXT DEFAULT 'not-for-mail', -- NNTP Path header
    headers_json TEXT, -- All headers as JSON
    body_text TEXT,    -- Article body
    downloaded INTEGER NOT NULL DEFAULT 0,
    imported_at DATETIME DEFAULT CURRENT_TIMESTAMP
, spam INTEGER DEFAULT 0 NOT NULL, hide INTEGER DEFAULT 0 NOT NULL);
CREATE TABLE threads (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    root_article INTEGER NOT NULL,
    parent_article INTEGER,
    child_article INTEGER NOT NULL,
    depth INTEGER NOT NULL,
    thread_order INTEGER
);
CREATE TABLE thread_cache (
    thread_root INTEGER NOT NULL PRIMARY KEY,
    root_date DATETIME,
    message_count INTEGER DEFAULT 1,
    child_articles TEXT DEFAULT '',
    last_child_number INTEGER,
    last_activity DATETIME,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_articles_message_id ON articles(message_id);
CREATE INDEX idx_articles_date_sent ON articles(date_sent);
CREATE INDEX idx_articles_spam ON articles(spam);
CREATE INDEX idx_articles_hide ON articles(hide);
INSERT INTO schema_migrations (filename, db_type) VALUES ('0001_single_db_schema.sql', 'group');
INSERT INTO schema_migrations (filename, db_type) VALUES ('0008_single_spam_hide_performance_indexes.sql', 'group');
`

// oldMainSchema is the newsgroups table of the old main database (0001_main_schema.sql of
// v0.4.7), plus a users table the tool must never read.
const oldMainSchema = `
CREATE TABLE newsgroups (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    description TEXT NOT NULL DEFAULT '',
    last_article INTEGER,
    message_count INTEGER,
    active BOOLEAN NOT NULL DEFAULT 1,
    expiry_days INTEGER NOT NULL DEFAULT 0,
    max_articles INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT, password_hash TEXT);
INSERT INTO users (username, password_hash) VALUES ('nobody', 'not-a-real-hash');
`

// fixArticle is one row of a fixture backup group: head "" makes an overview-only row.
type fixArticle struct {
	msgid string
	head  string
	body  string
	path  string
}

// fixHead is the stored header block of a test article (the old headers_json: lines joined by
// "\n"); subject "" leaves the Subject header out (the processor refuses it).
func fixHead(msgid, group, subject string, extra ...string) string {
	lines := []string{
		"Path: up.example!not-for-mail",
		"From: Tester <tester@example.invalid>",
		"Newsgroups: " + group,
	}
	if subject != "" {
		lines = append(lines, "Subject: "+subject)
	}
	lines = append(lines, "Date: Tue, 24 Jun 2003 19:30:12 +0200", "Message-ID: "+msgid)
	lines = append(lines, extra...)
	lines = append(lines, "Xref: up.example "+group+":12")
	return strings.Join(lines, "\n")
}

// fixOK is a good article of group.
func fixOK(msgid, group string, extra ...string) fixArticle {
	return fixArticle{msgid: msgid, head: fixHead(msgid, group, "subject of "+msgid, extra...),
		body: "body of " + msgid + "\nsecond line", path: "old.example!up.example!not-for-mail"}
}

// writeGroupDB creates an old-schema group database at file with arts (article numbers 1..n);
// wal leaves it in WAL mode with the rows in a pending -wal next to file (returned open: the
// caller closes the connection after copying, see TestBackupPendingWAL).
func writeGroupDB(t *testing.T, file string, arts []fixArticle, wal bool) *sql.DB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", "file:"+file)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(oldGroupSchema); err != nil {
		t.Fatalf("schema %s: %v", file, err)
	}
	if wal {
		if _, err := db.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0"); err != nil {
			t.Fatal(err)
		}
	}
	for i, a := range arts {
		var head, body any
		if a.head != "" {
			head, body = a.head, a.body
		}
		if _, err := db.Exec(`INSERT INTO articles (article_num, message_id, subject, path, headers_json, body_text, downloaded) VALUES (?, ?, 's', ?, ?, ?, ?)`,
			i+1, a.msgid, a.path, head, body, map[bool]int{true: 1, false: 0}[a.head != ""]); err != nil {
			t.Fatal(err)
		}
	}
	if wal {
		return db
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return nil
}

// makeBackup writes a backup folder: cfg/pugleaf.sq3 listing listed (name -> description) and
// one group database per entry of groups (keyed by the name its file is made for).
func makeBackup(t *testing.T, dir string, listed map[string]string, groups map[string][]fixArticle) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "cfg"), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(dir, "cfg", "pugleaf.sq3"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(oldMainSchema); err != nil {
		t.Fatal(err)
	}
	for name, desc := range listed {
		if _, err := db.Exec("INSERT INTO newsgroups (name, description) VALUES (?, ?)", name, desc); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for name, arts := range groups {
		writeGroupDB(t, database.GroupDBFile(dir, name), arts, false)
	}
}

// needDB skips a test that opens a database: OpenDatabase refuses euid < 1000.
func needDB(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" && os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
}

// setup sets the hostname and replaces newProcessor with one that does no DNS lookup and keeps
// the history (when enabled) under <data>/history; restored by the test cleanup.
func setup(t *testing.T) {
	t.Helper()
	needDB(t)
	oldHost, oldNew, oldEnable := processor.LocalNNTPHostname, newProcessor, history.ENABLE_HISTORY
	processor.LocalNNTPHostname = "test.invalid"
	newProcessor = testProcessor
	t.Cleanup(func() {
		processor.LocalNNTPHostname, newProcessor, history.ENABLE_HISTORY = oldHost, oldNew, oldEnable
	})
}

// testProcessor is processor.NewProcessorE without the hostname check.
func testProcessor(db *database.Database, hashLen int) (*processor.Processor, error) {
	cfg := history.DefaultConfig()
	cfg.HistoryDir = filepath.Join(db.GetDataDir(), "history")
	cfg.BatchTimeout = 50 // ms
	cfg.MaxConnections = 4
	cfg.UseShortHashLen = hashLen
	hist, err := history.NewHistory(cfg, db.WG)
	if err != nil {
		return nil, err
	}
	proc := &processor.Processor{
		DB:            db,
		History:       hist,
		MsgIdCache:    history.NewMsgIdItemCache(),
		ThreadCounter: processor.NewCounter(),
		LegacyCounter: processor.NewCounter(),
	}
	db.Batch.SetProcessor(proc)
	hist.SetDatabaseWorkChecker(db.Batch)
	return proc, nil
}

// run runs the tool with args and stop (nil: a fresh channel); it fails the test when the run
// does not return within testWait.
func run(t *testing.T, stop chan struct{}, args ...string) (int, *runSummary) {
	t.Helper()
	if stop == nil {
		stop = make(chan struct{})
	}
	type result struct {
		code int
		sum  *runSummary
	}
	done := make(chan result, 1)
	go func() {
		code := runWith(args, stop)
		done <- result{code, lastRun}
	}()
	select {
	case r := <-done:
		return r.code, r.sum
	case <-time.After(testWait):
		t.Fatalf("runWith %q did not return within %v", args, testWait)
		return 0, nil
	}
}

// installData creates an installed data directory with the newsgroups of groups.
func installData(t *testing.T, dir string, groups ...string) {
	t.Helper()
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dir
	cfg.BackupDir = filepath.Join(dir, "backups")
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		t.Fatalf("OpenDatabase %s: %v", dir, err)
	}
	for _, g := range groups {
		if err := processor.EnsureNewsgroup(db, g, ""); err != nil {
			t.Fatal(err)
		}
	}
	if !shutdown(nil, db) {
		t.Fatal("database shutdown failed")
	}
}

// snapshot returns path -> sha256 of every file below dir.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		rel, _ := filepath.Rel(dir, p)
		out[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// sameSnapshot fails the test when before and after differ.
func sameSnapshot(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	for p, h := range before {
		if after[p] != h {
			t.Errorf("%s: %s changed or removed", what, p)
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			t.Errorf("%s: %s was created", what, p)
		}
	}
}

// result returns the result of group in sum.
func result(t *testing.T, sum *runSummary, group string) groupResult {
	t.Helper()
	for _, r := range sum.Results {
		if r.Group == group {
			return r
		}
	}
	t.Fatalf("no result for %s in %+v", group, sum.Results)
	return groupResult{}
}

// queryInt runs a one-value query on the installed group database of group.
func queryInt(t *testing.T, dataDir, group, query string, args ...any) int {
	t.Helper()
	db, err := openInstalledRO(database.GroupDBFile(dataDir, group))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// storedArticle returns headers_json and body_text of msgid in the installed group.
func storedArticle(t *testing.T, dataDir, group, msgid string) (string, string) {
	t.Helper()
	db, err := openInstalledRO(database.GroupDBFile(dataDir, group))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var head, body string
	if err := db.QueryRow("SELECT headers_json, body_text FROM articles WHERE message_id = ?", msgid).Scan(&head, &body); err != nil {
		t.Fatalf("%s in %s: %v", msgid, group, err)
	}
	return head, body
}

const (
	gA = "t.backup.alpha" // in both main databases
	gB = "t.backup.beta"  // only in the backup: skipped, or created with -create-missing-groups
	gC = "t.backup.gamma" // installed, but not in the backup's newsgroups table (name from the articles)
)

// fixtureBackup is the backup of the main test: alpha has five good articles (the second a
// reply), an overview-only row, one without a Subject (refused by the processor) and one with
// an empty header block (refused by the build); beta two articles, gamma one; plus a group
// database whose name cannot be found.
func fixtureBackup(t *testing.T, dir string) {
	t.Helper()
	alpha := []fixArticle{
		fixOK("<a1@backup.test.invalid>", gA),
		fixOK("<a2@backup.test.invalid>", gA, "References: <a1@backup.test.invalid>"),
		fixOK("<a3@backup.test.invalid>", gA),
		{msgid: "<over@backup.test.invalid>"}, // overview only
		fixOK("<a4@backup.test.invalid>", gA),
		{msgid: "<nosubj@backup.test.invalid>", head: fixHead("<nosubj@backup.test.invalid>", gA, ""), body: "x"},
		{msgid: "<nohead@backup.test.invalid>", head: "\n", body: "x"},
		fixOK("<a5@backup.test.invalid>", gA),
	}
	makeBackup(t, dir, map[string]string{gA: "alpha group", gB: "beta group"}, map[string][]fixArticle{
		gA: alpha,
		gB: {fixOK("<b1@backup.test.invalid>", gB), fixOK("<b2@backup.test.invalid>", gB)},
		gC: {fixOK("<c1@backup.test.invalid>", gC)},
	})
	// a group database of a name nobody lists: unmapped
	writeGroupDB(t, database.GroupDBFile(dir, "t.backup.lost"), []fixArticle{fixOK("<l1@backup.test.invalid>", "other.group")}, false)
}

// TestCheckAndImport is the plan's main scenario: a check that writes nothing, an import that
// stores only the missing articles (without threads and without history), a re-run that stores
// nothing, a skipped and then created group, and a backup that is never changed.
func TestCheckAndImport(t *testing.T) {
	setup(t)
	root := t.TempDir()
	bak := filepath.Join(root, "bak")
	data := filepath.Join(root, "data")
	fixtureBackup(t, bak)
	installData(t, data, gA, gC)

	// some articles are already there: import a partial backup of alpha first
	part := filepath.Join(root, "part")
	makeBackup(t, part, map[string]string{gA: ""}, map[string][]fixArticle{
		gA: {fixOK("<a1@backup.test.invalid>", gA), fixOK("<a3@backup.test.invalid>", gA)},
	})
	if code, sum := run(t, nil, "-backup", part, "-data", data, "-no-threading", "-history=false"); code != 0 || sum.Stored != 2 {
		t.Fatalf("seed import: code %d, %+v", code, sum)
	}

	bakBefore := snapshot(t, bak)
	dataBefore := snapshot(t, data)

	code, sum := run(t, nil, "-backup", bak, "-data", data, "-check")
	if code != 0 {
		t.Fatalf("check: code %d", code)
	}
	sameSnapshot(t, "check, data directory", dataBefore, snapshot(t, data))
	if sum.Unmapped != 1 {
		t.Errorf("check: unmapped %d, want 1", sum.Unmapped)
	}
	if r := result(t, sum, gA); r.Rows != 8 || r.NoArticle != 1 || r.Present != 2 || r.Missing != 5 || r.Rejected != 2 || !r.InMain || !r.HasDB {
		t.Errorf("check alpha: %+v", r)
	}
	if r := result(t, sum, gB); r.InMain || r.HasDB || r.Missing != 2 || !r.Skipped {
		t.Errorf("check beta: %+v", r)
	}
	if r := result(t, sum, gC); !r.InMain || r.HasDB || r.Missing != 1 {
		t.Errorf("check gamma: %+v", r)
	}

	code, sum = run(t, nil, "-backup", bak, "-data", data, "-no-threading", "-history=false")
	if code != 0 {
		t.Fatalf("import: code %d, %+v", code, sum)
	}
	if r := result(t, sum, gA); r.Present != 2 || r.Stored != 3 || r.Rejected != 2 || r.NotStored != 0 || r.NoArticle != 1 {
		t.Errorf("import alpha: %+v", r)
	}
	if r := result(t, sum, gB); !r.Skipped || r.Stored != 0 {
		t.Errorf("import beta: %+v", r)
	}
	if r := result(t, sum, gC); r.Stored != 1 {
		t.Errorf("import gamma: %+v", r)
	}
	if sum.Skipped != 1 {
		t.Errorf("import: skipped %d, want 1", sum.Skipped)
	}
	// -no-threading: no thread rows; -history=false: no history index
	if n := queryInt(t, data, gA, "SELECT COUNT(*) FROM threads"); n != 0 {
		t.Errorf("threads rows in alpha: %d, want 0", n)
	}
	if n := queryInt(t, data, gA, "SELECT COUNT(*) FROM articles"); n != 5 {
		t.Errorf("articles in alpha: %d, want 5", n)
	}
	if fileExists(filepath.Join(data, "history")) {
		t.Errorf("-history=false created %s", filepath.Join(data, "history"))
	}
	// the stored article: original header and body, the old Path hop kept, Xref dropped
	head, body := storedArticle(t, data, gA, "<a2@backup.test.invalid>")
	if !strings.Contains(head, "Path: test.invalid!old.example!up.example!not-for-mail") ||
		!strings.Contains(head, "Message-ID: <a2@backup.test.invalid>") ||
		!strings.Contains(head, "References: <a1@backup.test.invalid>") ||
		strings.Contains(head, "Xref:") {
		t.Errorf("stored header of a2:\n%s", head)
	}
	if body != "body of <a2@backup.test.invalid>\nsecond line" {
		t.Errorf("stored body of a2: %q", body)
	}

	// a re-run stores nothing
	code, sum = run(t, nil, "-backup", bak, "-data", data, "-no-threading", "-history=false")
	if code != 0 || sum.Stored != 0 || sum.NotStored != 0 {
		t.Fatalf("re-run: code %d, %+v", code, sum)
	}
	if r := result(t, sum, gA); r.Present != 5 {
		t.Errorf("re-run alpha: %+v", r)
	}

	// beta is created on request, with the backup's description
	code, sum = run(t, nil, "-backup", bak, "-data", data, "-no-threading", "-history=false", "-create-missing-groups", "-groups", "t.backup.b*")
	if code != 0 || sum.Groups != 1 {
		t.Fatalf("create: code %d, %+v", code, sum)
	}
	if r := result(t, sum, gB); !r.Created || r.Stored != 2 {
		t.Errorf("create beta: %+v", r)
	}

	// the check now finds only the two refused articles of alpha missing
	code, sum = run(t, nil, "-backup", bak, "-data", data, "-check")
	if code != 0 || sum.Missing != 2 || sum.Rejected != 2 {
		t.Errorf("final check: code %d, missing %d, refused %d, want 2 and 2 (the refused ones)", code, sum.Missing, sum.Rejected)
	}

	sameSnapshot(t, "backup", bakBefore, snapshot(t, bak))
}

// TestImportThreadingAndHistory: without -no-threading the articles are threaded, and with
// -history the history index is written (the flags really switch something).
func TestImportThreadingAndHistory(t *testing.T) {
	setup(t)
	root := t.TempDir()
	bak := filepath.Join(root, "bak")
	data := filepath.Join(root, "data")
	makeBackup(t, bak, map[string]string{gA: ""}, map[string][]fixArticle{
		gA: {fixOK("<t1@backup.test.invalid>", gA), fixOK("<t2@backup.test.invalid>", gA, "References: <t1@backup.test.invalid>")},
	})
	installData(t, data, gA)
	code, sum := run(t, nil, "-backup", bak, "-data", data, "-history")
	if code != 0 || sum.Stored != 2 {
		t.Fatalf("import: code %d, %+v", code, sum)
	}
	if n := queryInt(t, data, gA, "SELECT COUNT(*) FROM threads"); n == 0 {
		t.Error("no threads rows without -no-threading")
	}
	if !fileExists(filepath.Join(data, "history")) {
		t.Error("-history did not create the history index")
	}
}

// TestBackupPendingWAL: a backup database with a pending -wal is read from a copy: its rows in
// the log are seen, and the backup files stay as they were (no -shm, the -wal unchanged).
func TestBackupPendingWAL(t *testing.T) {
	testPendingWAL(t, "tmp")
}

// TestBackupPendingWALOddTmpdir: the temporary copy is opened through an escaped URI, so a
// -tmpdir whose name holds "?", "%" and "#" still works (and no database appears elsewhere).
func TestBackupPendingWALOddTmpdir(t *testing.T) {
	testPendingWAL(t, "t?m%25p#x%")
}

// testPendingWAL is TestBackupPendingWAL with -tmpdir <root>/<tmpName>.
func testPendingWAL(t *testing.T, tmpName string) {
	t.Helper()
	setup(t)
	root := t.TempDir()
	bak := filepath.Join(root, "bak")
	data := filepath.Join(root, "data")
	makeBackup(t, bak, map[string]string{gA: ""}, nil)
	installData(t, data, gA)

	// write the group in WAL mode elsewhere and copy the database with its pending log
	src := filepath.Join(root, "src", "g.db")
	w := writeGroupDB(t, src, []fixArticle{fixOK("<w1@backup.test.invalid>", gA), fixOK("<w2@backup.test.invalid>", gA)}, true)
	dst := database.GroupDBFile(bak, gA)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"", "-wal"} {
		if err := copyFile(src+s, dst+s); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if !nonEmptyFile(dst + "-wal") {
		t.Fatal("fixture: no pending -wal")
	}
	before := snapshot(t, bak)
	tmp := filepath.Join(root, tmpName)
	if err := os.Mkdir(tmp, 0o755); err != nil {
		t.Fatal(err)
	}

	code, sum := run(t, nil, "-backup", bak, "-data", data, "-check", "-tmpdir", tmp)
	if code != 0 || sum.Missing != 2 {
		t.Fatalf("check: code %d, %+v", code, sum)
	}
	code, sum = run(t, nil, "-backup", bak, "-data", data, "-no-threading", "-tmpdir", tmp)
	if code != 0 || sum.Stored != 2 {
		t.Fatalf("import: code %d, %+v", code, sum)
	}
	sameSnapshot(t, "backup with a pending -wal", before, snapshot(t, bak))
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("temporary copies left in -tmpdir: %v", left)
	}
	// nothing but the directories of the test was created beside -tmpdir
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if n := e.Name(); n != "bak" && n != "data" && n != "src" && n != tmpName {
			t.Errorf("unexpected %s created in %s", n, root)
		}
	}
}

func TestFileDSN(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a?b%c#d")
	path := filepath.Join(dir, "g.db")
	dsn, err := fileDSN(path, url.Values{"mode": {"rw"}, "_busy_timeout": {"30000"}})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("%s: %v", dsn, err)
	}
	if u.Scheme != "file" || u.Path != path || u.Fragment != "" || u.Query().Get("mode") != "rw" || u.Query().Get("_busy_timeout") != "30000" {
		t.Errorf("dsn %s parses to path %q fragment %q query %v", dsn, u.Path, u.Fragment, u.Query())
	}
	if strings.Count(dsn, "?") != 1 {
		t.Errorf("dsn %s: the path is not escaped", dsn)
	}
}

// TestCreateMissingOnlyWithImportable: -create-missing-groups creates a group only for an
// article that passes the checks. A group with only refused articles, one with only overview
// rows and one whose backup database cannot be read are not created; a group whose first article
// is refused and whose second is good is created and gets the good one. -check says the same.
func TestCreateMissingOnlyWithImportable(t *testing.T) {
	setup(t)
	const (
		gRefused  = "t.backup.refused"
		gOverview = "t.backup.overview"
		gBroken   = "t.backup.broken"
		gMixed    = "t.backup.mixed"
	)
	root := t.TempDir()
	bak := filepath.Join(root, "bak")
	data := filepath.Join(root, "data")
	makeBackup(t, bak, map[string]string{gRefused: "", gOverview: "", gBroken: "", gMixed: ""}, map[string][]fixArticle{
		gRefused: {
			{msgid: "<r1@backup.test.invalid>", head: fixHead("<r1@backup.test.invalid>", gRefused, ""), body: "x"},
			{msgid: "<r2@backup.test.invalid>", head: "\n", body: "x"},
		},
		gOverview: {{msgid: "<o1@backup.test.invalid>"}, {msgid: "<o2@backup.test.invalid>"}},
		gMixed: {
			{msgid: "<m1@backup.test.invalid>", head: fixHead("<m1@backup.test.invalid>", gMixed, ""), body: "x"},
			fixOK("<m2@backup.test.invalid>", gMixed),
		},
	})
	broken := database.GroupDBFile(bak, gBroken)
	if err := os.MkdirAll(filepath.Dir(broken), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken, []byte(strings.Repeat("not a database ", 400)), 0o644); err != nil {
		t.Fatal(err)
	}
	installData(t, data, gA)

	code, sum := run(t, nil, "-backup", bak, "-data", data, "-check")
	if code != 1 || sum.Failed != 1 || sum.Creatable != 1 {
		t.Errorf("check: code %d, failed %d, would-create %d; want 1, 1, 1", code, sum.Failed, sum.Creatable)
	}
	if r := result(t, sum, gRefused); !r.Skipped || r.Creatable || r.Missing != 2 || r.Rejected != 2 {
		t.Errorf("check refused: %+v", r)
	}
	if r := result(t, sum, gOverview); !r.Skipped || r.Creatable || r.Missing != 0 || r.NoArticle != 2 {
		t.Errorf("check overview: %+v", r)
	}
	if r := result(t, sum, gMixed); !r.Skipped || !r.Creatable || r.Missing != 2 || r.Rejected != 1 {
		t.Errorf("check mixed: %+v", r)
	}
	if r := result(t, sum, gBroken); r.Err == nil || r.Creatable {
		t.Errorf("check broken: %+v", r)
	}

	code, sum = run(t, nil, "-backup", bak, "-data", data, "-no-threading", "-create-missing-groups")
	if code != 1 || sum.Failed != 1 || sum.Created != 1 || sum.Stored != 1 {
		t.Errorf("import: code %d, %+v; want code 1, one failed, one created, one stored", code, sum)
	}
	if r := result(t, sum, gRefused); r.Created || r.Rejected != 2 || r.Stored != 0 || r.Missing != 2 {
		t.Errorf("import refused: %+v", r)
	}
	if r := result(t, sum, gOverview); r.Created || r.NoArticle != 2 || r.Missing != 0 {
		t.Errorf("import overview: %+v", r)
	}
	if r := result(t, sum, gBroken); r.Created || r.Err == nil {
		t.Errorf("import broken: %+v", r)
	}
	if r := result(t, sum, gMixed); !r.Created || r.Rejected != 1 || r.Stored != 1 {
		t.Errorf("import mixed: %+v", r)
	}
	names, err := installedGroups(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{gRefused, gOverview, gBroken} {
		if names[g] {
			t.Errorf("group %s was created", g)
		}
		if fileExists(database.GroupDBFile(data, g)) {
			t.Errorf("group database of %s was created", g)
		}
	}
	if !names[gMixed] || queryInt(t, data, gMixed, "SELECT COUNT(*) FROM articles") != 1 {
		t.Errorf("group %s: created %t", gMixed, names[gMixed])
	}

	// the group removed from the main database again, its database left behind: m2 is found
	// there (read-only, before any group is created), m1 is refused, so the group is not
	// created again; -check says the same
	execMain(t, data, "DELETE FROM newsgroups WHERE name = ?", gMixed)
	code, sum = run(t, nil, "-backup", bak, "-data", data, "-check", "-groups", gMixed)
	if r := result(t, sum, gMixed); code != 0 || !r.Skipped || r.Creatable || !r.HasDB || r.Present != 1 || r.Missing != 1 || r.Rejected != 1 {
		t.Errorf("check left-behind database: code %d, %+v", code, r)
	}
	code, sum = run(t, nil, "-backup", bak, "-data", data, "-no-threading", "-create-missing-groups", "-groups", gMixed)
	if r := result(t, sum, gMixed); code != 0 || r.Created || r.InMain || r.Present != 1 || r.Missing != 1 || r.Rejected != 1 || r.Stored != 0 {
		t.Errorf("import left-behind database: code %d, %+v", code, r)
	}
	if names, err = installedGroups(data); err != nil {
		t.Fatal(err)
	}
	if names[gMixed] {
		t.Errorf("group %s was created again with nothing to store", gMixed)
	}
}

// execMain runs one statement on the installed main database of the data directory dir.
func execMain(t *testing.T, dir, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "cfg", "pugleaf.sq3"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(query, args...)
	if cerr := db.Close(); cerr != nil {
		t.Error(cerr)
	}
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// TestStopBeforeStart: a stop signal before the first group ends the run with 130.
func TestStopBeforeStart(t *testing.T) {
	setup(t)
	root := t.TempDir()
	bak := filepath.Join(root, "bak")
	data := filepath.Join(root, "data")
	makeBackup(t, bak, map[string]string{gA: ""}, map[string][]fixArticle{gA: {fixOK("<s1@backup.test.invalid>", gA)}})
	installData(t, data, gA)
	stop := make(chan struct{})
	close(stop)
	if code, sum := run(t, stop, "-backup", bak, "-data", data, "-no-threading"); code != 130 || sum.Stored != 0 {
		t.Fatalf("code %d, %+v, want 130 and nothing stored", code, sum)
	}
}

// TestCheckNeedsInstalledMainDB: -check on a data directory without a main database fails
// and creates nothing there.
func TestCheckNeedsInstalledMainDB(t *testing.T) {
	root := t.TempDir()
	bak := filepath.Join(root, "bak")
	data := filepath.Join(root, "data")
	makeBackup(t, bak, map[string]string{gA: ""}, map[string][]fixArticle{gA: {fixOK("<n1@backup.test.invalid>", gA)}})
	if code, _ := run(t, nil, "-backup", bak, "-data", data, "-check"); code != 1 {
		t.Fatalf("code %d, want 1", code)
	}
	if fileExists(data) {
		t.Errorf("-check created %s", data)
	}
}

func TestCommandLine(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{
		{},
		{"-backup", filepath.Join(root, "missing")},
		{"-backup", root, "-data", root},
		{"-backup", root, "-max-batch", "5"},
		{"-backup", root, "-parallel", "0"},
		{"-backup", root, "-groups", "bad group"},
		{"-backup", root, "-groups", "[x"},
		{"-backup", root, "extra"},
	} {
		if code := runWith(args, make(chan struct{})); code != 2 {
			t.Errorf("%q: code %d, want 2", args, code)
		}
	}
	if code := runWith([]string{"-help"}, make(chan struct{})); code != 0 {
		t.Errorf("-help: code %d", code)
	}
}

func TestBuildArticle(t *testing.T) {
	r := backupRow{MsgID: "<x@y.invalid>", Head: fixHead("<x@y.invalid>", gA, "s") + "\n\n", Body: "b1\n\nb3",
		Path: "old.example!up.example!not-for-mail", Article: true}
	art, err := buildArticle(r)
	if err != nil {
		t.Fatal(err)
	}
	if art.Path != r.Path || art.BodyText != r.Body || art.Subject != "s" || art.MessageID != r.MsgID {
		t.Errorf("article: path %q body %q subject %q", art.Path, art.BodyText, art.Subject)
	}
	// the default path column keeps the header's Path
	r.Path = oldDefaultPath
	if art, err = buildArticle(r); err != nil || art.Path != "up.example!not-for-mail" {
		t.Errorf("default path: %q, %v", art.Path, err)
	}
	if _, err := buildArticle(backupRow{MsgID: "<x@y.invalid>", Head: "\n\n"}); err == nil {
		t.Error("an empty header block was built")
	}
}

func TestGroupPatterns(t *testing.T) {
	p, err := parseGroupPatterns(" comp.lang.*, sci.physics.research ,,")
	if err != nil || len(p) != 2 {
		t.Fatalf("%q, %v", p, err)
	}
	groups := []backupGroup{{Name: "comp.lang.c"}, {Name: "comp.os.linux"}, {Name: "sci.physics.research"}}
	got := filterGroups(groups, p)
	if len(got) != 2 || got[0].Name != "comp.lang.c" || got[1].Name != "sci.physics.research" {
		t.Errorf("filter: %+v", got)
	}
	if len(filterGroups(groups, nil)) != 3 {
		t.Error("no pattern must select every group")
	}
}

func TestExitCode(t *testing.T) {
	for _, c := range []struct {
		s    runSummary
		want int
	}{
		{runSummary{}, 0},
		{runSummary{Rejected: 3}, 0},
		{runSummary{Failed: 1}, 1},
		{runSummary{NotStored: 1}, 1},
		{runSummary{Fatal: true}, 1},
		{runSummary{Stopped: true, Failed: 1}, 130},
	} {
		if got := c.s.exitCode(); got != c.want {
			t.Errorf("%+v: %d, want %d", c.s, got, c.want)
		}
	}
}
