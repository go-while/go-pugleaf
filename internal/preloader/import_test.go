package preloader

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

func TestImportDescriptionFailures(t *testing.T) {
	db := rr4OpenDB(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "descriptions")
	if err := os.WriteFile(path, []byte("import.test\tnew text\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A missing group is skipped when creation is disabled.
	if err := LoadNewsgroupsFromDescriptions(ctx, db, path, false); err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := database.RetryableExec(db.GetMainDB(), query); err != nil {
			t.Fatal(err)
		}
	}
	wantFailure := func(reason string) {
		t.Helper()
		err := LoadNewsgroupsFromDescriptions(ctx, db, path, true)
		if err == nil || !strings.Contains(err.Error(), "import.test") || !strings.Contains(err.Error(), reason) {
			t.Errorf("expected %q for import.test, got %v", reason, err)
		}
	}
	exec(`CREATE TRIGGER fail_create BEFORE INSERT ON newsgroups BEGIN SELECT RAISE(ABORT, 'create failed'); END`)
	wantFailure("create failed")
	exec(`DROP TRIGGER fail_create`)
	exec(`INSERT INTO newsgroups(name, last_article, message_count) VALUES ('import.test', 0, 0)`)
	exec(`CREATE TRIGGER fail_update BEFORE UPDATE ON newsgroups BEGIN SELECT RAISE(ABORT, 'update failed'); END`)
	wantFailure("update failed")

	if err := db.GetMainDB().Close(); err != nil {
		t.Fatal(err)
	}
	if err := LoadNewsgroupsFromDescriptions(ctx, db, path, false); err == nil {
		t.Error("failed lookup silently treated as a missing group")
	}
}
