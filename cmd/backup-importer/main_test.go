package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
)

// oldArticles is the articles table of a backup group database (go-pugleaf of September 2025,
// migration 0001_single_db_schema.sql as of 2025-09-03).
const oldArticles = `CREATE TABLE articles (
    article_num INTEGER PRIMARY KEY, message_id TEXT NOT NULL UNIQUE, subject TEXT, from_header TEXT,
    date_sent DATETIME, date_string TEXT, "references" TEXT, bytes INTEGER, lines INTEGER,
    reply_count INTEGER DEFAULT 0, path TEXT DEFAULT 'not-for-mail', headers_json TEXT, body_text TEXT,
    downloaded INTEGER NOT NULL DEFAULT 0, imported_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    spam INTEGER DEFAULT 0 NOT NULL, hide INTEGER DEFAULT 0 NOT NULL)`

const group = "t.backup.alpha"

func execAll(t *testing.T, file string, stmts ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// makeBackup writes a backup folder with group and the articles numbered nums (message-id <a<n>@x>).
func makeBackup(t *testing.T, dir string, nums ...int) {
	t.Helper()
	execAll(t, filepath.Join(dir, "cfg", "pugleaf.sq3"), cfgStmts(group)...)
	execAll(t, database.GroupDBFile(dir, group), groupStmts(nums...)...)
}

// cfgStmts create the backup's newsgroups table with names.
func cfgStmts(names ...string) []string {
	stmts := []string{"CREATE TABLE newsgroups (id INTEGER PRIMARY KEY, name TEXT UNIQUE NOT NULL, description TEXT, message_count INTEGER)"}
	for _, name := range names {
		stmts = append(stmts, "INSERT INTO newsgroups (name, description) VALUES ('"+name+"', 'a group')")
	}
	return stmts
}

// groupStmts create a backup group's articles table with the articles numbered nums.
func groupStmts(nums ...int) []string {
	stmts := []string{oldArticles}
	for _, n := range nums {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO articles (article_num, message_id, subject, from_header, path, headers_json, body_text, downloaded)
			VALUES (%d, '<a%d@x>', 's%d', 'f', 'old!not-for-mail', 'Subject: s%d', 'body %d', 1)`, n, n, n, n, n))
	}
	return stmts
}

// walCopy runs stmts on a new database src in WAL mode without a checkpoint and copies src and its
// -wal to dst while the connection is open, so the rows of dst are only in its -wal.
func walCopy(t *testing.T, src, dst string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite3", src)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, s := range append([]string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0"}, stmts...) {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal"} {
		b, err := os.ReadFile(src + suffix)
		if err == nil {
			err = os.WriteFile(dst+suffix, b, 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// install creates an installed data directory.
func install(t *testing.T, data string) {
	t.Helper()
	cfg := database.DefaultDBConfig()
	cfg.DataDir = data
	cfg.BackupDir = filepath.Join(data, "backups")
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		t.Fatal(err)
	}
	close(db.StopChan)
	db.WG.Wait()
	if err := db.Shutdown(); err != nil {
		t.Fatal(err)
	}
}

// files returns size and modification time of every file below dir.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			out[p] = fmt.Sprint(fi.Size(), fi.ModTime().UnixNano())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// state returns the message-ids of the installed group in number order and its main counters.
func state(t *testing.T, data string) string {
	t.Helper()
	gdb, err := sql.Open("sqlite3", "file:"+database.GroupDBFile(data, group)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer gdb.Close()
	rows, err := gdb.Query("SELECT article_num, message_id, body_text FROM articles ORDER BY article_num")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := ""
	for rows.Next() {
		var num int64
		var id, body string
		if err := rows.Scan(&num, &id, &body); err != nil {
			t.Fatal(err)
		}
		out += fmt.Sprintf("%d=%s(%s) ", num, id, body)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	mdb, err := sql.Open("sqlite3", "file:"+filepath.Join(data, "cfg", "pugleaf.sq3")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer mdb.Close()
	var count, last, high int64
	if err := mdb.QueryRow("SELECT message_count, last_article, high_water FROM newsgroups WHERE name = ?", group).Scan(&count, &last, &high); err != nil {
		t.Fatal(err)
	}
	return out + fmt.Sprintf("count=%d last=%d high=%d", count, last, high)
}

// rowsIn returns the number of rows of table in DATA/backup-import.db.
func rowsIn(t *testing.T, data, table string) int {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(data, "backup-import.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestCopy: a backup group whose articles are partly in the installed group already ends up
// with every article once (the missing ones numbered after the installed ones); a second run
// changes nothing.
func TestCopy(t *testing.T) {
	if os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
	database.NO_CACHE_BOOT = true
	database.DBidleTimeOut = 15 * time.Second
	root := t.TempDir()
	part, full, data := filepath.Join(root, "part"), filepath.Join(root, "full"), filepath.Join(root, "data")
	makeBackup(t, part, 2)
	makeBackup(t, full, 1, 2, 3)
	if err := run(full, data, ""); err == nil {
		t.Fatal("a -data without a main database was accepted")
	}
	if _, err := os.Stat(data); err == nil {
		t.Fatal("the refused run created -data")
	}
	// an installed data directory without the group: the partial backup creates it with article 2
	install(t, data)
	if err := run(part, data, ""); err != nil {
		t.Fatal(err)
	}
	if got, want := state(t, data), "1=<a2@x>(body 2) count=1 last=1 high=1"; got != want {
		t.Fatalf("after the partial backup: %s, want %s", got, want)
	}
	if err := run(full, data, "other.*"); err != nil {
		t.Fatal(err)
	}
	if got, want := state(t, data), "1=<a2@x>(body 2) count=1 last=1 high=1"; got != want {
		t.Fatalf("-groups other.* copied: %s", got)
	}
	want := "1=<a2@x>(body 2) 2=<a1@x>(body 1) 3=<a3@x>(body 3) count=3 last=3 high=3"
	for i := 1; i <= 2; i++ {
		if err := run(full, data, "t.backup.*"); err != nil {
			t.Fatal(err)
		}
		if got := state(t, data); got != want {
			t.Errorf("run %d: %s, want %s", i, got, want)
		}
	}
	// the group handed out numbers up to 10 before (expired since): article 4 gets 11
	execAll(t, database.GroupDBFile(data, group), "UPDATE article_num_seq SET last_num = 10 WHERE id = 1")
	more := filepath.Join(root, "more")
	makeBackup(t, more, 1, 2, 3, 4)
	if err := run(more, data, ""); err != nil {
		t.Fatal(err)
	}
	if got, want := state(t, data), "1=<a2@x>(body 2) 2=<a1@x>(body 1) 3=<a3@x>(body 3) 11=<a4@x>(body 4) count=4 last=11 high=11"; got != want {
		t.Errorf("after last_num 10: %s, want %s", got, want)
	}
	// an installed overview-only row (no body) gets the article of the backup and keeps its
	// number; a complete installed row with downloaded=0 (recover-db -reorder-by-datesent) stays
	execAll(t, database.GroupDBFile(data, group),
		"INSERT INTO articles (article_num, message_id, subject, downloaded) VALUES (12, '<a5@x>', 's5', 0)",
		"INSERT INTO articles (article_num, message_id, subject, body_text, downloaded) VALUES (13, '<a6@x>', 's6', 'mine', 0)")
	execAll(t, filepath.Join(data, "cfg", "pugleaf.sq3"), "UPDATE newsgroups SET message_count = message_count + 2, last_article = 13, high_water = 13")
	five := filepath.Join(root, "five")
	makeBackup(t, five, 1, 2, 3, 4, 5, 6)
	if err := run(five, data, ""); err != nil {
		t.Fatal(err)
	}
	if got, want := state(t, data), "1=<a2@x>(body 2) 2=<a1@x>(body 1) 3=<a3@x>(body 3) 11=<a4@x>(body 4) 12=<a5@x>(body 5) 13=<a6@x>(mine) count=6 last=13 high=13"; got != want {
		t.Errorf("after the overview-only row: %s, want %s", got, want)
	}
}

// TestWALBackup: the names in the backup's main database are read also when they are only in its
// -wal; a group database with a pending -wal is refused (the run fails, the other groups are
// copied, the refused group is not created); a group database in WAL mode that is checkpointed,
// with no -wal and then with an empty one, is copied; the backup files stay unchanged.
func TestWALBackup(t *testing.T) {
	if os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
	database.NO_CACHE_BOOT = true
	root := t.TempDir()
	bak, data := filepath.Join(root, "bak"), filepath.Join(root, "data")
	const pending = "t.backup.pending"
	walCopy(t, filepath.Join(root, "cfg.sq3"), filepath.Join(bak, "cfg", "pugleaf.sq3"), cfgStmts(group, pending)...)
	gfile := database.GroupDBFile(bak, group)
	execAll(t, gfile, append(append([]string{"PRAGMA journal_mode=WAL"}, groupStmts(1, 2)...), "PRAGMA wal_checkpoint(TRUNCATE)")...)
	if b, err := os.ReadFile(gfile); err != nil || len(b) < 20 || b[18] != 2 || b[19] != 2 {
		t.Fatalf("%s is not in WAL mode: %v", gfile, err)
	}
	if _, err := os.Stat(gfile + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("%s-wal: %v, want none", gfile, err)
	}
	walCopy(t, filepath.Join(root, "pending.db"), database.GroupDBFile(bak, pending), groupStmts(1)...)
	install(t, data)
	before := files(t, bak)
	if err := run(bak, data, ""); err == nil || err.Error() != "1 groups failed" {
		t.Errorf("run: %v, want 1 groups failed", err)
	}
	if got, want := state(t, data), "1=<a1@x>(body 1) 2=<a2@x>(body 2) count=2 last=2 high=2"; got != want {
		t.Errorf("%s: %s, want %s", group, got, want)
	}
	if _, err := os.Stat(database.GroupDBFile(data, pending)); err == nil {
		t.Errorf("the refused group %s got a group database", pending)
	}
	if after := files(t, bak); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("backup files changed:\n%v\n%v", before, after)
	}
	if err := os.WriteFile(gfile+"-wal", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(bak, data, ""); err == nil || err.Error() != "1 groups failed" {
		t.Errorf("run with an empty -wal: %v, want 1 groups failed", err)
	}
	if got, want := state(t, data), "1=<a1@x>(body 1) 2=<a2@x>(body 2) count=2 last=2 high=2"; got != want {
		t.Errorf("%s with an empty -wal: %s, want %s", group, got, want)
	}
}

func TestCheckPatterns(t *testing.T) {
	for _, ok := range []string{"", "comp.lang.*, sci.misc", "a.[bc]"} {
		if err := checkPatterns(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"[x", "comp.*,a[", "a\\"} {
		if err := checkPatterns(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// TestChunkBoundary: with chunks of 2 backup article numbers, 5 backup articles of which 2 are
// installed already are copied over three chunks: every article once, the new ones numbered
// densely after the installed ones in the backup's order (the base read again per chunk), the
// counters right; a rerun changes nothing.
func TestChunkBoundary(t *testing.T) {
	if os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
	database.NO_CACHE_BOOT = true
	old := chunkRows
	chunkRows = 2
	t.Cleanup(func() { chunkRows = old })
	root := t.TempDir()
	part, full, data := filepath.Join(root, "part"), filepath.Join(root, "full"), filepath.Join(root, "data")
	makeBackup(t, part, 2, 4)
	makeBackup(t, full, 1, 2, 3, 4, 5)
	install(t, data)
	if err := run(part, data, ""); err != nil {
		t.Fatal(err)
	}
	if got, want := state(t, data), "1=<a2@x>(body 2) 2=<a4@x>(body 4) count=2 last=2 high=2"; got != want {
		t.Fatalf("installed: %s, want %s", got, want)
	}
	want := "1=<a2@x>(body 2) 2=<a4@x>(body 4) 3=<a1@x>(body 1) 4=<a3@x>(body 3) 5=<a5@x>(body 5) count=5 last=5 high=5"
	for i := 1; i <= 2; i++ {
		if err := run(full, data, ""); err != nil {
			t.Fatal(err)
		}
		if got := state(t, data); got != want {
			t.Errorf("run %d: %s, want %s", i, got, want)
		}
	}
}

// TestLiveWriters (issues.md #5): a writer that committed its row to the group database but has
// not yet added it to message_count, and an expiry that deleted a row but has not yet subtracted
// it, while a backup is copied: after both finish message_count matches the stored rows.
func TestLiveWriters(t *testing.T) {
	if os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
	database.NO_CACHE_BOOT = true
	root := t.TempDir()
	data := filepath.Join(root, "data")
	install(t, data)
	gfile, cfg := database.GroupDBFile(data, group), filepath.Join(data, "cfg", "pugleaf.sq3")
	b1, b2 := filepath.Join(root, "b1"), filepath.Join(root, "b2")
	makeBackup(t, b1, 1)
	makeBackup(t, b2, 2)
	if err := run(b1, data, ""); err != nil {
		t.Fatal(err)
	}
	// the writer: its row is committed, its increment follows the copy
	execAll(t, gfile, "INSERT INTO articles (article_num, message_id, subject, body_text, downloaded) VALUES (2, '<w@x>', 'w', 'live', 1)")
	if err := run(b2, data, ""); err != nil {
		t.Fatal(err)
	}
	execAll(t, cfg, "UPDATE newsgroups SET message_count = message_count + 1, last_article = MAX(last_article, 2), high_water = MAX(high_water, 2)")
	if got, want := state(t, data), "1=<a1@x>(body 1) 2=<w@x>(live) 3=<a2@x>(body 2) count=3 last=3 high=3"; got != want {
		t.Errorf("writer: %s, want %s", got, want)
	}
	// the expiry: its row is deleted, its decrement follows the copy
	execAll(t, gfile, "DELETE FROM articles WHERE message_id = '<w@x>'")
	b3 := filepath.Join(root, "b3")
	makeBackup(t, b3, 3)
	if err := run(b3, data, ""); err != nil {
		t.Fatal(err)
	}
	execAll(t, cfg, "UPDATE newsgroups SET message_count = message_count - 1")
	if got, want := state(t, data), "1=<a1@x>(body 1) 3=<a2@x>(body 2) 4=<a3@x>(body 3) count=3 last=4 high=4"; got != want {
		t.Errorf("expiry: %s, want %s", got, want)
	}
}

// TestStatErrors (issues.md #13): a group database the importer cannot stat, or whose -wal it
// cannot stat, fails the run and is not listed as imported; once readable it is copied.
func TestStatErrors(t *testing.T) {
	if os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
	database.NO_CACHE_BOOT = true
	root := t.TempDir()
	bak, data := filepath.Join(root, "bak"), filepath.Join(root, "data")
	makeBackup(t, bak, 1, 2)
	install(t, data)
	gfile := database.GroupDBFile(bak, group)
	// a -wal that is a symlink to itself: stat fails with ELOOP
	if err := os.Symlink(filepath.Base(gfile)+"-wal", gfile+"-wal"); err != nil {
		t.Fatal(err)
	}
	if err := run(bak, data, ""); err == nil || err.Error() != "1 groups failed" {
		t.Errorf("run with an unreadable -wal: %v, want 1 groups failed", err)
	}
	if n := rowsIn(t, data, "imported"); n != 0 {
		t.Fatalf("an unreadable -wal was listed as imported (%d rows)", n)
	}
	if err := os.Remove(gfile + "-wal"); err != nil {
		t.Fatal(err)
	}
	// a directory without search permission: stat of the group database fails with EACCES
	dir := filepath.Dir(gfile)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if err := run(bak, data, ""); err == nil || err.Error() != "1 groups failed" {
		t.Errorf("run with an unreadable group database: %v, want 1 groups failed", err)
	}
	if n := rowsIn(t, data, "imported"); n != 0 {
		t.Fatalf("an unreadable group database was listed as imported (%d rows)", n)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := run(bak, data, ""); err != nil {
		t.Fatal(err)
	}
	if got, want := state(t, data), "1=<a1@x>(body 1) 2=<a2@x>(body 2) count=2 last=2 high=2"; got != want {
		t.Errorf("after the retry: %s, want %s", got, want)
	}
}
