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
	execAll(t, filepath.Join(dir, "cfg", "pugleaf.sq3"),
		"CREATE TABLE newsgroups (id INTEGER PRIMARY KEY, name TEXT UNIQUE NOT NULL, description TEXT)",
		"INSERT INTO newsgroups (name, description) VALUES ('"+group+"', 'alpha group')")
	stmts := []string{oldArticles}
	for _, n := range nums {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO articles (article_num, message_id, subject, from_header, path, headers_json, body_text, downloaded)
			VALUES (%d, '<a%d@x>', 's%d', 'f', 'old!not-for-mail', 'Subject: s%d', 'body %d', 1)`, n, n, n, n, n))
	}
	execAll(t, database.GroupDBFile(dir, group), stmts...)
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
	// an installed data directory that has article 2 already (the group is created by the run)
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
}
