package main

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

// TestTrimSkipsGroupWithoutDBFile: a group in the main DB whose group DB file is missing is
// skipped and its history refs are kept; a group ID not in the main DB is still removed.
func TestTrimSkipsGroupWithoutDBFile(t *testing.T) {
	db := xrefTestDB(t)
	idA := xrefTestGroup(t, db, "trim.skip.a", map[int64]string{1: "<kept@test>"})
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: "trim.skip.nofile", Active: true}); err != nil {
		t.Fatal(err)
	}
	ng, err := db.MainDBGetNewsgroup("trim.skip.nofile")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(groupDBFilePath(db.GetDataDir(), ng.Name)); !os.IsNotExist(err) {
		t.Fatalf("fixture: group DB file of %s exists (err %v)", ng.Name, err)
	}
	gone := idA + 100 // not in the main DB
	historyDir := filepath.Join(db.GetDataDir(), "history")
	xrefTestHistory(t, historyDir)
	writeHistoryRow(t, historyDir, "<kept@test>", strconv.FormatInt(idA, 10)+":1,"+
		strconv.FormatInt(ng.ID, 10)+":4,"+strconv.FormatInt(gone, 10)+":7")

	rec := &recordingHistory{}
	ts := runTrim(context.Background(), db, rec, db.GetDataDir(), historyDir, false)
	if ts.Errors != 0 || ts.GroupsSkipped != 1 || ts.GroupsMissing != 1 || ts.Removed != 1 {
		t.Fatalf("trim stats = %+v, want 1 skipped group, 1 missing group, 1 removed ref", *ts)
	}
	want := []histCall{{"<kept@test>", gone, 7}}
	if !reflect.DeepEqual(rec.removes, want) {
		t.Fatalf("removes = %v, want %v", rec.removes, want)
	}
}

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

// TestTrimGroupDBFileUnreadable: a group DB file that passes Stat but cannot be opened is not
// usable, so -trim skips its group (refs kept, counted in GroupsSkipped) instead of an error.
func TestTrimGroupDBFileUnreadable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "group.db")
	if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkGroupDBFile(path); err != nil {
		t.Fatalf("readable file: %v", err)
	}
	if err := checkGroupDBFile(dir); err == nil {
		t.Fatal("accepted a directory")
	}
	if err := checkGroupDBFile(filepath.Join(dir, "missing.db")); err == nil {
		t.Fatal("accepted a missing file")
	}
	if os.Geteuid() == 0 {
		t.Skip("root opens a mode 000 file")
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if err := checkGroupDBFile(path); err == nil {
		t.Fatal("accepted a file that cannot be opened")
	}
}

// TestValidatePathsRequireCatalogAndHistory: -validate-only refuses a data directory
// without the group catalog or with a history file missing, instead of creating them.
func TestValidatePathsRequireCatalogAndHistory(t *testing.T) {
	root := t.TempDir()
	historyDir := filepath.Join(root, "history")
	if err := os.Mkdir(historyDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkValidatePaths(root, historyDir); err == nil {
		t.Fatal("accepted a missing catalog")
	}
	if err := os.Mkdir(filepath.Join(root, "cfg"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cfg", "pugleaf.sq3"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkValidatePaths(root, historyDir); err == nil {
		t.Fatal("accepted an empty history directory")
	}
	h := xrefTestHistory(t, historyDir) // creates the 16 history files
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkValidatePaths(root, historyDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(historyFilePath(historyDir, 3)); err != nil {
		t.Fatal(err)
	}
	if err := checkValidatePaths(root, historyDir); err == nil {
		t.Fatal("accepted a missing history file")
	}
	if _, err := os.Stat(historyFilePath(historyDir, 3)); !os.IsNotExist(err) {
		t.Fatalf("the check created the missing history file (%v)", err)
	}
}
