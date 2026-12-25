package main

import (
	"fmt"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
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

// gapTailGroup creates tail.group with articles 1-3 and last_article 5: expiry deleted the
// newest articles 4 and 5 and kept the high mark.
func gapTailGroup(t *testing.T, db *database.Database) {
	t.Helper()
	cmGroups(t, db, map[string]bool{"tail.group": true})
	for num := int64(1); num <= 3; num++ {
		cmInsert(t, db, "tail.group", num, fmt.Sprintf("<t%d@rs>", num), "", "t")
	}
	if _, err := db.GetMainDB().Exec(`UPDATE newsgroups SET last_article = 5 WHERE name = 'tail.group'`); err != nil {
		t.Fatalf("set last_article: %v", err)
	}
}

// TestConsistencyTrailingGapIsNotInconsistent: a high mark above the highest surviving
// article (an expired tail) is normal; one below it is still reported.
func TestConsistencyTrailingGapIsNotInconsistent(t *testing.T) {
	db := adfOptOpenDB(t)
	gapTailGroup(t, db)
	report, err := db.CheckDatabaseConsistency("tail.group")
	if err != nil {
		t.Fatalf("CheckDatabaseConsistency: %v", err)
	}
	if report.HasInconsistencies || len(report.Errors) > 0 {
		t.Fatalf("expired tail 4-5 (last_article 5, highest article 3) reported as inconsistent (errors %v)", report.Errors)
	}

	if _, err := db.GetMainDB().Exec(`UPDATE newsgroups SET last_article = 2 WHERE name = 'tail.group'`); err != nil {
		t.Fatalf("set last_article: %v", err)
	}
	report, err = db.CheckDatabaseConsistency("tail.group")
	if err != nil {
		t.Fatalf("CheckDatabaseConsistency: %v", err)
	}
	if !report.HasInconsistencies {
		t.Fatal("last_article 2 below the highest article 3 not reported")
	}
}

// TestRepairNeverLowersHighMark: -repair (here for an orphaned thread root) keeps a
// last_article above the highest surviving article.
func TestRepairNeverLowersHighMark(t *testing.T) {
	db := adfOptOpenDB(t)
	gapTailGroup(t, db)
	gdb, err := db.GetGroupDB("tail.group")
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	if _, err := gdb.DB.Exec(`INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (9, NULL, 9, 0, 0)`); err != nil {
		gdb.Return()
		t.Fatalf("insert orphaned thread: %v", err)
	}
	gdb.Return()
	report, err := db.CheckDatabaseConsistency("tail.group")
	if err != nil {
		t.Fatalf("CheckDatabaseConsistency: %v", err)
	}
	if err := repairDatabase(db, "tail.group", report); err != nil {
		t.Fatalf("repairDatabase: %v", err)
	}
	var last int64
	if err := db.GetMainDB().QueryRow(`SELECT last_article FROM newsgroups WHERE name = 'tail.group'`).Scan(&last); err != nil {
		t.Fatalf("read last_article: %v", err)
	}
	if last != 5 {
		t.Fatalf("last_article = %d after repair, want 5 (never lowered to the highest article 3)", last)
	}
}
