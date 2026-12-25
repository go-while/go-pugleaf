package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// TestRRDropKeepsPendingTrims: -drop-empty-groups skips a group whose expired articles still
// wait for their history trim, and deletes it once they are gone.
func TestRRDropKeepsPendingTrims(t *testing.T) {
	miNeedDB(t)
	miSetup(t)
	mtQuiet(t)
	const group = "t.rr.trims"
	data := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	groupExec := func(query string) {
		t.Helper()
		miWithDB(t, data, func(db *database.Database) {
			g, err := db.GetGroupDB(group)
			if err != nil {
				t.Fatalf("GetGroupDB: %v", err)
			}
			defer g.Return()
			if _, err := database.RetryableExec(g.DB, query); err != nil {
				t.Fatalf("%s: %v", query, err)
			}
		})
	}
	miWithDB(t, data, func(db *database.Database) { deMakeGroup(t, db, group, true) })
	// the table as expire-news makes it
	groupExec(`CREATE TABLE expire_history_pending (group_id INTEGER NOT NULL, article_num INTEGER NOT NULL,
		message_id TEXT NOT NULL, trim_at INTEGER NOT NULL, PRIMARY KEY (message_id, group_id))`)
	groupExec(`INSERT INTO expire_history_pending VALUES (1, 1, '<x@rr.test.invalid>', 1)`)
	list := miWrite(t, t.TempDir(), "drop.txt", group+"\n")

	code, _ := miRun(t, "-data", data, "-drop-empty-groups", list)
	if code != 0 || lastDrop == nil || len(lastDrop.deleted) != 0 || len(lastDrop.skipped) != 1 ||
		!strings.HasPrefix(lastDrop.skipped[0].reason, "1 pending history trims") {
		t.Fatalf("with a pending trim: exit %d, result %+v, want the group skipped", code, lastDrop)
	}
	groupExec(`DELETE FROM expire_history_pending`)
	code, _ = miRun(t, "-data", data, "-drop-empty-groups", list)
	if code != 0 || lastDrop == nil || !slices.Equal(lastDrop.deleted, []string{group}) {
		t.Errorf("after the trim ran: exit %d, result %+v, want the group deleted", code, lastDrop)
	}
}
