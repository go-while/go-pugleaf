package main

// Tests of the review-1215-fixes slice activefile (issues.md #15, #16). They use the
// shared scratch database adfWebCmdDB of adf_web_test.go with their own rv1215.* groups.

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/preloader"
)

// TestRv1215ActiveAliasRoundTrip (#15): an alias status "=group" survives the import
// into the newsgroups table and -write-active-file; the exported line is the line imported.
func TestRv1215ActiveAliasRoundTrip(t *testing.T) {
	adfOptWebSkipDB(t)
	const line = "rv1215.alias.old 0 1 =rv1215.alias.new"
	in := adfWebCmdWriteFile(t, line+"\nrv1215.alias.new 0 1 y\n")
	if err := preloader.LoadNewsgroupsFromActive(context.Background(), adfWebCmdDB, in); err != nil {
		t.Fatalf("LoadNewsgroupsFromActive: %v", err)
	}
	ng, err := adfWebCmdDB.MainDBGetNewsgroup("rv1215.alias.old")
	if err != nil {
		t.Fatalf("MainDBGetNewsgroup: %v", err)
	}
	if ng.Status != "=rv1215.alias.new" {
		t.Fatalf("imported status = %q, want =rv1215.alias.new", ng.Status)
	}
	out := filepath.Join(t.TempDir(), "active.out")
	if err := writeActiveFileFromDB(adfWebCmdDB, out, true); err != nil {
		t.Fatalf("writeActiveFileFromDB: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), line+"\n") {
		t.Fatalf("exported active file lacks %q:\n%s", line, data)
	}
}

// TestRv1215ImportActiveUnreadable (#16): an -import-active file that cannot be read fails
// the run before the descriptions file creates any group.
func TestRv1215ImportActiveUnreadable(t *testing.T) {
	adfOptWebSkipDB(t)
	adfOptWebResetFlags(t)
	const group = "rv1215.desc.only"
	importActiveFile = filepath.Join(t.TempDir(), "missing-active")
	importDescFile = filepath.Join(t.TempDir(), "newsgroups")
	if err := os.WriteFile(importDescFile, []byte(group+"\tcreated from descriptions\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	importCreateMissing = true
	if code := runMaintenance(adfWebCmdDB); code == 0 {
		t.Fatalf("runMaintenance(-import-active <missing>) = 0, want nonzero")
	}
	if _, err := adfWebCmdDB.MainDBGetNewsgroup(group); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("group %s after a failed import: err=%v, want no such group", group, err)
	}
}
