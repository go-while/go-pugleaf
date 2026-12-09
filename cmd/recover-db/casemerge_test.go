package main

// Tests of -merge-case-variants (casemerge.go, plan case-variant-group-merge). Every database
// lives below t.TempDir() (adfOptOpenDB); ./data is never used and recoverExit is never called.

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// cmArt is one fixture article.
type cmArt struct {
	num            int64
	mid, refs, day string
	body           string
	spam, hide     int
}

// cmGroup creates the newsgroup name and returns its id.
func cmGroup(t *testing.T, db *database.Database, name string) int64 {
	t.Helper()
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: true}); err != nil {
		t.Fatalf("InsertNewsgroup %s: %v", name, err)
	}
	ng, err := db.MainDBGetNewsgroup(name)
	if err != nil {
		t.Fatalf("MainDBGetNewsgroup %s: %v", name, err)
	}
	return ng.ID
}

// cmHeaders is the stored header block of a fixture article.
func cmHeaders(group string, a cmArt) string {
	h := fmt.Sprintf("Path: test!not-for-mail\nFrom: tester@cm.invalid\nNewsgroups: %s\nSubject: cm %s\nDate: %s 10:00:00 +0000\nMessage-ID: %s", group, a.mid, a.day, a.mid)
	if a.refs != "" {
		h += "\nReferences: " + a.refs
	}
	return h
}

// cmInsert stores arts in the group database of group and closes that database again (the
// merge opens variants read-only and removes their files).
func cmInsert(t *testing.T, db *database.Database, group string, arts []cmArt) {
	t.Helper()
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", group, err)
	}
	for _, a := range arts {
		if _, err := gdb.DB.Exec(
			`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, path, headers_json, body_text, downloaded, spam, hide)
			 VALUES (?, ?, ?, 'tester@cm.invalid', ?, ?, ?, 10, 1, 'test!not-for-mail', ?, ?, 1, ?, ?)`,
			a.num, a.mid, "cm "+a.mid, a.day+" 10:00:00", a.day+" 10:00:00 +0000", a.refs, cmHeaders(group, a), a.body, a.spam, a.hide,
		); err != nil {
			t.Fatalf("insert %s into %s: %v", a.mid, group, err)
		}
	}
	if err := db.ForceCloseGroupDB(gdb); err != nil {
		t.Fatalf("ForceCloseGroupDB %s: %v", group, err)
	}
}

// cmStored is one article as a group database holds it.
type cmStored struct {
	num           int64
	headers, body string
	hide          int
}

// cmArticles reads every article of group (through the pool) by message-id.
func cmArticles(t *testing.T, db *database.Database, group string) map[string]cmStored {
	t.Helper()
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", group, err)
	}
	defer gdb.Return()
	rows, err := gdb.DB.Query(`SELECT message_id, article_num, headers_json, body_text, hide FROM articles`)
	if err != nil {
		t.Fatalf("select articles of %s: %v", group, err)
	}
	defer rows.Close()
	out := make(map[string]cmStored)
	for rows.Next() {
		var mid string
		var s cmStored
		if err := rows.Scan(&mid, &s.num, &s.headers, &s.body, &s.hide); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out[mid] = s
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// cmFileHash returns the sha256 of a file ("" when it does not exist).
func cmFileHash(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// cmDBFiles hashes every *.db file below dir.
func cmDBFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".db") {
			out[path] = cmFileHash(t, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return out
}

// cmNewsgroups lists name -> id of every newsgroups row.
func cmNewsgroups(t *testing.T, db *database.Database) map[string]int64 {
	t.Helper()
	groups, err := db.MainDBGetAllNewsgroups()
	if err != nil {
		t.Fatalf("MainDBGetAllNewsgroups: %v", err)
	}
	out := make(map[string]int64, len(groups))
	for _, g := range groups {
		out[g.Name] = g.ID
	}
	return out
}

// cmBackupRuns lists the run directories below <data>/case-merge-backup.
func cmBackupRuns(t *testing.T, dataDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dataDir, caseMergeBackupRoot))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read backup root: %v", err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestCaseMergeMatcher(t *testing.T) {
	cases := []struct {
		arg  string
		name string
		want bool
	}{
		{"$all", "net.general", true},
		{"", "net.general", true},
		{"NET.*", "net.general", true},
		{"net.*", "comp.lang", false},
		{"NET.General", "net.general", true},
		{"comp.x, NET.general", "net.general", true},
		{"comp.x", "net.general", false},
	}
	for _, tc := range cases {
		if got := caseMergeMatcher(tc.arg)(tc.name); got != tc.want {
			t.Errorf("caseMergeMatcher(%q)(%q) = %v, want %v", tc.arg, tc.name, got, tc.want)
		}
	}
}

func TestCaseMergeFindVariantGroups(t *testing.T) {
	groups := []*models.Newsgroup{
		{Name: "net.general"}, {Name: "NET.general"}, {Name: "digitalmars.D"},
		{Name: "D.gnu"}, {Name: "comp.lang.go"}, {Name: "Net.General"},
	}
	got := findCaseVariantGroups(groups, caseMergeMatcher("$all"))
	if len(got) != 1 {
		t.Fatalf("found %d names, want only net.general: %v", len(got), got)
	}
	var names []string
	for _, g := range got["net.general"] {
		names = append(names, g.Name)
	}
	if want := []string{"NET.general", "Net.General", "net.general"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("spellings %v, want %v", names, want)
	}
	if got := findCaseVariantGroups(groups, caseMergeMatcher("comp.*")); len(got) != 0 {
		t.Fatalf("comp.* found %v, want nothing", got)
	}
}

func TestCaseMergeChooseTarget(t *testing.T) {
	names := func(set caseSet) (string, []string) {
		var v []string
		for _, m := range set.Variants {
			v = append(v, m.Name)
		}
		return set.Target.Name, v
	}
	cases := []struct {
		label       string
		lower       string
		members     []caseMember
		wantTarget  string
		wantVariant []string
	}{
		{"lowercase present wins over more articles", "net.general",
			[]caseMember{{Name: "NET.general", Articles: 76}, {Name: "net.general", Articles: 10}},
			"net.general", []string{"NET.general"}},
		{"no lowercase twin: most articles", "alt.foo",
			[]caseMember{{Name: "ALT.foo", Articles: 3}, {Name: "Alt.Foo", Articles: 5}},
			"Alt.Foo", []string{"ALT.foo"}},
		{"three-way with lowercase", "net.v7bugs",
			[]caseMember{{Name: "NET.v7bugs", Articles: 22}, {Name: "Net.V7bugs", Articles: 1}, {Name: "net.v7bugs", Articles: 26}},
			"net.v7bugs", []string{"NET.v7bugs", "Net.V7bugs"}},
		{"three-way without lowercase, tie to the name sorting last", "a.b",
			[]caseMember{{Name: "A.B", Articles: 1}, {Name: "A.b", Articles: 4}, {Name: "a.B", Articles: 4}},
			"a.B", []string{"A.B", "A.b"}},
		{"unreadable never wins by count", "x.y",
			[]caseMember{{Name: "X.Y", Articles: 0, CountErr: errors.New("broken")}, {Name: "X.y", Articles: 0}},
			"X.y", []string{"X.Y"}},
	}
	for _, tc := range cases {
		target, variants := names(chooseCaseTarget(tc.lower, tc.members))
		if target != tc.wantTarget || !reflect.DeepEqual(variants, tc.wantVariant) {
			t.Errorf("%s: target %q variants %v, want %q %v", tc.label, target, variants, tc.wantTarget, tc.wantVariant)
		}
	}
}

// cmFixture is the data of the merge tests: net.general with a lowercase target, alt.foo
// three ways without one, and digitalmars.D without a twin.
type cmFixture struct {
	db      *database.Database
	dir     string
	ids     map[string]int64
	variant map[string][]cmArt
}

func cmSetup(t *testing.T) *cmFixture {
	t.Helper()
	db := adfOptOpenDB(t)
	f := &cmFixture{db: db, dir: db.GetDataDir(), ids: make(map[string]int64), variant: make(map[string][]cmArt)}
	for _, name := range []string{"net.general", "NET.general", "ALT.foo", "Alt.Foo", "alt.Foo", "digitalmars.D"} {
		f.ids[name] = cmGroup(t, db, name)
	}
	cmInsert(t, db, "net.general", []cmArt{
		{num: 1, mid: "<a@cm>", day: "2024-01-01", body: "root a"},
		{num: 2, mid: "<b@cm>", day: "2024-01-02", body: "b in the target"},
	})
	f.variant["NET.general"] = []cmArt{
		{num: 1, mid: "<b@cm>", day: "2024-01-02", body: "b in the variant"}, // already in the target
		{num: 2, mid: "<c@cm>", refs: "<a@cm>", day: "2024-01-03", body: "reply to a\nsecond line"},
		{num: 3, mid: "<d@cm>", day: "2024-01-04", body: "hidden d", hide: 1, spam: 2},
	}
	cmInsert(t, db, "NET.general", f.variant["NET.general"])
	cmInsert(t, db, "ALT.foo", []cmArt{
		{num: 1, mid: "<f1@cm>", day: "2024-02-01", body: "f1"},
		{num: 2, mid: "<f2@cm>", day: "2024-02-02", body: "f2"},
		{num: 3, mid: "<f3@cm>", day: "2024-02-03", body: "f3"},
	})
	f.variant["Alt.Foo"] = []cmArt{{num: 1, mid: "<f4@cm>", refs: "<f1@cm>", day: "2024-02-04", body: "f4"}}
	cmInsert(t, db, "Alt.Foo", f.variant["Alt.Foo"])
	f.variant["alt.Foo"] = []cmArt{
		{num: 1, mid: "<f1@cm>", day: "2024-02-01", body: "f1"},
		{num: 2, mid: "<f5@cm>", day: "2024-02-05", body: "f5"},
	}
	cmInsert(t, db, "alt.Foo", f.variant["alt.Foo"])
	cmInsert(t, db, "digitalmars.D", []cmArt{{num: 1, mid: "<dm@cm>", day: "2024-03-01", body: "dm"}})
	return f
}

func TestCaseMergeDryRunWritesNothing(t *testing.T) {
	f := cmSetup(t)
	files := cmDBFiles(t, filepath.Join(f.dir, "db"))
	rows := cmNewsgroups(t, f.db)

	sets, err := planCaseMerge(f.db, f.dir, caseMergeMatcher("$all"))
	if err != nil {
		t.Fatalf("planCaseMerge: %v", err)
	}
	if len(sets) != 2 || sets[0].Lower != "alt.foo" || sets[0].Target.Name != "ALT.foo" || sets[0].Target.Articles != 3 ||
		sets[1].Lower != "net.general" || sets[1].Target.Name != "net.general" || len(sets[1].Variants) != 1 || sets[1].Variants[0].Articles != 3 {
		t.Fatalf("plan = %+v", sets)
	}
	if code := runCaseMergeMode(f.db, f.dir, "$all", false, false); code != 0 {
		t.Fatalf("dry run exit code %d, want 0", code)
	}
	if got := cmDBFiles(t, filepath.Join(f.dir, "db")); !reflect.DeepEqual(got, files) {
		t.Fatalf("group database files changed by the dry run:\nbefore %v\nafter  %v", files, got)
	}
	if got := cmNewsgroups(t, f.db); !reflect.DeepEqual(got, rows) {
		t.Fatalf("newsgroups changed by the dry run: before %v after %v", rows, got)
	}
	if runs := cmBackupRuns(t, f.dir); len(runs) != 0 {
		t.Fatalf("the dry run made backups: %v", runs)
	}
}

func TestCaseMergeMovesArticlesAndRemovesVariants(t *testing.T) {
	f := cmSetup(t)
	db := f.db
	mainDB := db.GetMainDB()
	// a section link of the variant, and fetch progress of both spellings
	if _, err := mainDB.Exec(`INSERT INTO sections (name, display_name) VALUES ('cmsec', 'cm section')`); err != nil {
		t.Fatalf("insert section: %v", err)
	}
	if _, err := mainDB.Exec(`INSERT INTO section_groups (section_id, newsgroup_name) SELECT id, 'NET.general' FROM sections WHERE name = 'cmsec'`); err != nil {
		t.Fatalf("insert section_groups: %v", err)
	}
	prog, err := database.NewProgressDB(f.dir)
	if err != nil {
		t.Fatalf("NewProgressDB: %v", err)
	}
	for group, last := range map[string]int64{"NET.general": 7, "net.general": 9} {
		if err := prog.UpdateProgress("cmprov", group, last); err != nil {
			t.Fatalf("UpdateProgress %s: %v", group, err)
		}
	}
	if err := prog.Close(); err != nil {
		t.Fatalf("progress close: %v", err)
	}
	dmFile := database.GroupDBFile(f.dir, "digitalmars.D")
	dmHash := cmFileHash(t, dmFile)

	if code := runCaseMergeMode(db, f.dir, "$all", true, false); code != 0 {
		t.Fatalf("merge exit code %d, want 0", code)
	}

	// net.general: a, b (its own copy kept), c and d copied with their headers and body
	got := cmArticles(t, db, "net.general")
	if len(got) != 4 {
		t.Fatalf("net.general has %d articles, want 4: %v", len(got), got)
	}
	if got["<b@cm>"].body != "b in the target" {
		t.Fatalf("<b@cm> was replaced: %q", got["<b@cm>"].body)
	}
	for _, a := range f.variant["NET.general"][1:] {
		s, ok := got[a.mid]
		if !ok || s.body != a.body || s.headers != cmHeaders("NET.general", a) {
			t.Fatalf("%s in net.general = %+v, want body %q and the variant's headers", a.mid, s, a.body)
		}
	}
	if got["<d@cm>"].hide != 1 {
		t.Fatalf("<d@cm> hide = %d, want 1 (kept from the variant)", got["<d@cm>"].hide)
	}
	// alt.foo three ways: ALT.foo (3 articles) is the target, f1 is not stored twice
	alt := cmArticles(t, db, "ALT.foo")
	for _, mid := range []string{"<f1@cm>", "<f2@cm>", "<f3@cm>", "<f4@cm>", "<f5@cm>"} {
		if _, ok := alt[mid]; !ok {
			t.Fatalf("ALT.foo misses %s: %v", mid, alt)
		}
	}
	if len(alt) != 5 {
		t.Fatalf("ALT.foo has %d articles, want 5", len(alt))
	}

	// threads of the targets were rebuilt: c hangs below a, f4 below f1
	for group, pair := range map[string][2]string{"net.general": {"<a@cm>", "<c@cm>"}, "ALT.foo": {"<f1@cm>", "<f4@cm>"}} {
		arts := cmArticles(t, db, group)
		root, child := arts[pair[0]].num, arts[pair[1]].num
		gdb, err := db.GetGroupDB(group)
		if err != nil {
			t.Fatalf("GetGroupDB %s: %v", group, err)
		}
		var r int64
		var p sql.NullInt64
		err = gdb.DB.QueryRow(`SELECT root_article, parent_article FROM threads WHERE child_article = ?`, child).Scan(&r, &p)
		gdb.Return()
		if err != nil || r != root || p.Int64 != root {
			t.Fatalf("%s: threads row of %s = root %d parent %v (%v), want %d/%d", group, pair[1], r, p, err, root, root)
		}
	}

	// the variants are gone: rows, files, directories; the backups are there
	rows := cmNewsgroups(t, db)
	for _, name := range []string{"NET.general", "Alt.Foo", "alt.Foo"} {
		if _, ok := rows[name]; ok {
			t.Fatalf("newsgroups row of %s still exists", name)
		}
		path := database.GroupDBFile(f.dir, name)
		if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("database directory of %s still exists: %v", name, err)
		}
	}
	for _, name := range []string{"net.general", "ALT.foo", "digitalmars.D"} {
		if rows[name] != f.ids[name] {
			t.Fatalf("newsgroups row of %s = %d, want %d", name, rows[name], f.ids[name])
		}
	}
	runs := cmBackupRuns(t, f.dir)
	if len(runs) != 1 {
		t.Fatalf("backup runs %v, want one", runs)
	}
	backup := filepath.Join(f.dir, caseMergeBackupRoot, runs[0], "db", database.MD5Hash("NET.general"), "NET_general.db")
	n, exists, err := countGroupArticlesAt(backup)
	if err != nil || !exists || n != 3 {
		t.Fatalf("backup %s: %d articles, exists %v, err %v; want 3", backup, n, exists, err)
	}

	// links: the section now lists net.general, the variant's progress row is gone
	var secName string
	if err := mainDB.QueryRow(`SELECT newsgroup_name FROM section_groups`).Scan(&secName); err != nil || secName != "net.general" {
		t.Fatalf("section_groups = %q (%v), want net.general", secName, err)
	}
	prog, err = database.NewProgressDB(f.dir)
	if err != nil {
		t.Fatalf("NewProgressDB: %v", err)
	}
	entries, err := prog.GetAllProgress()
	if cerr := prog.Close(); cerr != nil {
		t.Errorf("progress close: %v", cerr)
	}
	if err != nil || len(entries) != 1 || entries[0].NewsgroupName != "net.general" || entries[0].LastArticle != 9 {
		t.Fatalf("progress after the merge = %+v (%v), want only net.general at 9", entries, err)
	}

	// digitalmars.D has no twin: untouched
	if h := cmFileHash(t, dmFile); h != dmHash {
		t.Fatalf("digitalmars.D database changed")
	}

	// a re-run finds nothing to do and changes nothing
	files := cmDBFiles(t, filepath.Join(f.dir, "db"))
	if code := runCaseMergeMode(db, f.dir, "$all", true, false); code != 0 {
		t.Fatalf("re-run exit code %d, want 0", code)
	}
	if after := cmDBFiles(t, filepath.Join(f.dir, "db")); len(after) != len(files) {
		t.Fatalf("re-run changed the group database files: %v -> %v", files, after)
	}
	if got := cmArticles(t, db, "net.general"); len(got) != 4 {
		t.Fatalf("re-run: net.general has %d articles, want 4", len(got))
	}
	if r := cmBackupRuns(t, f.dir); len(r) != 1 {
		t.Fatalf("re-run made backups: %v", r)
	}
	if got := cmNewsgroups(t, db); !reflect.DeepEqual(got, rows) {
		t.Fatalf("re-run changed newsgroups: %v -> %v", rows, got)
	}
}

// countGroupArticlesAt counts the articles of a database file (read-only).
func countGroupArticlesAt(path string) (int64, bool, error) {
	if _, err := os.Stat(path); err != nil {
		return 0, false, err
	}
	db, err := sql.Open("sqlite3", readOnlyDSN(path))
	if err != nil {
		return 0, true, err
	}
	defer db.Close()
	var n int64
	err = db.QueryRow(`SELECT COUNT(*) FROM articles`).Scan(&n)
	return n, true, err
}

func TestCaseMergeBrokenVariantStays(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	for _, name := range []string{"net.a", "NET.a", "comp.b", "COMP.b"} {
		cmGroup(t, db, name)
	}
	cmInsert(t, db, "net.a", []cmArt{{num: 1, mid: "<na1@cm>", day: "2024-01-01", body: "na1"}})
	cmInsert(t, db, "NET.a", []cmArt{{num: 1, mid: "<na2@cm>", day: "2024-01-02", body: "na2"}})
	cmInsert(t, db, "comp.b", []cmArt{{num: 1, mid: "<cb1@cm>", day: "2024-01-01", body: "cb1"}})
	cmInsert(t, db, "COMP.b", []cmArt{{num: 1, mid: "<cb2@cm>", day: "2024-01-02", body: "cb2"}})
	broken := database.GroupDBFile(dir, "NET.a")
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(broken + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("remove %s: %v", broken+suffix, err)
		}
	}
	if err := os.WriteFile(broken, []byte(strings.Repeat("this is not a database ", 200)), 0644); err != nil {
		t.Fatalf("break %s: %v", broken, err)
	}
	brokenHash := cmFileHash(t, broken)

	if code := runCaseMergeMode(db, dir, "$all", true, false); code != 1 {
		t.Fatalf("exit code %d, want 1 (one variant failed)", code)
	}
	rows := cmNewsgroups(t, db)
	if _, ok := rows["NET.a"]; !ok {
		t.Fatalf("the broken variant's row was deleted")
	}
	if h := cmFileHash(t, broken); h != brokenHash {
		t.Fatalf("the broken variant's file changed or went (hash %q)", h)
	}
	if _, ok := rows["COMP.b"]; ok {
		t.Fatalf("COMP.b was not merged")
	}
	if got := cmArticles(t, db, "comp.b"); len(got) != 2 {
		t.Fatalf("comp.b has %d articles, want 2", len(got))
	}
	if got := cmArticles(t, db, "net.a"); len(got) != 1 {
		t.Fatalf("net.a has %d articles, want its own 1", len(got))
	}
}

func TestCaseMergeHistoryRepointed(t *testing.T) {
	f := cmSetup(t)
	histDir := filepath.Join(f.dir, "history")
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.HistoryDir = histDir
	cfg.BatchTimeout = 50
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	before := h.GetStats()
	tid, vid := f.ids["net.general"], f.ids["NET.general"]
	h.AddArticleAt("<a@cm>", tid, 1)
	h.AddArticleAt("<b@cm>", tid, 2)
	for _, a := range f.variant["NET.general"] {
		h.AddArticleAt(a.mid, vid, a.num)
	}
	if err := waitCaseHistory(h, before, 5); err != nil {
		t.Fatalf("seed history: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("history close: %v", err)
	}

	if code := runCaseMergeMode(f.db, f.dir, "net.general", true, false); code != 0 {
		t.Fatalf("merge exit code %d, want 0", code)
	}
	if rows := cmNewsgroups(t, f.db); rows["ALT.foo"] == 0 || rows["Alt.Foo"] == 0 || rows["alt.Foo"] == 0 {
		t.Fatalf("-group net.general touched alt.foo: %v", rows)
	}
	arts := cmArticles(t, f.db, "net.general")

	h, err = history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	defer h.Close()
	for _, mid := range []string{"<a@cm>", "<b@cm>", "<c@cm>", "<d@cm>"} {
		locs, err := h.LookupLocations(mid)
		want := []history.Location{{GroupID: tid, ArticleNum: arts[mid].num}}
		if err != nil || !reflect.DeepEqual(locs, want) {
			t.Fatalf("history of %s = %v (%v), want %v", mid, locs, err, want)
		}
	}
}
