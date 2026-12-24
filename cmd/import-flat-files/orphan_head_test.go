package main

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// TestOrphanHeadsCountedWhenBodyDirMissing (issues.md #30): two head files whose
// whole body directory is missing count as two skips in a dry run.
func TestOrphanHeadsCountedWhenBodyDirMissing(t *testing.T) {
	adfOptImportReset(t)
	*dryRun = true
	src := t.TempDir()
	headRoot, bodyRoot := filepath.Join(src, "head"), filepath.Join(src, "body")
	headDir := filepath.Join(headRoot, "0", "0", "1")
	if err := os.MkdirAll(headDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"abc0123456789abcdef0123456789abcdef", "def0123456789abcdef0123456789abcdef"} {
		if err := os.WriteFile(filepath.Join(headDir, name+".head"), []byte("Subject: x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	adfOptImportRun(t, headRoot, bodyRoot)

	if s, p, e := atomic.LoadInt64(&totalSkipped), atomic.LoadInt64(&totalProcessed), atomic.LoadInt64(&totalErrors); s != 2 || p != 0 || e != 0 {
		t.Fatalf("skipped/processed/errors = %d/%d/%d, want 2/0/0", s, p, e)
	}
}
