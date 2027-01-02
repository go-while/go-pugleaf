package main

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
)

// rr10Article stores one article in group, dated ahead from now (UTC text, as db_batch.go).
func rr10Article(t *testing.T, group string, num, hide int, ahead time.Duration) {
	t.Helper()
	g, err := adfWebCmdDB.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = adfWebCmdDB.ForceCloseGroupDB(g) }()
	if _, err := database.RetryableExec(g.DB, "INSERT INTO articles (article_num, message_id, date_sent, hide) VALUES (?, '<rr10-' || ? || '@test>', ?, ?)",
		num, num, time.Now().UTC().Add(ahead).Format("2006-01-02 15:04:05"), hide); err != nil {
		t.Fatal(err)
	}
}

// TestRRMaintenanceExitCode: -update-newsgroups-hide-futureposts and -update-newsgroups-activity
// exit 0 with a group whose articles are all hidden, and 1 with a group whose database is broken;
// the groups after the broken one are still done, by both modes.
func TestRRMaintenanceExitCode(t *testing.T) {
	adfOptWebSkipDB(t)
	mainDB := adfWebCmdDB.GetMainDB()
	const first, second = "rr.maint.first", "rr.maint.second"
	for _, group := range []string{first, second} {
		adfOptWebGroup(t, group, true)
		if _, err := database.RetryableExec(mainDB, "UPDATE newsgroups SET message_count = 1, updated_at = '2000-01-01 00:00:00' WHERE name = ?", group); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = database.RetryableExec(mainDB, "DELETE FROM newsgroups WHERE name IN (?, ?)", first, second)
	})
	rr10Article(t, first, 1, 1, -time.Hour) // hidden
	run := func(hide bool, activity, want int) {
		t.Helper()
		adfOptWebResetFlags(t)
		updateNewsgroupsHideFuture, updateNGAConcurrent = hide, activity
		if code := runMaintenance(adfWebCmdDB); code != want {
			t.Errorf("hide future posts %v, activity %d: exit code %d, want %d", hide, activity, code, want)
		}
	}
	run(true, 1, 0)

	file := adfOptWebGroupFile(t, first)
	_ = os.Remove(file + "-wal")
	_ = os.Remove(file + "-shm")
	if err := os.WriteFile(file, bytes.Repeat([]byte("not a database\n"), 400), 0o600); err != nil {
		t.Fatal(err)
	}
	rr10Article(t, second, 1, 0, 52*time.Hour)
	rr10Article(t, second, 2, 0, -time.Hour)
	run(true, 1, 1)

	var updated, hidden int
	if err := database.RetryableQueryRowScan(mainDB, "SELECT updated_at > '2001' FROM newsgroups WHERE name = ?", []interface{}{second}, &updated); err != nil {
		t.Fatal(err)
	}
	g, err := adfWebCmdDB.GetGroupDB(second)
	if err != nil {
		t.Fatal(err)
	}
	err = database.RetryableQueryRowScan(g.DB, "SELECT COUNT(*) FROM articles WHERE hide = 1", nil, &hidden)
	g.Return()
	if err != nil {
		t.Fatal(err)
	}
	if updated != 1 || hidden != 1 {
		t.Errorf("%s: activity date set %d, hidden articles %d, want 1 and 1", second, updated, hidden)
	}
	run(true, 0, 1)
	run(false, 1, 1)
}
