package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTrimPathsRequireCatalogAndGroupData(t *testing.T) {
	root := t.TempDir()
	if err := checkTrimPaths(root); err == nil {
		t.Fatal("accepted missing catalog")
	}
	if err := os.Mkdir(filepath.Join(root, "cfg"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cfg", "pugleaf.sq3"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkTrimPaths(root); err == nil {
		t.Fatal("accepted missing group data directory")
	}
	dbDir := filepath.Join(root, "db")
	if err := os.Mkdir(dbDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkTrimPaths(root); err == nil {
		t.Fatal("accepted empty group data directory")
	}
	if err := os.Mkdir(filepath.Join(dbDir, "group-fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkTrimPaths(root); err != nil {
		t.Fatal(err)
	}
}
