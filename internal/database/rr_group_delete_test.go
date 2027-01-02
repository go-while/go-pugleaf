package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// rr11Article stores a complete article: number, message-id, date, body.
const rr11Article = `INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string,
	"references", bytes, lines, path, headers_json, body_text)
	VALUES (?, ?, 'subject', 'from', ?, 'date', '', 1, 1, 'path', 'Subject: subject', ?)`

// TestRRDeletedGroupComesBackEmpty: the articles go with a deleted group, also while a reader
// holds its database open, and an active group in a bulk delete keeps its articles.
func TestRRDeletedGroupComesBackEmpty(t *testing.T) {
	db := w0DB(t)
	single, bulk, active := fuQueriesGroup(t, false), fuQueriesGroup(t, false), fuQueriesGroup(t, true)
	for _, name := range []string{single, bulk, active} {
		adfBatchExec(t, db, name, rr11Article, 1, adfBatchMsgID(), "2024-01-01 10:00:00", "old")
		g, err := db.GetGroupDB(name)
		if err != nil {
			t.Fatal(err)
		}
		defer g.Return()                                    // a reader that still holds the database
		if _, err := db.GetArticleByNum(g, 1); err != nil { // it is in the article cache now
			t.Fatalf("article of %s before the delete: %v", name, err)
		}
	}

	if ok, err := db.DeleteNewsgroup(single); err != nil || !ok {
		t.Fatalf("DeleteNewsgroup = %v, %v; want true, nil", ok, err)
	}
	if n, err := db.BulkDeleteNewsgroups([]string{bulk, active}); err != nil || n != 1 {
		t.Fatalf("BulkDeleteNewsgroups = %d, %v; want 1, nil", n, err)
	}

	for name, kept := range map[string]bool{single: false, bulk: false, active: true} {
		if _, err := os.Stat(GroupDBFile(db.GetDataDir(), name)); (err == nil) != kept {
			t.Errorf("%s: stat of the database file: %v, want it kept: %v", name, err, kept)
		}
		g, err := db.GetGroupDB(name) // what a group created again under this name opens
		if err != nil {
			t.Fatalf("GetGroupDB(%s) after the delete: %v", name, err)
		}
		if _, err := db.GetArticleByNum(g, 1); (err == nil) != kept {
			t.Errorf("%s: old article 1 after the delete: %v, want it there: %v", name, err, kept)
		}
		g.Return()
	}
}

// TestRRRecreatedGroupKeepsFiles: a group created again between the delete of its row and the
// removal of its files (a bulk delete removes them group by group) keeps the files.
func TestRRRecreatedGroupKeepsFiles(t *testing.T) {
	db := w0DB(t)
	name := fuQueriesGroup(t, true)
	adfBatchExec(t, db, name, rr11Article, 1, adfBatchMsgID(), "2024-01-01 10:00:00", "new")
	if err := db.removeDeletedGroupDB(name); err == nil {
		t.Error("no error for a group that exists again")
	}
	if _, err := os.Stat(GroupDBFile(db.GetDataDir(), name)); err != nil {
		t.Errorf("the database file of the new group is gone: %v", err)
	}
}

// TestRRGroupFilesRemovedUnderLock: nobody can write to the main database, and so create the
// group again, while the files of a deleted group are being removed.
func TestRRGroupFilesRemovedUnderLock(t *testing.T) {
	db := w0DB(t)
	var file string
	if err := db.mainDB.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite3", "file:"+file+"?_busy_timeout=0&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	db.MainMutex.Lock() // the removal stops here, after its check
	done := make(chan error, 1)
	go func() { done <- db.removeDeletedGroupDB(w0Name("rr11.lock")) }()
	locked := false
	for end := time.Now().Add(testWait); !locked && time.Now().Before(end); time.Sleep(time.Millisecond) {
		tx, err := other.Begin()
		if err != nil {
			locked = true
		} else if err := tx.Rollback(); err != nil {
			t.Error(err)
		}
	}
	db.MainMutex.Unlock()
	if err := <-done; err != nil {
		t.Errorf("removeDeletedGroupDB: %v", err)
	}
	if !locked {
		t.Error("the main database took a write lock of another connection during the removal")
	}
}

// TestRRDeletedGroupFileLeft: a file that cannot be removed is reported, the delete stands.
func TestRRDeletedGroupFileLeft(t *testing.T) {
	db := w0DB(t)
	name := fuQueriesGroup(t, false)
	file := GroupDBFile(db.GetDataDir(), name)
	if err := os.MkdirAll(filepath.Join(file, "x"), 0o755); err != nil { // a directory with content in its place
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(file)) })
	ok, err := db.DeleteNewsgroup(name)
	if !ok || err == nil || !strings.Contains(err.Error(), "is deleted, but") {
		t.Errorf("DeleteNewsgroup = %v, %v; want true and an error about the files", ok, err)
	}
	if id := fuQueriesNewsgroupID(t, name); id != 0 {
		t.Errorf("newsgroup row is still there (id %d)", id)
	}
}
