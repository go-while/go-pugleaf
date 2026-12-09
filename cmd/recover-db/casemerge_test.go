package main

// Tests of -merge-case-variants (casemerge.go, plan case-variant-group-merge). Every database
// lives below t.TempDir() (adfOptOpenDB); ./data is never used and recoverExit is never called.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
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
		// comma lists may mix names and prefix* items
		{"comp.*,NET.*", "net.general", true},
		{"comp.*, alt.x", "net.general", false},
		{"alt.*,net.general", "alt.foo", true},
		{"alt.*,net.general", "net.general", true},
		{"alt.*,net.general", "net.misc", false},
		{"comp.x,$all", "net.general", true},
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
	mainHash := cmMainDBHash(t, f)
	if code := runCaseMergeDryRun(f.dir, "$all"); code != 0 {
		t.Fatalf("dry run exit code %d, want 0", code)
	}
	if got := cmMainDBHash(t, f); got != mainHash {
		t.Fatalf("main database changed by the dry run:\nbefore %s\nafter  %s", mainHash, got)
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

// cmMainDBHash checkpoints the main database (f.db keeps it open in WAL mode) and hashes the
// file and its -wal (the -shm holds reader marks only).
func cmMainDBHash(t *testing.T, f *cmFixture) string {
	t.Helper()
	if _, err := f.db.GetMainDB().Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	path := database.MainDBFile(f.dir)
	return cmFileHash(t, path) + "/" + cmFileHash(t, path+"-wal")
}

func TestCaseMergeDryRunStopsOnPendingMigration(t *testing.T) {
	f := cmSetup(t)
	if _, err := f.db.GetMainDB().Exec(`DELETE FROM schema_migrations WHERE filename = (SELECT MAX(filename) FROM schema_migrations WHERE db_type = 'main')`); err != nil {
		t.Fatalf("delete a schema_migrations row: %v", err)
	}
	mainHash := cmMainDBHash(t, f)
	if code := runCaseMergeDryRun(f.dir, "$all"); code != 1 {
		t.Fatalf("dry run with a pending migration: exit code %d, want 1", code)
	}
	if got := cmMainDBHash(t, f); got != mainHash {
		t.Fatalf("main database changed by the dry run")
	}

	empty := t.TempDir()
	if code := runCaseMergeDryRun(empty, "$all"); code != 1 {
		t.Fatalf("dry run without a main database: exit code %d, want 1", code)
	}
	if _, err := os.Stat(filepath.Join(empty, "cfg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the dry run created %s/cfg: %v", empty, err)
	}
}

func TestCaseMergeCopiesZeroAndNegativeNumbers(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	cmGroup(t, db, "net.odd")
	cmGroup(t, db, "NET.odd")
	cmInsert(t, db, "net.odd", []cmArt{{num: 1, mid: "<o1@cm>", day: "2024-01-01", body: "o1"}})
	variant := []cmArt{
		{num: -1, mid: "<om1@cm>", day: "2024-01-02", body: "numbered -1"},
		{num: 0, mid: "<o0@cm>", day: "2024-01-03", body: "numbered 0"},
		{num: 1, mid: "<o1@cm>", day: "2024-01-01", body: "o1"},
		{num: 2, mid: "<o2@cm>", refs: "<om1@cm>", day: "2024-01-04", body: "reply to -1"},
	}
	cmInsert(t, db, "NET.odd", variant)

	if code := runCaseMergeMode(db, dir, "$all", false); code != 0 {
		t.Fatalf("merge exit code %d, want 0", code)
	}
	got := cmArticles(t, db, "net.odd")
	if len(got) != 4 {
		t.Fatalf("net.odd has %d articles, want 4: %v", len(got), got)
	}
	for _, a := range variant {
		if s, ok := got[a.mid]; !ok || s.body != a.body || s.num <= 0 {
			t.Fatalf("%s in net.odd = %+v (found %v), want body %q with a new positive number", a.mid, s, ok, a.body)
		}
	}
	if _, ok := cmNewsgroups(t, db)["NET.odd"]; ok {
		t.Fatalf("NET.odd was not merged")
	}
}

// cmRawDB writes a database file by hand (a variant database of an old or foreign schema).
func cmRawDB(t *testing.T, path string, stmts ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer raw.Close()
	for _, q := range stmts {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// The plan reads a cleanly closed WAL database without leaving -wal/-shm files behind
// (noSideFilesDSN); a read-only open in WAL mode would create them.
func TestCaseMergePlanLeavesNoSideFiles(t *testing.T) {
	dir := t.TempDir()
	path := database.GroupDBFile(dir, "NET.wal")
	cmRawDB(t, path, `PRAGMA journal_mode=WAL`,
		`CREATE TABLE articles (article_num INTEGER PRIMARY KEY, message_id TEXT NOT NULL UNIQUE)`,
		`INSERT INTO articles VALUES (1, '<w1@cm>'), (2, '<w2@cm>')`)
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fixture: %s%s exists after close (%v)", path, suffix, err)
		}
	}
	hash := cmFileHash(t, path)
	n, exists, err := countGroupArticles(dir, "NET.wal")
	if err != nil || !exists || n != 2 {
		t.Fatalf("countGroupArticles = %d, exists %v, %v; want 2", n, exists, err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the plan left %s%s behind (%v)", path, suffix, err)
		}
	}
	if h := cmFileHash(t, path); h != hash {
		t.Fatalf("the plan changed %s", path)
	}
}

func TestCaseMergeOldVariantSchema(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	for _, name := range []string{"net.old", "NET.old", "comp.empty", "COMP.empty"} {
		cmGroup(t, db, name)
	}
	cmInsert(t, db, "net.old", []cmArt{{num: 1, mid: "<p1@cm>", day: "2024-01-01", body: "p1"}})
	cmInsert(t, db, "comp.empty", []cmArt{{num: 1, mid: "<e1@cm>", day: "2024-01-01", body: "e1"}})
	// NET.old: a group database without the spam, hide, path, bytes and lines columns
	cmRawDB(t, database.GroupDBFile(dir, "NET.old"),
		`CREATE TABLE articles (article_num INTEGER PRIMARY KEY, message_id TEXT NOT NULL UNIQUE, subject TEXT, from_header TEXT, date_sent DATETIME, date_string TEXT, "references" TEXT, headers_json TEXT, body_text TEXT)`,
		`INSERT INTO articles VALUES (1, '<p2@cm>', 'old p2', 'x@cm.invalid', '2024-01-02 10:00:00', '2024-01-02 10:00:00 +0000', '', 'Subject: old p2', 'old body')`)
	// COMP.empty: a database file without an articles table
	empty := database.GroupDBFile(dir, "COMP.empty")
	cmRawDB(t, empty, `CREATE TABLE something (x INTEGER)`)
	emptyHash := cmFileHash(t, empty)

	if code := runCaseMergeMode(db, dir, "$all", false); code != 1 {
		t.Fatalf("exit code %d, want 1 (COMP.empty cannot be merged)", code)
	}
	rows := cmNewsgroups(t, db)
	if _, ok := rows["NET.old"]; ok {
		t.Fatalf("NET.old (old schema) was not merged")
	}
	got := cmArticles(t, db, "net.old")
	if len(got) != 2 || got["<p2@cm>"].body != "old body" || got["<p2@cm>"].headers != "Subject: old p2" {
		t.Fatalf("net.old = %v, want p1 and p2 with the old body and headers", got)
	}
	if _, ok := rows["COMP.empty"]; !ok {
		t.Fatalf("COMP.empty (no articles table) was deleted")
	}
	if h := cmFileHash(t, empty); h != emptyHash {
		t.Fatalf("COMP.empty's file changed or went")
	}
}

func TestCaseMergePageByteBound(t *testing.T) {
	f := cmSetup(t)
	src, path, exists, err := openGroupDBReadOnly(f.dir, "NET.general")
	if err != nil || !exists {
		t.Fatalf("open %s: exists %v, %v", path, exists, err)
	}
	defer src.Close()
	cols, err := articleColumns(src)
	if err != nil {
		t.Fatalf("articleColumns: %v", err)
	}
	q, err := caseMergePageQuery(cols)
	if err != nil {
		t.Fatalf("caseMergePageQuery: %v", err)
	}
	var got []string
	from := int64(math.MinInt64)
	for {
		page, err := readCaseMergePage(src, q, from, caseMergePage, 1)
		if err != nil {
			t.Fatalf("readCaseMergePage: %v", err)
		}
		if len(page) == 0 {
			break
		}
		if len(page) != 1 {
			t.Fatalf("page of %d articles with a 1 byte bound, want 1", len(page))
		}
		got = append(got, page[0].MessageID)
		from = page[0].DBArtNum + 1
	}
	if want := []string{"<b@cm>", "<c@cm>", "<d@cm>"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pages read %v, want %v", got, want)
	}
}

// cmFakeHistory records the history updates of a merge; every update counts as committed.
type cmFakeHistory struct {
	adds, removes []string // "message-id groupID:articleNum"
	stats         history.HistoryStats
}

func (h *cmFakeHistory) AddArticleAt(mid string, groupID, num int64) {
	h.adds = append(h.adds, fmt.Sprintf("%s %d:%d", mid, groupID, num))
	h.stats.TotalAdds++
	h.stats.TotalCommitted++
}

func (h *cmFakeHistory) RemoveArticleAt(mid string, groupID, num int64) {
	h.removes = append(h.removes, fmt.Sprintf("%s %d:%d", mid, groupID, num))
	h.stats.TotalRemoves++
	h.stats.TotalCommitted++
}

func (h *cmFakeHistory) GetStats() history.HistoryStats { return h.stats }

func TestCaseMergeMainDBLinksAndHistory(t *testing.T) {
	f := cmSetup(t)
	db := f.db
	mainDB := db.GetMainDB()
	tid, vid := f.ids["net.general"], f.ids["NET.general"]
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := mainDB.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO users (id, username, email, password_hash, display_name) VALUES (101, 'cmu1', 'cmu1@cm.invalid', 'x', 'u1'), (102, 'cmu2', 'cmu2@cm.invalid', 'x', 'u2')`)
	// spam: <c@cm> (variant number 2), and number 99, which is no article of the variant
	exec(`INSERT INTO spam (newsgroup_id, article_num) VALUES (?, 2), (?, 99)`, vid, vid)
	exec(`INSERT INTO user_spam_flags (user_id, newsgroup_id, article_num) VALUES (101, ?, 2), (102, ?, 3)`, vid, vid)
	// favorites: user 101 has only the variant, user 102 both spellings
	exec(`INSERT INTO user_favorite_groups (user_id, newsgroup_id, position) VALUES (101, ?, 1), (102, ?, 1), (102, ?, 2)`, vid, tid, vid)
	exec(`INSERT INTO post_queue (newsgroup_id, message_id) VALUES (?, '<pq@cm>')`, vid)
	// sections: cms1 lists both spellings (the variant's link is dropped), cms2 only the variant (moved)
	exec(`INSERT INTO sections (name, display_name) VALUES ('cms1', 's1'), ('cms2', 's2')`)
	exec(`INSERT INTO section_groups (section_id, newsgroup_name) SELECT id, 'net.general' FROM sections WHERE name = 'cms1'`)
	exec(`INSERT INTO section_groups (section_id, newsgroup_name) SELECT id, 'NET.general' FROM sections WHERE name IN ('cms1', 'cms2')`)
	// the hierarchy count of the variant's top level is off on purpose: the merge recounts it
	var top string
	if err := mainDB.QueryRow(`SELECT COALESCE(hierarchy, '') FROM newsgroups WHERE id = ?`, vid).Scan(&top); err != nil {
		t.Fatalf("hierarchy of NET.general: %v", err)
	}
	if top == "" {
		top = database.ExtractHierarchyFromGroupName("NET.general")
	}
	exec(`INSERT INTO hierarchies (name, description, group_count) VALUES (?, '', 99) ON CONFLICT(name) DO UPDATE SET group_count = 99`, top)
	// a pending history trim of an article expire-news already deleted from the variant
	gdb, err := db.GetGroupDB("NET.general")
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS expire_history_pending (group_id INTEGER NOT NULL, article_num INTEGER NOT NULL, message_id TEXT NOT NULL, trim_at INTEGER NOT NULL, PRIMARY KEY (message_id, group_id))`,
		fmt.Sprintf(`INSERT INTO expire_history_pending (group_id, article_num, message_id, trim_at) VALUES (%d, 7, '<gone@cm>', 0)`, vid),
	} {
		if _, err := gdb.DB.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := db.ForceCloseGroupDB(gdb); err != nil {
		t.Fatalf("ForceCloseGroupDB: %v", err)
	}

	sets, err := planCaseMerge(db, f.dir, caseMergeMatcher("net.general"))
	if err != nil || len(sets) != 1 {
		t.Fatalf("plan %+v: %v", sets, err)
	}
	h := &cmFakeHistory{}
	m := &caseMerger{db: db, dataDir: f.dir, hist: h}
	if tot := m.run(context.Background(), sets); tot.Merged != 1 || tot.Failed != 0 || tot.Interrupted {
		t.Fatalf("merge totals %+v, want 1 merged", tot)
	}

	arts := cmArticles(t, db, "net.general")
	bNum, cNum, dNum := arts["<b@cm>"].num, arts["<c@cm>"].num, arts["<d@cm>"].num
	nums := func(q string, args ...any) []string {
		t.Helper()
		rows, err := mainDB.Query(q, args...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatalf("scan: %v", err)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		return out
	}
	if got, want := nums(`SELECT newsgroup_id || ':' || article_num FROM spam ORDER BY 1`), []string{fmt.Sprintf("%d:%d", tid, cNum)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("spam rows %v, want %v (c remapped, number 99 dropped)", got, want)
	}
	if got, want := nums(`SELECT user_id || ':' || newsgroup_id || ':' || article_num FROM user_spam_flags ORDER BY 1`),
		[]string{fmt.Sprintf("101:%d:%d", tid, cNum), fmt.Sprintf("102:%d:%d", tid, dNum)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("user_spam_flags %v, want %v", got, want)
	}
	if got, want := nums(`SELECT user_id || ':' || newsgroup_id FROM user_favorite_groups ORDER BY 1`),
		[]string{fmt.Sprintf("101:%d", tid), fmt.Sprintf("102:%d", tid)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("user_favorite_groups %v, want %v", got, want)
	}
	if got, want := nums(`SELECT newsgroup_id FROM post_queue WHERE message_id = '<pq@cm>'`), []string{fmt.Sprint(tid)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("post_queue %v, want %v", got, want)
	}
	if got, want := nums(`SELECT s.name || ':' || g.newsgroup_name FROM section_groups g JOIN sections s ON s.id = g.section_id ORDER BY 1`),
		[]string{"cms1:net.general", "cms2:net.general"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("section_groups %v, want %v", got, want)
	}
	var count, real int64
	if err := mainDB.QueryRow(`SELECT group_count FROM hierarchies WHERE name = ?`, top).Scan(&count); err != nil {
		t.Fatalf("hierarchies %s: %v", top, err)
	}
	if err := mainDB.QueryRow(`SELECT COUNT(*) FROM newsgroups WHERE hierarchy = ? AND active = 1`, top).Scan(&real); err != nil {
		t.Fatalf("count %s: %v", top, err)
	}
	if count != real {
		t.Fatalf("hierarchies %s group_count = %d, want the recount %d", top, count, real)
	}
	var spam int
	tgdb, err := db.GetGroupDB("net.general")
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	err = tgdb.DB.QueryRow(`SELECT spam FROM articles WHERE article_num = ?`, dNum).Scan(&spam)
	tgdb.Return()
	if err != nil || spam != 2 {
		t.Fatalf("spam counter of <d@cm> in net.general = %d (%v), want 2", spam, err)
	}

	wantAdds := []string{fmt.Sprintf("<b@cm> %d:%d", tid, bNum), fmt.Sprintf("<c@cm> %d:%d", tid, cNum), fmt.Sprintf("<d@cm> %d:%d", tid, dNum)}
	wantRemoves := []string{fmt.Sprintf("<b@cm> %d:1", vid), fmt.Sprintf("<c@cm> %d:2", vid), fmt.Sprintf("<d@cm> %d:3", vid), fmt.Sprintf("<gone@cm> %d:7", vid)}
	if !reflect.DeepEqual(h.adds, wantAdds) || !reflect.DeepEqual(h.removes, wantRemoves) {
		t.Fatalf("history adds %v removes %v, want %v and %v", h.adds, h.removes, wantAdds, wantRemoves)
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

	if code := runCaseMergeMode(db, f.dir, "$all", false); code != 0 {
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
	if code := runCaseMergeMode(db, f.dir, "$all", false); code != 0 {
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

	if code := runCaseMergeMode(db, dir, "$all", false); code != 1 {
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

	if code := runCaseMergeMode(f.db, f.dir, "net.general", false); code != 0 {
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
