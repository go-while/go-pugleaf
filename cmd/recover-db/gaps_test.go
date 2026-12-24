package main

import (
	"testing"
)

// TestConsistencyNumberGapsAreNotInconsistent: an expired group keeps its numbers, so the
// numbers below its first article are gaps, not damage; a thread root without its article
// still is an inconsistency.
func TestConsistencyNumberGapsAreNotInconsistent(t *testing.T) {
	db := adfOptOpenDB(t)
	cmGroups(t, db, map[string]bool{"gap.group": true})
	cmInsert(t, db, "gap.group", 1001, "<g1@rs>", "", "g1")
	cmInsert(t, db, "gap.group", 1002, "<g2@rs>", "", "g2")
	if _, err := db.GetMainDB().Exec(`UPDATE newsgroups SET last_article = 1002 WHERE name = 'gap.group'`); err != nil {
		t.Fatalf("set last_article: %v", err)
	}
	report, err := db.CheckDatabaseConsistency("gap.group")
	if err != nil {
		t.Fatalf("CheckDatabaseConsistency: %v", err)
	}
	if report.HasInconsistencies || len(report.Errors) > 0 {
		t.Fatalf("expired numbers 1-1000 reported as inconsistent (errors %v)", report.Errors)
	}

	gdb, err := db.GetGroupDB("gap.group")
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	if _, err := gdb.DB.Exec(`INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (5, NULL, 5, 0, 0)`); err != nil {
		gdb.Return()
		t.Fatalf("insert orphaned thread: %v", err)
	}
	gdb.Return()
	report, err = db.CheckDatabaseConsistency("gap.group")
	if err != nil {
		t.Fatalf("CheckDatabaseConsistency: %v", err)
	}
	if !report.HasInconsistencies || len(report.OrphanedThreads) != 1 || report.OrphanedThreads[0] != 5 {
		t.Fatalf("orphaned thread root 5 not reported: inconsistent %v, orphans %v", report.HasInconsistencies, report.OrphanedThreads)
	}
}
