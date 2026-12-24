package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Tests of the group database check of the history index (GroupDBsHaveArticles, plan
// history-v3 section 7).

// hgTestSQL opens path with the plain driver and runs stmts.
func hgTestSQL(t *testing.T, path string, stmts ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("close %s: %v", path, err)
		}
	}()
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %s: %v", path, q, err)
		}
	}
}

// hgTestMain creates a main database with a minimal newsgroups table and returns it open.
func hgTestMain(t *testing.T, rows ...string) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "main.sq3")
	stmts := []string{`CREATE TABLE newsgroups (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, message_count INTEGER, high_water INTEGER DEFAULT 0)`}
	for _, r := range rows {
		stmts = append(stmts, `INSERT INTO newsgroups (name, message_count, high_water) VALUES `+r)
	}
	hgTestSQL(t, path, stmts...)
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close main: %v", err)
		}
	})
	return db
}

const hgArticlesTable = `CREATE TABLE articles (article_num INTEGER PRIMARY KEY, message_id TEXT NOT NULL UNIQUE)`

func TestHistoryGroupDBsCheckMainDB(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "db") // does not exist: no group database
	for _, tc := range []struct {
		name string
		rows []string
		want bool
	}{
		{"no groups", nil, false},
		{"groups without articles", []string{`('a.empty', 0, 0)`, `('b.null', NULL, NULL)`}, false},
		{"message_count", []string{`('a.empty', 0, 0)`, `('c.full', 3, 0)`}, true},
		{"high_water of an expired group", []string{`('d.expired', 0, 17)`}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := groupDBsHaveArticles(hgTestMain(t, tc.rows...), empty)
			if err != nil || got != tc.want {
				t.Fatalf("groupDBsHaveArticles = %v, %v; want %v, nil", got, err, tc.want)
			}
		})
	}
}

func TestHistoryGroupDBsCheckFiles(t *testing.T) {
	mainDB := hgTestMain(t, `('a.empty', 0, 0)`) // the counters say nothing

	t.Run("empty group databases", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "db")
		hgTestSQL(t, GroupDBFile(filepath.Dir(dir), "a.empty"), hgArticlesTable)
		hgTestSQL(t, GroupDBFile(filepath.Dir(dir), "b.empty"), hgArticlesTable)
		// a zero-byte file, a sidecar-like name and a stray file in the top directory are skipped
		zero := GroupDBFile(filepath.Dir(dir), "c.zero")
		if err := os.MkdirAll(filepath.Dir(zero), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{zero, zero + "-wal", filepath.Join(dir, "stray.db")} {
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := groupDBsHaveArticles(mainDB, dir)
		if err != nil || got {
			t.Fatalf("groupDBsHaveArticles = %v, %v; want false, nil", got, err)
		}
	})

	t.Run("a group database with an article", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "db")
		hgTestSQL(t, GroupDBFile(filepath.Dir(dir), "a.empty"), hgArticlesTable)
		hgTestSQL(t, GroupDBFile(filepath.Dir(dir), "e.full"), hgArticlesTable,
			`INSERT INTO articles (article_num, message_id) VALUES (1, '<1@test.invalid>')`)
		got, err := groupDBsHaveArticles(mainDB, dir)
		if err != nil || !got {
			t.Fatalf("groupDBsHaveArticles = %v, %v; want true, nil", got, err)
		}
	})

	t.Run("undecidable", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "db")
		bad := GroupDBFile(filepath.Dir(dir), "f.broken")
		hgTestSQL(t, bad, `CREATE TABLE other (x INTEGER)`) // no articles table
		got, err := groupDBsHaveArticles(mainDB, dir)
		if err == nil || !strings.Contains(err.Error(), bad) {
			t.Fatalf("groupDBsHaveArticles = %v, %v; want an error naming %s", got, err, bad)
		}
	})

	t.Run("main database without newsgroups table", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "nomain.sq3")
		hgTestSQL(t, path, `CREATE TABLE x (y INTEGER)`)
		db, err := sql.Open("sqlite3", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := db.Close(); err != nil {
				t.Errorf("close %s: %v", path, err)
			}
		}()
		if got, err := groupDBsHaveArticles(db, filepath.Join(t.TempDir(), "db")); err == nil {
			t.Fatalf("groupDBsHaveArticles = %v, nil; want an error", got)
		}
	})

	// entries outside the layout and unreadable or dangling entries do not fail the check: an
	// own file system for data/db brings a root-owned lost+found
	t.Run("lost+found, unreadable and dangling entries", func(t *testing.T) {
		data := t.TempDir()
		dir := filepath.Join(data, "db")
		hgTestSQL(t, GroupDBFile(data, "a.empty"), hgArticlesTable)
		// lost+found (not a hash name) and a hash-named directory, both unreadable
		lostFound := filepath.Join(dir, "lost+found")
		closed := filepath.Join(dir, MD5Hash("g.closed"))
		for _, d := range []string{lostFound, closed} {
			if err := os.Mkdir(d, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(d, 0o755) }) // so TempDir can be removed
		}
		// a dangling symlink in the hash-directory level and a dangling group database link
		if err := os.Symlink(filepath.Join(data, "gone"), filepath.Join(dir, MD5Hash("g.dangling"))); err != nil {
			t.Fatal(err)
		}
		inner := GroupDBFile(data, "g.linkfile")
		if err := os.MkdirAll(filepath.Dir(inner), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(data, "gone.db"), inner); err != nil {
			t.Fatal(err)
		}
		got, err := groupDBsHaveArticles(mainDB, dir)
		if err != nil || got {
			t.Fatalf("groupDBsHaveArticles = %v, %v; want false, nil", got, err)
		}
		// a group database with articles is still found next to them
		hgTestSQL(t, GroupDBFile(data, "h.full"), hgArticlesTable,
			`INSERT INTO articles (article_num, message_id) VALUES (1, '<h1@test.invalid>')`)
		if got, err := groupDBsHaveArticles(mainDB, dir); err != nil || !got {
			t.Fatalf("groupDBsHaveArticles with h.full = %v, %v; want true, nil", got, err)
		}
	})
}

func TestHistoryGroupDBsHashDirName(t *testing.T) {
	for name, want := range map[string]bool{
		MD5Hash("comp.lang.go"):             true,
		"0123456789abcdef0123456789abcdef":  true,
		"0123456789ABCDEF0123456789ABCDEF":  false,
		"0123456789abcdef0123456789abcde":   false,
		"0123456789abcdef0123456789abcdef0": false,
		"lost+found":                        false,
		"0123456789abcdeg0123456789abcdef":  false,
	} {
		if got := isGroupDBHashDir(name); got != want {
			t.Errorf("isGroupDBHashDir(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestHistoryGroupDBsCheckMethod: the method checks <DataDir>/db with its main database; a
// Database without a main database errors.
func TestHistoryGroupDBsCheckMethod(t *testing.T) {
	data := t.TempDir()
	db := &Database{mainDB: hgTestMain(t), dbconfig: &DBConfig{DataDir: data}}
	if got, err := db.GroupDBsHaveArticles(); err != nil || got {
		t.Fatalf("GroupDBsHaveArticles without group databases = %v, %v; want false, nil", got, err)
	}
	hgTestSQL(t, GroupDBFile(data, "g.full"), hgArticlesTable,
		`INSERT INTO articles (article_num, message_id) VALUES (7, '<7@test.invalid>')`)
	if got, err := db.GroupDBsHaveArticles(); err != nil || !got {
		t.Fatalf("GroupDBsHaveArticles with a group database with articles = %v, %v; want true, nil", got, err)
	}

	var nilDB *Database
	if _, err := nilDB.GroupDBsHaveArticles(); err == nil {
		t.Fatal("GroupDBsHaveArticles on a nil Database: want an error")
	}
	if _, err := (&Database{}).GroupDBsHaveArticles(); err == nil {
		t.Fatal("GroupDBsHaveArticles without a main database: want an error")
	}
}
