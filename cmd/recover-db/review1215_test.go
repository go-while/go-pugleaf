package main

import (
	"os"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// issues.md #3: the consistency scan opens only existing group files. An unused group stays
// fileless, a missing file for a group with recorded articles is an error, and an existing
// file with a stale zero last_article is still scanned.
func TestConsistencyScanMissingGroupFiles(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	cmGroups(t, db, map[string]bool{"unused.group": true, "lost.group": true, "stale.group": true})
	cmInsert(t, db, "stale.group", 1, "<s1@rs>", "", "s1")
	if _, err := db.GetMainDB().Exec(`UPDATE newsgroups SET last_article = 5 WHERE name = 'lost.group'`); err != nil {
		t.Fatalf("set last_article: %v", err)
	}

	for _, name := range []string{"unused.group", "lost.group"} {
		report, err := db.CheckDatabaseConsistency(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := os.Stat(database.GroupDBFile(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s: the scan created its database file (%v)", name, err)
		}
		if wantErr := name == "lost.group"; (len(report.Errors) > 0) != wantErr || report.HasInconsistencies != wantErr {
			t.Fatalf("%s: errors %v, inconsistent %v, want errors %v", name, report.Errors, report.HasInconsistencies, wantErr)
		}
	}
	report, err := db.CheckDatabaseConsistency("stale.group")
	if err != nil || report.ArticleCount != 1 {
		t.Fatalf("stale.group: article count %d (%v), want 1", report.ArticleCount, err)
	}
}
