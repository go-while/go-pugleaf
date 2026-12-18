package main

import (
	"os"
	"path/filepath"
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

// issues.md #7: spam and user_spam_flags rows are keyed by article number, so a group with
// such rows gets no renumbered copy; without them the copy is written.
func TestReorderRefusesFlaggedGroup(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	ids := cmGroups(t, db, map[string]bool{"re.group": true})
	cmInsert(t, db, "re.group", 1, "<r1@rs>", "", "r1")
	cmInsert(t, db, "re.group", 2, "<r2@rs>", "", "r2")
	gdb, err := db.GetGroupDB("re.group")
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	if _, err := gdb.DB.Exec(`UPDATE articles SET bytes = 2, lines = 1`); err != nil { // the reorder scans them as int
		t.Fatalf("set bytes: %v", err)
	}
	if err := db.ForceCloseGroupDB(gdb); err != nil {
		t.Fatalf("ForceCloseGroupDB: %v", err)
	}
	if _, err := db.GetMainDB().Exec(`INSERT INTO spam (newsgroup_id, article_num) VALUES (?, 1)`, ids["re.group"]); err != nil {
		t.Fatalf("insert spam: %v", err)
	}
	if n, err := reorderSingleNewsgroup(db, "re.group", false); err == nil {
		t.Fatalf("reordered %d articles of a group with a spam row", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "db.new")); !os.IsNotExist(err) {
		t.Fatalf("a refused reorder wrote db.new (%v)", err)
	}
	if _, err := db.GetMainDB().Exec(`DELETE FROM spam`); err != nil {
		t.Fatalf("delete spam: %v", err)
	}
	if n, err := reorderSingleNewsgroup(db, "re.group", false); err != nil || n != 2 {
		t.Fatalf("reorder without flags: %d articles, %v", n, err)
	}
}

// issues.md #8: a pending history trim of a variant refuses the merge before any change; once
// the trim is done the merge runs.
func TestCaseMergeRefusesPendingHistoryTrims(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	ids := cmGroups(t, db, map[string]bool{"net.trim": true, "NET.trim": true})
	cmInsert(t, db, "net.trim", 1, "<t1@rs>", "", "t1")
	cmInsert(t, db, "NET.trim", 1, "<t2@rs>", "", "t2")
	gdb, err := db.GetGroupDB("NET.trim")
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	if _, err := gdb.DB.Exec(`CREATE TABLE expire_history_pending (group_id INTEGER NOT NULL, article_num INTEGER NOT NULL,
		message_id TEXT NOT NULL, trim_at INTEGER NOT NULL, PRIMARY KEY (message_id, group_id));
		INSERT INTO expire_history_pending VALUES (?, 7, '<gone@rs>', 1)`, ids["NET.trim"]); err != nil {
		t.Fatalf("pending trim: %v", err)
	}
	if err := db.ForceCloseGroupDB(gdb); err != nil {
		t.Fatalf("ForceCloseGroupDB: %v", err)
	}
	if code := runCaseMergeMode(db, dir, "$all", true, false); code != 1 {
		t.Fatalf("merge with a pending trim: exit code %d, want 1", code)
	}
	if nums, _ := cmArticles(t, db, "net.trim"); len(nums) != 1 {
		t.Fatalf("refused merge changed net.trim: %v", nums)
	}
	if _, err := db.MainDBGetNewsgroup("NET.trim"); err != nil {
		t.Fatalf("refused merge removed NET.trim: %v", err)
	}
	if gdb, err = db.GetGroupDB("NET.trim"); err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	if _, err := gdb.DB.Exec(`DELETE FROM expire_history_pending`); err != nil {
		t.Fatalf("clear pending: %v", err)
	}
	if err := db.ForceCloseGroupDB(gdb); err != nil {
		t.Fatalf("ForceCloseGroupDB: %v", err)
	}
	if code := runCaseMergeMode(db, dir, "$all", true, false); code != 0 {
		t.Fatalf("merge without pending trims: exit code %d", code)
	}
}
