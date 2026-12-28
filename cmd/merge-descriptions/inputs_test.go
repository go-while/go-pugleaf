package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestISCSnapshots(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "isc[1]")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"newsgroups.isc.latest":         "a.one\tlatest\n",
		"newsgroups.isc.1760305680":     "a.one\told\na.two\tfresh\n",
		"newsgroups.isc.1752544113":     "a.two\tstale\na.three\tJuly\n",
		"newsgroups.isc.year.2023":      "a.three\tolder\na.four\tarchive\n",
		"newsgroups.isc.year.2026":      "a.four\tnewest year\n",
		"newsgroups.isc.1760305680.tmp": "ignored.group\tpartial\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := mergeDescriptionFiles(dir)
	want := map[string]string{"a.one": "latest", "a.two": "fresh", "a.three": "July", "a.four": "newest year"}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("descriptions %v, %v, want %v", got, err, want)
	}
}

func TestISCFailedInput(t *testing.T) {
	for _, name := range []string{"newsgroups.isc.latest", "newsgroups.isc.year.2025", "newsgroups.isc.1760305680"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			older := filepath.Join(dir, "newsgroups.isc.year.2020")
			if err := os.WriteFile(older, []byte("a.old\tfirst\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := mergeDescriptionFiles(dir); err != nil || got["a.old"] != "first" {
				t.Fatalf("year file alone: %v, %v", got, err)
			}
			partial := "a.new\tnew\n" + strings.Repeat("x", 70*1024)
			if err := os.WriteFile(filepath.Join(dir, name), []byte(partial), 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := mergeDescriptionFiles(dir); err == nil || got != nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("expected failure naming %s, got %v, %v", name, got, err)
			}
		})
	}
}

func TestISCEmptyDownload(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "newsgroups.isc.latest"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := mergeDescriptionFiles(dir); err == nil {
		t.Fatal("empty download would overwrite the last description list")
	}
}
