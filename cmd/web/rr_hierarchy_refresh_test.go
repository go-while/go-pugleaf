package main

import (
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// TestRRHierarchyRefresh: a group that another process wrote into the main database is missing
// in this process's hierarchy cache until refreshHierarchies, the 10-minute job, ran.
func TestRRHierarchyRefresh(t *testing.T) {
	adfOptWebSkipDB(t)
	db := adfWebCmdDB
	db.HierarchyCache = database.NewHierarchyCache() // the shared test database runs without caches
	const top = "rrhier"
	t.Cleanup(func() {
		db.HierarchyCache = nil
		_, _ = database.RetryableExec(db.GetMainDB(), "DELETE FROM newsgroups WHERE name = ?", top+".one")
		_, _ = database.RetryableExec(db.GetMainDB(), "DELETE FROM hierarchies WHERE name = ?", top)
	})
	refreshHierarchies(db)

	for _, q := range []string{
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (? || '.one', '', 5, 5, 1, 'rrhier')",
		"INSERT INTO hierarchies(name, description, group_count) VALUES (?, '', 1)",
	} {
		if _, err := database.RetryableExec(db.GetMainDB(), q, top); err != nil {
			t.Fatal(err)
		}
	}
	for _, refreshed := range []bool{false, true} {
		if refreshed {
			refreshHierarchies(db)
		}
		list, _, err := db.GetHierarchiesPaginated(1, 10000, "name")
		if err != nil {
			t.Fatal(err)
		}
		listed := false
		for _, h := range list {
			listed = listed || h.Name == top
		}
		groups, _, err := db.GetDirectGroupsAtLevel(top, "name", 1, 10)
		if err != nil {
			t.Fatal(err)
		}
		if listed != refreshed || (len(groups) == 1) != refreshed {
			t.Errorf("refreshed %v: hierarchy listed %v with %d groups in the tree", refreshed, listed, len(groups))
		}
	}
}
