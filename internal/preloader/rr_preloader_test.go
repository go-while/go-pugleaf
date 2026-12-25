package preloader

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// rr4OpenDB opens a scratch main database below t.TempDir() and tears it down at the end of
// the test.
func rr4OpenDB(t *testing.T) *database.Database {
	t.Helper()
	if runtime.GOOS != "windows" && os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
	dir := t.TempDir()
	database.NO_CACHE_BOOT = true
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dir
	cfg.BackupDir = filepath.Join(dir, "backups")
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	t.Cleanup(func() {
		close(db.StopChan)
		db.WG.Wait()
		if err := db.Shutdown(); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return db
}

// The watermark repair writes the empty marks of a group that never got an article without
// creating its database file, and still reads the marks of a group that has articles.
func TestRRRepairWatermarksCreatesNoGroupFile(t *testing.T) {
	db := rr4OpenDB(t)
	for _, ng := range []*models.Newsgroup{
		{Name: "rr4.unused", Active: true, LastArticle: 77, MessageCount: 5, HighWater: 77, LowWater: 9},
		{Name: "rr4.used", Active: true},
	} {
		if err := db.InsertNewsgroup(ng); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", ng.Name, err)
		}
	}
	gdb, err := db.GetGroupDB("rr4.used")
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	_, err = gdb.DB.Exec(`INSERT INTO articles (article_num, message_id) VALUES (3, '<rr4-3@rs>'), (4, '<rr4-4@rs>')`)
	gdb.Return()
	if err != nil {
		t.Fatalf("insert articles: %v", err)
	}

	if err := RepairNewsgroupWatermarks(context.Background(), db); err != nil {
		t.Fatalf("RepairNewsgroupWatermarks: %v", err)
	}
	if _, err := os.Stat(database.GroupDBFile(db.GetDataDir(), "rr4.unused")); !os.IsNotExist(err) {
		t.Errorf("the repair created the database file of rr4.unused (stat: %v)", err)
	}
	for name, want := range map[string][4]int64{"rr4.unused": {0, 0, 0, 1}, "rr4.used": {4, 2, 4, 3}} {
		ng, err := db.MainDBGetNewsgroup(name)
		if err != nil {
			t.Fatalf("MainDBGetNewsgroup %s: %v", name, err)
		}
		if got := [4]int64{ng.LastArticle, ng.MessageCount, int64(ng.HighWater), int64(ng.LowWater)}; got != want {
			t.Errorf("%s: last_article, message_count, high_water, low_water = %v, want %v", name, got, want)
		}
	}
}

// A descriptions file named on the command line that does not exist fails the import.
func TestRRMissingDescriptionsFileFailsImport(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "newsgroups.missing")
	if err := LoadNewsgroupsFromFiles(context.Background(), nil, "", missing, true); err == nil {
		t.Fatal("a descriptions file that does not exist was reported as imported")
	}
}
