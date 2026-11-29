package main

// Tests of plan sqlite-pagesize-64k: recover-db -convert-pagesize converts the group database
// files offline and never creates a missing one. The database lives below t.TempDir();
// ./data is never used, and recoverExit (it ends the process) is never called.

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

func TestConvertGroupsPageSize(t *testing.T) {
	db := adfOptOpenDB(t)
	dataDir := db.GetDataDir()
	const group, missing = "pagesize.recover.test", "pagesize.recover.missing"

	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	for i := 1; i <= 50; i++ {
		if _, err := g.DB.Exec("INSERT INTO articles (article_num, message_id) VALUES (?, ?)", i, fmt.Sprintf("<ps.%d@recover.invalid>", i)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := db.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
	path := database.GroupDBFile(dataDir, group)
	old := 4096
	if database.DefaultSQLitePageSize == 4096 {
		old = 65536
	}
	res, err := database.ConvertPageSize(context.Background(), path, database.ConvertOptions{PageSize: old, JournalMode: "WAL", TempDir: t.TempDir()})
	if err != nil || res.Status != database.ConvertDone {
		t.Fatalf("seed: convert to %d: %v %v", old, res.Status, err)
	}

	groups := []*models.Newsgroup{{Name: missing}, {Name: group}}
	// -convert-pagesize-min-mb: the small file is only counted
	tot := convertGroupsPageSize(context.Background(), dataDir, groups, database.DefaultSQLitePageSize, 1, 0, true)
	if tot.TooSmall != 1 || tot.Converted != 0 || tot.Missing != 1 {
		t.Fatalf("min 1 MiB: totals %+v, want 1 too small and 1 missing", tot)
	}
	if ps, _, _ := database.ReadSQLitePageSize(path); ps != old {
		t.Fatalf("min 1 MiB: page size %d, want %d (unchanged)", ps, old)
	}
	tot = convertGroupsPageSize(context.Background(), dataDir, groups, database.DefaultSQLitePageSize, 0, 0, true)
	if tot.Converted != 1 || tot.Missing != 1 || tot.Failed != 0 || tot.Busy != 0 {
		t.Fatalf("totals %+v, want 1 converted and 1 missing", tot)
	}
	ps, ok, err := database.ReadSQLitePageSize(path)
	if err != nil || !ok || ps != database.DefaultSQLitePageSize {
		t.Fatalf("page size after -convert-pagesize: %d %v %v", ps, ok, err)
	}
	if _, err := os.Stat(database.GroupDBFile(dataDir, missing)); !os.IsNotExist(err) {
		t.Fatalf("a database file was created for the missing group: %v", err)
	}

	g, err = db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.ForceCloseGroupDB(g); err != nil {
			t.Error(err)
		}
	}()
	var n int
	var mode string
	if err := g.DB.QueryRow("SELECT COUNT(*) FROM articles").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := g.DB.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if n != 50 || mode != "wal" {
		t.Fatalf("after the conversion: %d articles, journal_mode %q; want 50 and wal", n, mode)
	}

	// a second run has nothing to do
	tot = convertGroupsPageSize(context.Background(), dataDir, groups[1:], database.DefaultSQLitePageSize, 0, 0, false)
	if tot.Converted != 0 || tot.Unchanged != 1 {
		t.Fatalf("second run totals %+v", tot)
	}
}
