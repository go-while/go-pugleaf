package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/models"
)

// author_search_test.go covers the From search of plan archive-author-and-text-search: the SQL
// author key equals common.AuthorKey, the one-pass conversion of a group database, the per-group
// bloom filters and their updater.

// authorFromHeaders are From headers in the shapes found in the archive.
var authorFromHeaders = []string{
	`Stelios Stagakis <Stel@Example.COM>`,
	`"Stagakis, Stelios" <stel@example.com>`,
	`stel@example.com (Stelios Stagakis)`,
	`STEL@EXAMPLE.COM`,
	`  stel@example.com  `,
	`stel...@example.com`,
	`=?UTF-8?Q?St=C3=A9lios?= <stel@example.com>`,
	`=?iso-8859-1?q?J=F6rg?= <JOERG@Example.de>`,
	`Jörg Müller <JÖRG@example.DE>`,
	`<bare@example.org>`,
	`Name <broken@example.org`,
	`Name broken@example.org>`,
	`"a<b" <real@example.net>`,
	`noaddress`,
	``,
	`   `,
	`<>`,
	`Name < spaced@example.net >`,
	`news@host.invalid (News Admin) <other@x.invalid>`,
	`\"quoted\" <q@x.invalid>`,
	// raw 8-bit bytes that are not UTF-8
	"Pawe\xb3 Nowak <Pawel@x.invalid>",      // ISO-8859-2
	"\x93Bob\x94 <bob@x.invalid>",           // CP1252 quotes
	"\"\xb9\xfe\xb6\xfb\" <gb@x.invalid>",   // GB2312
	"\"\xa4\xa4\xa4\xe5\" <big5@x.invalid>", // Big5
	"\"\x93\xfa\x96\x7b\" <sjis@x.invalid>", // Shift_JIS
	"Bob\xa9<bob@x.invalid>",                // right before the '<'
	"Bob <b\xb3b@x.invalid>",                // inside the address
	"b\xb3b@x.invalid\xa0 (Bob)",            // before the space
	"\xb3\xb1\xb6",
}

// TestAuthorKeySQLMatchesGo: SQLite's author_key expression and common.AuthorKey give the same
// key for every From header (NULL in SQL is "" in Go).
func TestAuthorKeySQLMatchesGo(t *testing.T) {
	db := w0DB(t)
	for _, from := range append(authorFromHeaders, "") {
		var sqlKey sql.NullString
		if err := RetryableQueryRowScan(db.GetMainDB(), `SELECT `+common.AuthorKeySQL+` FROM (SELECT ? AS from_header)`, []any{from}, &sqlKey); err != nil {
			t.Fatalf("%q: %v", from, err)
		}
		if goKey := common.AuthorKey(from); sqlKey.String != goKey || (sqlKey.Valid && goKey == "") {
			t.Errorf("From %q: SQL %q (valid %v), Go %q", from, sqlKey.String, sqlKey.Valid, goKey)
		}
	}
	var null sql.NullString
	if err := RetryableQueryRowScan(db.GetMainDB(), `SELECT `+common.AuthorKeySQL+` FROM (SELECT NULL AS from_header)`, nil, &null); err != nil || null.Valid {
		t.Errorf("NULL From: %q valid %v err %v, want NULL", null.String, null.Valid, err)
	}
}

// authorArt is one article of an author test group.
type authorArt struct {
	num  int64
	mid  string
	from string
	refs string
	min  int // minutes after authorBase
	hide bool
}

var authorBase = time.Date(2001, 5, 6, 7, 0, 0, 0, time.UTC)

// authorGroup creates a newsgroup whose group database holds arts (numbers as given), and closes
// the group database again, as the conversion needs.
func authorGroup(t *testing.T, arts []authorArt) string {
	t.Helper()
	db := w0DB(t)
	group := w0Name("author")
	if _, err := RetryableExec(db.GetMainDB(),
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (?, '', 0, 0, 1, ?)",
		group, ExtractHierarchyFromGroupName(group)); err != nil {
		t.Fatal(err)
	}
	authorInsert(t, group, arts)
	return group
}

func authorInsert(t *testing.T, group string, arts []authorArt) {
	t.Helper()
	db := w0DB(t)
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range arts {
		if _, err := db.InsertOverview(gdb, &models.Overview{
			ArticleNum: a.num, Subject: "subject " + a.mid, FromHeader: a.from,
			DateSent: authorBase.Add(time.Duration(a.min) * time.Minute), DateString: "x",
			MessageID: a.mid, References: a.refs, Downloaded: 1,
		}); err != nil {
			t.Fatalf("insert %s: %v", a.mid, err)
		}
		if a.hide {
			if _, err := RetryableExec(gdb.DB, `UPDATE articles SET hide = 1 WHERE message_id = ?`, a.mid); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.ForceCloseGroupDB(gdb); err != nil {
		t.Fatal(err)
	}
}

// authorGroupFile opens the group database file on a connection of its own.
func authorGroupFile(t *testing.T, group string) *sql.DB {
	t.Helper()
	sdb, err := openAuthorConvertDB(GroupDBFile(w0DB(t).GetDataDir(), group), "mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sdb.Close() })
	return sdb
}

// TestConvertGroupForAuthorSearch: the conversion renumbers by date, keeps every article and
// column, rebuilds the threads, adds author_key, keeps the number sequence and returns the keys;
// a second run only reads the keys.
func TestConvertGroupForAuthorSearch(t *testing.T) {
	db := w0DB(t)
	ctx := context.Background()
	arts := []authorArt{
		{num: 3, mid: "<c@x>", from: "Carol <Carol@Example.org>", min: 1},
		{num: 7, mid: "<a@x>", from: "alice@example.org (Alice)", min: 30, refs: "<c@x>"},
		{num: 9, mid: "<b@x>", from: "Bob <bob@example.org>", min: 10, hide: true},
		{num: 20, mid: "<d@x>", from: "Alice <ALICE@example.org>", min: 20, refs: "<c@x> <a@x>"},
	}
	group := authorGroup(t, arts)
	// expire-news left a range that the renumbering changes
	if _, err := RetryableExec(db.GetMainDB(), `UPDATE newsgroups SET low_water = 901, high_water = 999, last_article = 999, message_count = 7 WHERE name = ?`, group); err != nil {
		t.Fatal(err)
	}
	// a file of another conversion of the same group (the pre-fix fixed name) must stay untouched
	other := filepath.Join(db.GetDataDir(), "db.new", MD5Hash(group), SanitizeGroupName(group)+".db")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("other worker"), 0o644); err != nil {
		t.Fatal(err)
	}
	// shared with another service account: the converted file keeps the mode
	if err := os.Chmod(GroupDBFile(db.GetDataDir(), group), 0o640); err != nil {
		t.Fatal(err)
	}

	dry, err := db.ConvertGroupForAuthorSearch(ctx, group, true)
	if err != nil || dry.Status != "dry-run" || dry.Articles != 4 || dry.DistinctKeys != 3 {
		t.Fatalf("dry run: %+v, %v; want 4 articles, 3 keys", dry, err)
	}
	pre := authorGroupFile(t, group)
	has, err := HasAuthorKey(ctx, pre)
	if err != nil || has {
		t.Fatalf("after the dry run: author_key %v, %v", has, err)
	}
	pre.Close() // the conversion needs the file to itself

	res, err := db.ConvertGroupForAuthorSearch(ctx, group, false)
	if err != nil || res.Status != "converted" {
		t.Fatalf("convert: %+v, %v", res, err)
	}
	sort.Strings(res.Keys)
	if want := []string{"alice@example.org", "bob@example.org", "carol@example.org"}; !reflect.DeepEqual(res.Keys, want) {
		t.Errorf("keys %v, want %v", res.Keys, want)
	}
	if res.HighWater != 20 {
		t.Errorf("high water %d, want 20 (the old highest number)", res.HighWater)
	}
	if fi, err := os.Stat(GroupDBFile(db.GetDataDir(), group)); err != nil {
		t.Error(err)
	} else if fi.Mode().Perm() != 0o640 {
		t.Errorf("converted file mode %v, want 0640 like the old file", fi.Mode().Perm())
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "other worker" {
		t.Errorf("the other conversion's file was changed: %q, %v", b, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(other), "*.*.db*")); len(left) != 0 {
		t.Errorf("new files left behind: %v", left)
	}
	var cnt, low, high, last int64
	if err := RetryableQueryRowScan(db.GetMainDB(), `SELECT message_count, low_water, high_water, last_article FROM newsgroups WHERE name = ?`, []any{group}, &cnt, &low, &high, &last); err != nil {
		t.Fatal(err)
	}
	if cnt != 4 || low != 1 || high != 4 || last != 4 {
		t.Errorf("newsgroups after the conversion: count %d low %d high %d last %d, want 4 1 4 4", cnt, low, high, last)
	}

	f := authorGroupFile(t, group)
	rows, err := f.Query(`SELECT article_num, message_id, author_key, hide FROM articles ORDER BY article_num`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var num int64
		var mid, key string
		var hide int
		if err := rows.Scan(&num, &mid, &key, &hide); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %s %d", num, mid, key, hide))
	}
	rows.Close()
	want := []string{"1 <c@x> carol@example.org 0", "2 <b@x> bob@example.org 1", "3 <d@x> alice@example.org 0", "4 <a@x> alice@example.org 0"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("articles after the conversion:\n got %v\nwant %v", got, want)
	}
	var seq, roots, threads int64
	if err := f.QueryRow(`SELECT last_num FROM article_num_seq WHERE id = 1`).Scan(&seq); err != nil || seq != 20 {
		t.Errorf("article_num_seq %d (%v), want 20", seq, err)
	}
	if err := f.QueryRow(`SELECT COUNT(*) FROM thread_cache`).Scan(&roots); err != nil || roots != 2 {
		t.Errorf("thread_cache rows %d (%v), want 2 (<c@x>'s thread and <b@x>)", roots, err)
	}
	if err := f.QueryRow(`SELECT COUNT(*) FROM threads WHERE root_article = 1`).Scan(&threads); err != nil || threads != 3 {
		t.Errorf("threads rows of root 1: %d (%v), want 3", threads, err)
	}
	var idx int
	if err := f.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name IN ('idx_articles_author', 'idx_articles_date_sent', 'idx_articles_hide_date')`).Scan(&idx); err != nil || idx != 3 {
		t.Errorf("indexes after the conversion: %d (%v), want 3", idx, err)
	}

	hits, err := db.SearchAuthorInGroup(group, "alice@example.org", 10)
	if err != nil || len(hits) != 2 || hits[0].MessageID != "<a@x>" || hits[1].MessageID != "<d@x>" {
		t.Errorf("search alice: %+v, %v; want <a@x> then <d@x>", hits, err)
	}
	if hits, err := db.SearchAuthorInGroup(group, "bob@example.org", 10); err != nil || len(hits) != 0 {
		t.Errorf("search bob (hidden): %+v, %v; want none", hits, err)
	}

	again, err := db.ConvertGroupForAuthorSearch(ctx, group, false)
	sort.Strings(again.Keys)
	if err != nil || again.Status != "already" || !reflect.DeepEqual(again.Keys, res.Keys) || again.HighWater != 20 {
		t.Errorf("second run: %+v, %v; want already with the same keys", again, err)
	}
}

// TestConvertRefusesPendingHistoryTrims: a group with pending history trims of expire-news
// (keyed by article number) is refused before any change, also by the dry run.
func TestConvertRefusesPendingHistoryTrims(t *testing.T) {
	db := w0DB(t)
	ctx := context.Background()
	group := authorGroup(t, []authorArt{{num: 2, mid: "<p1@x>", from: "p@x.invalid", min: 2}, {num: 1, mid: "<p2@x>", from: "p@x.invalid", min: 3}})
	f, err := openAuthorConvertDB(GroupDBFile(db.GetDataDir(), group), "mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Exec(`CREATE TABLE expire_history_pending (group_id INTEGER NOT NULL, article_num INTEGER NOT NULL, message_id TEXT NOT NULL, trim_at INTEGER NOT NULL, PRIMARY KEY (message_id, group_id));
		INSERT INTO expire_history_pending VALUES (1, 2, '<gone@x>', 0)`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	for _, dry := range []bool{true, false} {
		if _, err := db.ConvertGroupForAuthorSearch(ctx, group, dry); err == nil {
			t.Errorf("dry run %v: converted a group with pending history trims", dry)
		}
	}
	f = authorGroupFile(t, group)
	var first string
	if err := f.QueryRow(`SELECT message_id FROM articles WHERE article_num = 1`).Scan(&first); err != nil || first != "<p2@x>" {
		t.Errorf("article 1 is %q (%v), want <p2@x> (not renumbered)", first, err)
	}
}

// TestConvertGroupForAuthorSearchBusy: a group database another connection holds is left as
// it was.
func TestConvertGroupForAuthorSearchBusy(t *testing.T) {
	db := w0DB(t)
	group := authorGroup(t, []authorArt{{num: 1, mid: "<busy@x>", from: "x@y.invalid", min: 1}})
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ConvertGroupForAuthorSearch(context.Background(), group, false); err == nil {
		t.Error("converted a group database that is open elsewhere")
	}
	if has, err := HasAuthorKey(context.Background(), gdb.DB); err != nil || has {
		t.Errorf("author_key %v, %v; want the file unchanged", has, err)
	}
	if err := db.ForceCloseGroupDB(gdb); err != nil {
		t.Fatal(err)
	}
}

// TestAuthorBloom: no false negatives, the file round trip, high-water marks only grow.
func TestAuthorBloom(t *testing.T) {
	b := NewAuthorBloom()
	var keys []string
	for i := 0; i < 2000; i++ {
		keys = append(keys, fmt.Sprintf("user%d@example.org", i))
	}
	for g := 0; g < 50; g++ {
		b.SetGroup(fmt.Sprintf("g.%02d", g), int64(g), keys[g*40:(g+1)*40], DefaultAuthorBloomBitsPerKey)
	}
	b.AddKeys("g.new", []string{"late@example.org"}, 5)
	path := filepath.Join(t.TempDir(), "cfg", AuthorBloomFileName)
	if err := b.Save(path); err != nil {
		t.Fatal(err)
	}
	if b.Dirty() {
		t.Error("dirty after Save")
	}
	l, err := LoadAuthorBloom(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, set := range []*AuthorBloom{b, l} {
		for i, k := range keys {
			want := fmt.Sprintf("g.%02d", i/40)
			c := set.Candidates(k)
			if i := sort.SearchStrings(c, want); i == len(c) || c[i] != want {
				t.Fatalf("false negative: %s not a candidate for %s (%v)", want, k, c)
			}
		}
		if c := set.Candidates("nobody@example.org"); len(c) != 0 {
			t.Errorf("absent key has candidates %v", c)
		}
		if c := set.Candidates("late@example.org"); len(c) != 1 || c[0] != "g.new" {
			t.Errorf("late@ candidates %v, want [g.new]", c)
		}
	}
	l.AddKeys("g.07", nil, 3)
	if hw, ok := l.HighWater("g.07"); !ok || hw != 7 {
		t.Errorf("high water %d %v after a lower AddKeys, want 7", hw, ok)
	}
	if l.Len() != 51 || l.Bytes() != b.Bytes() {
		t.Errorf("loaded %d groups / %d bytes, saved %d / %d", l.Len(), l.Bytes(), b.Len(), b.Bytes())
	}
	if _, err := LoadAuthorBloom(filepath.Join(t.TempDir(), "none")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: %v, want ErrNotExist", err)
	}
}

// TestUpdateAuthorBloom: the updater adds the authors of articles above the mark, for a group
// with a filter and for one without, and raises the marks.
func TestUpdateAuthorBloom(t *testing.T) {
	db := w0DB(t)
	ctx := context.Background()
	group := authorGroup(t, []authorArt{{num: 1, mid: "<u1@x>", from: "old@example.org", min: 1}})
	res, err := db.ConvertGroupForAuthorSearch(ctx, group, false)
	if err != nil {
		t.Fatal(err)
	}
	b := NewAuthorBloom()
	b.SetGroup(group, res.HighWater, res.Keys, DefaultAuthorBloomBitsPerKey)
	authorInsert(t, group, []authorArt{{mid: "<u2@x>", from: "New <New@Example.org>", min: 2}})
	// a converted group without a filter gets one; an unconverted group (no author_key) none
	conv := authorGroup(t, []authorArt{{num: 4, mid: "<u3@x>", from: "conv@example.org", min: 3}})
	if _, err := db.ConvertGroupForAuthorSearch(ctx, conv, false); err != nil {
		t.Fatal(err)
	}
	plain := authorGroup(t, []authorArt{{num: 5, mid: "<u4@x>", from: "plain@example.org", min: 4}})
	if _, err := RetryableExec(db.GetMainDB(), `UPDATE newsgroups SET high_water = CASE name WHEN ? THEN 2 ELSE 5 END WHERE name IN (?, ?, ?)`, group, group, conv, plain); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.UpdateAuthorBloom(b, nil); err != nil {
		t.Fatal(err)
	}
	if c := b.Candidates("new@example.org"); len(c) != 1 || c[0] != group {
		t.Errorf("new@ candidates %v, want [%s]", c, group)
	}
	if c := b.Candidates("conv@example.org"); len(c) != 1 || c[0] != conv {
		t.Errorf("conv@ candidates %v, want [%s]", c, conv)
	}
	if c := b.Candidates("plain@example.org"); len(c) != 0 {
		t.Errorf("plain@ candidates %v: a group without author_key was added", c)
	}
	if _, ok := b.HighWater(plain); ok {
		t.Errorf("%s (no author_key) got a filter", plain)
	}
	if hw, _ := b.HighWater(group); hw != 2 {
		t.Errorf("high water of %s: %d, want 2", group, hw)
	}
	if hw, _ := b.HighWater(conv); hw != 5 {
		t.Errorf("high water of %s: %d, want 5", conv, hw)
	}
	// the search finds the new article through the column the conversion added
	if hits, err := db.SearchAuthorInGroup(group, "new@example.org", 10); err != nil || len(hits) != 1 {
		t.Errorf("search new@: %+v, %v", hits, err)
	}
}

// TestNewGroupDBGetsAuthorKey: with the bloom file present, a newly created group database gets
// author_key; without it, it does not.
func TestNewGroupDBGetsAuthorKey(t *testing.T) {
	db := w0DB(t)
	ctx := context.Background()
	check := func(want bool) {
		t.Helper()
		group := w0Name("authornew")
		gdb, err := db.GetGroupDB(group)
		if err != nil {
			t.Fatal(err)
		}
		has, err := HasAuthorKey(ctx, gdb.DB)
		if err != nil || has != want {
			t.Errorf("new group database: author_key %v (%v), want %v", has, err, want)
		}
		if err := db.ForceCloseGroupDB(gdb); err != nil {
			t.Fatal(err)
		}
	}
	check(false)
	path := AuthorBloomPath(db.GetDataDir())
	if err := NewAuthorBloom().Save(path); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	check(true)
}

// authorSearchGroup creates a group with author_key whose articles of poster@example.org carry
// the given date_sent values (stored as given), hidden every 7th, spam one, plus articles of
// another author, and returns it with its group database (returned at cleanup).
func authorSearchGroup(t *testing.T, dates []any) (string, *GroupDB) {
	t.Helper()
	db := w0DB(t)
	var arts []authorArt
	for i := range dates {
		arts = append(arts, authorArt{mid: fmt.Sprintf("<p%02d@x>", i), from: "Poster <poster@example.org>", hide: i%7 == 3})
	}
	for i := range 5 {
		arts = append(arts, authorArt{mid: fmt.Sprintf("<o%02d@x>", i), from: "other@example.org", min: i})
	}
	group := authorGroup(t, arts)
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gdb.Return)
	if err := AddAuthorKey(context.Background(), gdb.DB); err != nil {
		t.Fatal(err)
	}
	for i, d := range dates {
		if _, err := RetryableExec(gdb.DB, `UPDATE articles SET date_sent = ? WHERE message_id = ?`, d, fmt.Sprintf("<p%02d@x>", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := RetryableExec(gdb.DB, `UPDATE articles SET spam = 1 WHERE message_id = '<p05@x>'`); err != nil {
		t.Fatal(err)
	}
	return group, gdb
}

// TestSearchAuthorQueryPlans: without ANALYZE stats the From search reads the author index, never
// idx_articles_spam_hide (a scan of the whole table); the floor query takes its order from the
// index (no temp B-tree), and the page query sorts only an index range.
func TestSearchAuthorQueryPlans(t *testing.T) {
	_, gdb := authorSearchGroup(t, []any{"2001-05-06 07:00:00", "2001-05-06 08:00:00+02:00"})
	floor := w2DBPerfPlan(t, gdb.DB, query_searchAuthorFloor, "poster@example.org", 50)
	if !strings.Contains(floor, "USING INDEX idx_articles_author (author_key=?)") || strings.Contains(floor, "TEMP B-TREE") {
		t.Errorf("floor query plan %q: want idx_articles_author (author_key=?) and no temp B-tree", floor)
	}
	since := w2DBPerfPlan(t, gdb.DB, query_searchAuthorSince, "poster@example.org", "2001-05-03", 51)
	if !strings.Contains(since, "USING INDEX idx_articles_author (author_key=? AND date_sent>?)") {
		t.Errorf("page query plan %q: want the range idx_articles_author (author_key=? AND date_sent>?)", since)
	}
	all := w2DBPerfPlan(t, gdb.DB, query_searchAuthor, "poster@example.org", 51)
	if !strings.Contains(all, "USING INDEX idx_articles_author (author_key=?)") {
		t.Errorf("short author query plan %q: want idx_articles_author (author_key=?)", all)
	}
}

// TestSearchAuthorMixedDateFormats: dates stored with offsets up to 14 hours (stored order is not
// date order), equal instants in both formats, hidden, spam and undated articles: every limit
// gives the first articles of the full sort by normalized date, then message_id.
func TestSearchAuthorMixedDateFormats(t *testing.T) {
	var dates []any
	for i := range 60 {
		at := authorBase.Add(time.Duration(i/2) * 7 * time.Hour) // pairs share an instant
		switch i % 4 {
		case 0:
			dates = append(dates, at.Format("2006-01-02 15:04:05"))
		case 1:
			dates = append(dates, at.In(time.FixedZone("", 14*3600)).Format("2006-01-02 15:04:05-07:00"))
		case 2:
			dates = append(dates, at.In(time.FixedZone("", -14*3600-59*60)).Format("2006-01-02 15:04:05-07:00"))
		case 3:
			dates = append(dates, at.Format("2006-01-02 15:04:05.000")+"+00:00")
		}
	}
	// undated: <p10@x> hidden, <p12@x> (SQL NULL), <p20@x> and <p30@x> visible
	dates[10], dates[12], dates[20], dates[30] = nil, nil, "garbage", "2001-05-06 25:00:00"
	group, gdb := authorSearchGroup(t, dates)

	rows, err := gdb.DB.Query(`SELECT message_id FROM articles WHERE author_key = 'poster@example.org' AND hide = 0 AND spam = 0
		ORDER BY COALESCE(datetime(date_sent), '') DESC, message_id`)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for rows.Next() {
		var mid string
		if err := rows.Scan(&mid); err != nil {
			t.Fatal(err)
		}
		want = append(want, mid)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if len(want) != 60-9-1 {
		t.Fatalf("%d visible articles, want 50", len(want))
	}
	for limit := 1; limit <= len(want)+2; limit++ {
		hits, err := w0DB(t).SearchAuthorInGroup(group, "poster@example.org", limit)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, h := range hits {
			got = append(got, h.MessageID)
		}
		if exp := want[:min(limit, len(want))]; !reflect.DeepEqual(got, exp) {
			t.Fatalf("limit %d:\n got %v\nwant %v", limit, got, exp)
		}
	}
}

// TestAuthorConvertPageSize: a group database under ConvertPageSizeMinMB keeps its page size in
// the converted copy (as -convert-pagesize does); larger ones, and every one with no minimum,
// get the configured page size.
func TestAuthorConvertPageSize(t *testing.T) {
	db := w0DB(t)
	savedPS, savedMin := db.dbconfig.PageSize, db.dbconfig.ConvertPageSizeMinMB
	t.Cleanup(func() { db.dbconfig.PageSize, db.dbconfig.ConvertPageSizeMinMB = savedPS, savedMin })
	db.dbconfig.PageSize = 65536
	db.dbconfig.ConvertPageSizeMinMB = 64
	dir := t.TempDir()
	header := func(name string, ps uint16, size int64) string {
		p := filepath.Join(dir, name)
		hdr := make([]byte, 100)
		copy(hdr, "SQLite format 3\x00")
		hdr[16], hdr[17] = byte(ps>>8), byte(ps)
		if err := os.WriteFile(p, hdr, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(p, size); err != nil { // sparse
			t.Fatal(err)
		}
		return p
	}
	small := header("small.db", 4096, 1<<20)
	large := header("large.db", 4096, 64<<20)
	junk := filepath.Join(dir, "junk.db")
	if err := os.WriteFile(junk, []byte("not sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path   string
		minMB  int
		expect int
	}{
		{small, 64, 4096},
		{large, 64, 65536},
		{junk, 64, 65536},
		{small, 0, 65536},
	} {
		db.dbconfig.ConvertPageSizeMinMB = tc.minMB
		if got := db.authorConvertPageSize(tc.path); got != tc.expect {
			t.Errorf("%s with min %d MiB: page size %d, want %d", filepath.Base(tc.path), tc.minMB, got, tc.expect)
		}
	}
}
