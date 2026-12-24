package database

import (
	"io/fs"
	"strings"
	"testing"
)

// TestEmbeddedMigrationPathsUseSlashes (issues.md #20): the path of every embedded
// migration is an embed.FS name ("migrations/<file>", always '/'), so the file is
// found on Windows too, and every embedded file reads through that path.
func TestEmbeddedMigrationPathsUseSlashes(t *testing.T) {
	files, err := fs.ReadDir(EmbeddedMigrationsFS, "migrations")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	n := 0
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".sql") {
			continue
		}
		m, err := parseEmbeddedMigrationFileName(f.Name())
		if err != nil {
			t.Fatalf("parse %s: %v", f.Name(), err)
		}
		if want := "migrations/" + f.Name(); m.FilePath != want || !fs.ValidPath(m.FilePath) {
			t.Fatalf("FilePath = %q, want %q (a valid embed.FS name)", m.FilePath, want)
		}
		if _, err := readEmbeddedMigrationContent(m); err != nil {
			t.Fatalf("read %s: %v", m.FilePath, err)
		}
		n++
	}
	if n == 0 {
		t.Fatal("no embedded migrations found")
	}
}
