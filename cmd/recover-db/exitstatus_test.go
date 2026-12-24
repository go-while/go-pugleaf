package main

import (
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// exitGroups creates ok.group with one article and bad.group whose articles table cannot be
// read, and returns both.
func exitGroups(t *testing.T, db *database.Database) []*models.Newsgroup {
	t.Helper()
	cmGroups(t, db, map[string]bool{"ok.group": true, "bad.group": true})
	cmInsert(t, db, "ok.group", 1, "<ok1@rs>", "", "ok1")
	cmInsert(t, db, "bad.group", 1, "<bad1@rs>", "", "bad1")
	gdb, err := db.GetGroupDB("bad.group")
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	if _, err := gdb.DB.Exec(`ALTER TABLE articles RENAME TO fixture_articles`); err != nil {
		gdb.Return()
		t.Fatalf("rename articles: %v", err)
	}
	gdb.Return()
	var groups []*models.Newsgroup
	for _, name := range []string{"ok.group", "bad.group"} {
		ng, err := db.MainDBGetNewsgroup(name)
		if err != nil {
			t.Fatalf("MainDBGetNewsgroup %s: %v", name, err)
		}
		groups = append(groups, ng)
	}
	return groups
}

// TestRecoverDateCheckFailsOnGroupError: -parsedates goes on after a group it cannot read
// and then reports the failure (exit 1) instead of success.
func TestRecoverDateCheckFailsOnGroupError(t *testing.T) {
	db := adfOptOpenDB(t)
	groups := exitGroups(t, db)
	if _, err := checkAndFixDates(db, groups, false, false); err == nil {
		t.Fatal("checkAndFixDates returned no error after a group failed")
	}
}

// TestRecoverReorderFailsOnGroupError: a group that cannot be reordered (its .new copy is
// incomplete or missing) fails the run.
func TestRecoverReorderFailsOnGroupError(t *testing.T) {
	db := adfOptOpenDB(t)
	groups := exitGroups(t, db)
	if err := reorderArticlesByDateSent(db, groups[1:], false, 1); err == nil {
		t.Fatal("reorderArticlesByDateSent returned no error after a group failed")
	}
}
