package database

import (
	"database/sql"
	"testing"

	"github.com/mattn/go-sqlite3"
)

// TestRRLazyChunkHoldsWriteLock: another writer that wants to commit while a chunk is being read
// has to wait, so the chunk is read once. The chunk's read calls length() for every article; the
// connection of this test replaces that function with one that lets the other writer try.
func TestRRLazyChunkHoldsWriteLock(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	db.dbconfig.DisableThreading = true
	group := w0Name("rr6.lock")
	task := db.Batch.GetOrCreateTasksMapKey(group)
	thrIntakeRun(t, db, task, thrIntakeArticle(thrIntakeMsgID("a"), 1, nil, task))
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()
	var seq int
	var name, file string
	if err := groupDB.DB.QueryRow("PRAGMA database_list").Scan(&seq, &name, &file); err != nil {
		t.Fatalf("database_list: %v", err)
	}

	other, err := sql.Open("sqlite3", file+"?_busy_timeout=0")
	if err != nil {
		t.Fatalf("open the other writer: %v", err)
	}
	defer other.Close()
	const otherWrite = "UPDATE article_num_seq SET last_num = last_num + 1 WHERE id = 1"
	reads := 0
	var otherErr error
	driver := w0Name("rr6_sqlite3")
	sql.Register(driver, &sqlite3.SQLiteDriver{ConnectHook: func(conn *sqlite3.SQLiteConn) error {
		return conn.RegisterFunc("length", func(b []byte) int64 {
			if reads++; reads == 1 {
				_, otherErr = other.Exec(otherWrite)
			}
			return int64(len(b))
		}, false)
	}})
	pool, err := sql.Open(driver, file)
	if err != nil {
		t.Fatalf("open the threader's connection: %v", err)
	}
	defer pool.Close()

	placed, _, err := db.threadPendingChunk(&GroupDB{Newsgroup: group, DB: pool}, 1, 1, 10)
	if err != nil || placed != 1 {
		t.Fatalf("threadPendingChunk: placed %d, err %v; want 1", placed, err)
	}
	if reads != 1 || !isRetryableError(otherErr) {
		t.Errorf("the chunk was read %d times, the other writer got %v; want 1 and a locked database", reads, otherErr)
	}
	if _, err := other.Exec(otherWrite); err != nil {
		t.Errorf("the other writer after the chunk: %v", err)
	}
}
