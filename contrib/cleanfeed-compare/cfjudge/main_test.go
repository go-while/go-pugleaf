package main

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStripPath(t *testing.T) {
	self, feeder := tokenSet("arc1.test,cluster.test"), tokenSet("news-can.test")
	for _, c := range []struct {
		in, want string
		via      bool
	}{
		{"cluster.test!arc1.test!news-can.test!up.example!not-for-mail", "up.example!not-for-mail", true},
		{"arc1.test!News-Can.test!up.example!not-for-mail", "up.example!not-for-mail", true},
		{"arc1.test!news-can.test.MISMATCH!other.test!up.example!x", "other.test!up.example!x", false},
		{"arc1.test!other.test!news-can.test!x", "other.test!news-can.test!x", false},
		{"news-can.test!x", "x", true},
		{"x!y", "x!y", false},
	} {
		got, via := stripPath(c.in, self, feeder)
		if got != c.want || via != c.via {
			t.Errorf("stripPath(%q) = %q,%v; want %q,%v", c.in, got, via, c.want, c.via)
		}
	}
}

func TestRebuildHeadFoldedPath(t *testing.T) {
	stored := "From: a@b.example\nPath: arc1.test!news-can.test!up.example\n\t!not-for-mail\nSubject: s\n"
	lines, p, via := rebuildHead(stored, tokenSet("arc1.test"), tokenSet("news-can.test"))
	if !via || p != "up.example !not-for-mail" {
		t.Fatalf("path %q via %v", p, via)
	}
	want := "From: a@b.example|Path: up.example !not-for-mail|Subject: s"
	if got := strings.Join(lines, "|"); got != want {
		t.Fatalf("lines %q, want %q", got, want)
	}
}

func TestHeaderValue(t *testing.T) {
	lines := []string{"Subject: one", " two", "subject: other", "Content-Type: text/plain;", "\tcharset=utf-8"}
	if got := headerValue(lines, "SUBJECT"); got != "one two" {
		t.Errorf("subject %q", got)
	}
	if got := headerValue(lines, "content-type"); got != "text/plain; charset=utf-8" {
		t.Errorf("content-type %q", got)
	}
	if got := headerValue(lines, "Path"); got != "" {
		t.Errorf("absent header %q", got)
	}
}

func TestWildmat(t *testing.T) {
	pats := []string{"comp.*", "!comp.binaries.*", "alt.test"}
	for name, want := range map[string]bool{"comp.lang.go": true, "comp.binaries.x": false, "alt.test": true, "alt.tests": false} {
		if got := wildmat(pats, name); got != want {
			t.Errorf("wildmat(%q) = %v", name, got)
		}
	}
}

func TestGroupDBFile(t *testing.T) {
	// layout of internal/database: db/<md5(name)>/<SanitizeGroupName(name)>.db
	if got := groupDBFile("/d", "comp.lang.go"); got != "/d/db/5402fe487242d7ed6b1b0376e39c88da/comp_lang_go.db" {
		t.Fatalf("groupDBFile = %q", got)
	}
	if got := groupDBFile("/d", "..."); !strings.HasSuffix(got, "/junk.db") {
		t.Fatalf("groupDBFile = %q", got)
	}
}

func TestParseTime(t *testing.T) {
	want := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	for _, s := range []string{"2026-12-24 11:00:00.123+01:00", "2026-12-24 10:00:00", "2026-12-24T10:00:00Z"} {
		if got := parseTime(s).Truncate(time.Second); !got.Equal(want) {
			t.Errorf("parseTime(%q) = %v", s, got)
		}
	}
	if !parseTime("garbage").IsZero() {
		t.Error("garbage parsed")
	}
}

func TestAllModerated(t *testing.T) {
	m := map[string]bool{"a.mod": true, "b.mod": true}
	if !allModerated("a.mod, b.mod", m) || allModerated("a.mod,c.open", m) || allModerated("", m) {
		t.Error("allModerated")
	}
}

func TestBodyLines(t *testing.T) {
	if n := len(bodyLines("")); n != 0 {
		t.Errorf("empty body: %d lines", n)
	}
	if got := strings.Join(bodyLines("a\r\nb\nc"), "|"); got != "a|b|c" {
		t.Errorf("bodyLines %q", got)
	}
}

// A '#' or '?' in the data root must neither cut the path short nor drop mode=ro.
func TestOpenROEscapesPath(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "a#b?c")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "g.db")
	rw, err := sql.Open("sqlite3", "file:"+(&url.URL{Path: file}).EscapedPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rw.Exec(`CREATE TABLE articles (article_num INTEGER PRIMARY KEY, imported_at DATETIME)`); err != nil {
		t.Fatal(err)
	}
	for i, ts := range []string{"2026-12-01 00:00:00", "2026-12-24 09:00:00", "2026-12-24 08:59:00", "2026-12-24 11:00:00"} {
		if _, err := rw.Exec(`INSERT INTO articles VALUES (?, ?)`, i+1, ts); err != nil {
			t.Fatal(err)
		}
	}
	rw.Close()
	db, err := openRO(file)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO articles VALUES (9, '2026-12-24 12:00:00')`); err == nil {
		t.Fatal("write through openRO succeeded")
	}
	from := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	// article 3 is a minute early but inside the slack: the scan goes past it to article 2
	if first, err := firstInWindow(db, from, time.Hour); err != nil || first != 2 {
		t.Fatalf("firstInWindow = %d, %v; want 2", first, err)
	}
	if first, _ := firstInWindow(db, from.Add(24*time.Hour), time.Hour); first != 0 {
		t.Fatalf("firstInWindow after the newest = %d; want 0", first)
	}
	entries, _ := os.ReadDir(base)
	if len(entries) != 1 {
		t.Fatalf("files below the temp dir: %v (a truncated path was created)", entries)
	}
}
