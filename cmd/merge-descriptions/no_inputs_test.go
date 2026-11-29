package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMergeRequiresReadableSource(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "newsgroups.descriptions")
	old := "test.group\tDescription\n"
	if err := os.WriteFile(output, []byte(old), 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := mergeDescriptionFiles(dir); err == nil {
		t.Fatal("merge succeeded with no source files")
	}
	if data, err := os.ReadFile(output); err != nil || string(data) != old {
		t.Fatalf("prior output = %q, err %v", data, err)
	}
}
