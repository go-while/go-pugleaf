package main

// Tests of the fixes for the Astra r1 review of history-v3-land (2026-12-24): a -tmp that
// overlaps the data is refused, a work directory without an owner file is never removed, and
// -v3-rebuild -new-salt refuses when group DBs of groups with articles are missing.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history"
)

// v3R1Keep creates <tmp>/<name>/keep.txt (a directory this tool did not make) and returns a check
// that it is still there
func v3R1Keep(t *testing.T, tmp, name string) func() {
	t.Helper()
	dir := filepath.Join(tmp, name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keep, []byte("not the tool's"), 0600); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s was removed: %v", keep, err)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func v3R1WantRefusal(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s: err %v, want a refusal containing %q", what, err, want)
	}
}

// TestV3TrimTmpOverlapAndForeignWorkDir: -validate-only and -trim refuse a -tmp that contains
// or lies inside the data root, and an existing work directory without an owner file; an empty
// one is taken
func TestV3TrimTmpOverlapAndForeignWorkDir(t *testing.T) {
	fx := newV3TrimFixture(t)
	mainDB := filepath.Join(fx.dataDir, "cfg", "pugleaf.sq3")
	h := v3mHistory(t, fx.hd) // the remover of -trim
	for _, validate := range []bool{true, false} {
		var rm v3KeyRemover
		if !validate {
			rm = h
		}
		for name, tmp := range map[string]string{
			"contains the data root": filepath.Dir(fx.dataDir),
			"inside the data root":   filepath.Join(fx.dataDir, "scratch"),
			"is the db directory":    filepath.Join(fx.dataDir, "db"),
		} {
			o := fx.opts(validate)
			o.TmpDir = tmp
			_, err := runV3Trim(context.Background(), o, fx.db, rm)
			v3R1WantRefusal(t, name, err, "overlaps")
		}
		if _, err := os.Stat(mainDB); err != nil {
			t.Fatalf("main DB gone: %v", err)
		}
		check := v3R1Keep(t, fx.tmp, v3TrimWorkDir)
		_, err := runV3Trim(context.Background(), fx.opts(validate), fx.db, rm)
		v3R1WantRefusal(t, "work directory without owner file", err, "owner file")
		check()
	}
	// an empty work directory (a run stopped between mkdir and the owner file) is taken
	if err := os.MkdirAll(filepath.Join(fx.tmp, v3TrimWorkDir), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := runV3Trim(context.Background(), fx.opts(true), fx.db, nil); err != nil {
		t.Fatalf("validate with an empty work directory: %v", err)
	}
}

// TestV3MigrateTmpOverlapAndForeignWorkDir: -v3-migrate refuses a -tmp that overlaps the data and
// a work directory without an owner file, before MANIFEST
func TestV3MigrateTmpOverlapAndForeignWorkDir(t *testing.T) {
	fx := newV3Fixture(t, false)
	for name, tmp := range map[string]string{
		"contains the data root": filepath.Dir(fx.dataDir),
		"is the data root":       fx.dataDir,
		"inside cfg":             filepath.Join(fx.dataDir, "cfg", "scratch"),
	} {
		o := fx.opts()
		o.TmpDir = tmp
		_, err := runV3Migrate(context.Background(), o)
		v3R1WantRefusal(t, name, err, "overlaps")
	}
	check := v3R1Keep(t, fx.tmp, v3WorkDirName)
	_, err := runV3Migrate(context.Background(), fx.opts())
	v3R1WantRefusal(t, "work directory without owner file", err, "owner file")
	check()
	for _, p := range []string{history.V3ManifestFile, history.V3VersionFile} {
		if _, err := os.Lstat(filepath.Join(fx.hd, p)); err == nil {
			t.Fatalf("%s written by a refused migration", p)
		}
	}
}

// TestV3RebuildTmpWorkDirAndMissingGroupDBs: -v3-rebuild refuses a -tmp that overlaps the data and
// a work directory without an owner file; -new-salt refuses when a group with articles in the
// main DB has no group DB file (the salt stays), and builds with -force
func TestV3RebuildTmpWorkDirAndMissingGroupDBs(t *testing.T) {
	fx := newV3RebuildFixture(t)
	o := fx.rebuildOpts(false)
	o.TmpDir = filepath.Dir(fx.dataDir)
	_, err := runV3Rebuild(context.Background(), o)
	v3R1WantRefusal(t, "-tmp contains the data root", err, "overlaps")
	check := v3R1Keep(t, fx.tmp, v3RebuildWorkDir)
	_, err = runV3Rebuild(context.Background(), fx.rebuildOpts(false))
	v3R1WantRefusal(t, "work directory without owner file", err, "owner file")
	check()

	// group g05 has articles in the main DB, but its group DB file is gone (unmounted dataset)
	cat, err := sql.Open("sqlite3", filepath.Join(fx.dataDir, "cfg", "pugleaf.sq3"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.Exec("UPDATE newsgroups SET message_count = 3 WHERE name = 'v3mig.g05'"); err != nil {
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	gdb := groupDBFilePath(fx.dataDir, "v3mig.g05")
	away := t.TempDir()
	for _, suf := range []string{"", "-wal", "-shm"} {
		if err := os.Rename(gdb+suf, filepath.Join(away, "g05"+suf)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	verBefore, err := os.ReadFile(filepath.Join(fx.hd, history.V3VersionFile))
	if err != nil {
		t.Fatal(err)
	}
	_, err = runV3Rebuild(context.Background(), fx.rebuildOpts(true))
	v3R1WantRefusal(t, "-new-salt with a missing group DB", err, "v3mig.g05")
	verAfter, err := os.ReadFile(filepath.Join(fx.hd, history.V3VersionFile))
	if err != nil || string(verAfter) != string(verBefore) {
		t.Fatalf("VERSION changed by a refused -new-salt rebuild (%v)", err)
	}
	if _, err := os.Lstat(filepath.Join(fx.hd, history.V3ManifestFile)); err == nil {
		t.Fatal("MANIFEST written by a refused -new-salt rebuild")
	}
	// r2: an existing group DB without an articles table, or with an empty one (made by a service
	// while the dataset was unmounted), is refused the same way
	for name, schema := range map[string]string{
		"no articles table":    "CREATE TABLE other (x INTEGER)",
		"empty articles table": "CREATE TABLE articles (article_num INTEGER PRIMARY KEY, message_id TEXT)",
	} {
		_ = os.Remove(gdb)
		empty, err := sql.Open("sqlite3", gdb)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := empty.Exec(schema); err != nil {
			t.Fatal(err)
		}
		if err := empty.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = runV3Rebuild(context.Background(), fx.rebuildOpts(true))
		v3R1WantRefusal(t, "-new-salt with a group DB with "+name, err, "v3mig.g05")
	}
	o = fx.rebuildOpts(true)
	o.Force = true
	st, err := runV3Rebuild(context.Background(), o)
	if err != nil || !st.Done {
		t.Fatalf("-new-salt -force: %v %+v", err, st)
	}
}

// TestV3CheckTmpDirRootAndSymlink (r2 notes): "/" contains everything and is refused; a missing
// -tmp below a symbolic link to the db directory is refused before anything is created
func TestV3CheckTmpDirRootAndSymlink(t *testing.T) {
	data := t.TempDir()
	hd := filepath.Join(data, "history")
	for _, d := range []string{hd, filepath.Join(data, "db"), filepath.Join(data, "cfg")} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	v3R1WantRefusal(t, "-tmp /", v3CheckTmpDir("/", data, hd), "overlaps")
	link := filepath.Join(t.TempDir(), "dblink")
	if err := os.Symlink(filepath.Join(data, "db"), link); err != nil {
		t.Fatal(err)
	}
	v3R1WantRefusal(t, "-tmp below a link to db", v3CheckTmpDir(filepath.Join(link, "new", "scratch"), data, hd), "overlaps")
	if _, err := os.Lstat(filepath.Join(data, "db", "new")); !os.IsNotExist(err) {
		t.Fatalf("a refused -tmp was created below the db directory (%v)", err)
	}
}
