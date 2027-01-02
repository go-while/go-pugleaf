package main

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestActiveLiteralDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "news[1]")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "active.other")
	adfOptMergeWrite(t, file, "alt.test 10 1 y\n")
	adfOptMergeWrite(t, file+".new", "alt.second 3 1 y\n")
	got, err := collectActiveFiles(dir, "active.isc")
	if err != nil || !slices.Equal(got, []string{file, file + ".new"}) {
		t.Fatalf("files for literal path %q: %v, %v", dir, got, err)
	}
}

func TestActiveFilterRefresh(t *testing.T) {
	if file := os.Getenv("PUGLEAF_FILTER_INPUT"); file != "" {
		flag.CommandLine = flag.NewFlagSet("merge-active", flag.ExitOnError)
		os.Args = []string{"merge-active", "-filter", file}
		main()
		return
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "active.isc")
	filter := func(input string) string {
		t.Helper()
		adfOptMergeWrite(t, file, input)
		cmd := exec.Command(os.Args[0], "-test.run=^TestActiveFilterRefresh$")
		cmd.Env = append(os.Environ(), "PUGLEAF_FILTER_INPUT="+file)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("filter: %v\n%s", err, out)
		}
		return string(out)
	}
	filter("alt.test 1000 1 y\nbad/group 2 1 n\n")
	for _, suffix := range []string{".filtered", ".filtered.moreThan1000"} {
		if data, err := os.ReadFile(file + suffix); err != nil || len(data) == 0 {
			t.Fatalf("missing first result %s: %v", suffix, err)
		}
	}
	if files, err := collectActiveFiles(dir, "active.isc"); err != nil || len(files) != 0 {
		t.Errorf("merge picked up its filter results: %v, %v", files, err)
	}
	// Promoting the clean file must not cause the next merge to read
	// the rejected groups back into the list.
	if err := os.Rename(file+".new", file); err != nil {
		t.Fatal(err)
	}
	if files, err := collectActiveFiles(dir, "active.isc"); err != nil || len(files) != 0 {
		t.Errorf("merge after promoting the clean file: %v, %v", files, err)
	}
	out := filter("alt.test 0 1 y\n")
	if strings.Contains(out, "NaN") || !strings.Contains(out, "10-99 messages") {
		t.Errorf("incorrect empty-group statistics:\n%s", out)
	}
	for _, suffix := range []string{".filtered", ".filtered.moreThan1000"} {
		if data, err := os.ReadFile(file + suffix); err != nil || len(data) != 0 {
			t.Errorf("stale result %s: %q, %v", suffix, data, err)
		}
	}
}

func TestActiveOverviewReadFailure(t *testing.T) {
	dir := t.TempDir()
	active := filepath.Join(dir, "local.active")
	adfOptMergeWrite(t, active, "alt.test 2 1 y\n")
	if err := processOverviewFiles(active, active); err == nil {
		t.Error("accepted a regular file as the overview directory")
	}
	adfOptMergeWrite(t, overviewFilePath(dir, "alt.test"), "header\n"+strings.Repeat("x", 1024*1024+1))
	if err := processOverviewFiles(active, dir); err == nil {
		t.Error("overview read failed but the report claimed completion")
	}
}
