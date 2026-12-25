package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
	_ "github.com/mattn/go-sqlite3"
)

// testWait is the hang guard of this package's tests: it only stops a hung test, a passing test
// never waits on it. Override with PUGLEAF_TEST_DEADLINE (a Go duration, e.g. 120s); default 60 s.
// Plan test-timing-hardening D3.
var testWait = testWaitFromEnv(60 * time.Second)

func testWaitFromEnv(def time.Duration) time.Duration {
	if v := os.Getenv("PUGLEAF_TEST_DEADLINE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}

// toolsTestGroupDB creates a minimal group database with articles 1..5
func toolsTestGroupDB(t *testing.T) *database.GroupDB {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "group.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{
		`CREATE TABLE articles (article_num INTEGER PRIMARY KEY, message_id TEXT NOT NULL UNIQUE, date_sent DATETIME)`,
		`CREATE TABLE threads (id INTEGER PRIMARY KEY AUTOINCREMENT, root_article INTEGER, parent_article INTEGER, child_article INTEGER)`,
		`INSERT INTO articles VALUES (1, '<1@test>', '2000-01-01 00:00:00')`,
		`INSERT INTO articles VALUES (2, '<2@test>', NULL)`,
		`INSERT INTO articles VALUES (3, '<3@test>', 'garbage')`,
		`INSERT INTO articles VALUES (4, '<4@test>', '2000-01-02 00:00:00')`,
		`INSERT INTO articles VALUES (5, '<5@test>', '2999-01-01 00:00:00')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return &database.GroupDB{Newsgroup: "test.group", DB: db}
}

func TestToolsTestGetArticleBatchNullDate(t *testing.T) {
	g := toolsTestGroupDB(t)
	got, err := getArticleBatch(g, 0, 10, false)
	if err != nil {
		t.Fatalf("getArticleBatch: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("got %d rows, want 5", len(got))
	}
	wantValid := map[int64]bool{1: true, 2: false, 3: false, 4: true, 5: true}
	for _, c := range got {
		if c.DateSent.Valid != wantValid[c.Num] {
			t.Errorf("article %d: Valid=%t, want %t", c.Num, c.DateSent.Valid, wantValid[c.Num])
		}
	}
	if y := got[0].DateSent.Time.Year(); y != 2000 {
		t.Errorf("article 1 year = %d", y)
	}

	// keyset paging
	got, err = getArticleBatch(g, 3, 1, false)
	if err != nil || len(got) != 1 || got[0].Num != 4 {
		t.Fatalf("paging: %v %v", got, err)
	}
}

func TestToolsTestToNullTime(t *testing.T) {
	now := time.Now()
	cases := []struct {
		in    interface{}
		valid bool
	}{
		{nil, false},
		{"", false},
		{"not a date", false},
		{now, true},
		{time.Time{}, false},
		{"2024-05-06 07:08:09", true},
		{[]byte("2024-05-06T07:08:09Z"), true},
		{int64(1700000000), true},
	}
	for _, c := range cases {
		if got := toNullTime(c.in); got.Valid != c.valid {
			t.Errorf("toNullTime(%#v).Valid = %t, want %t", c.in, got.Valid, c.valid)
		}
	}
}

// toolsTestModes are the history index formats the trim and prune tests run against
var toolsTestModes = []struct {
	name string
	v3   bool
}{{"v2", false}, {"v3", true}}

// toolsTestHistory opens an enabled history index in a temp dir: the v2 files, or a new v3
// index (as with -history-init); closed via t.Cleanup.
func toolsTestHistory(t *testing.T, v3 bool) *history.History {
	t.Helper()
	old := history.ENABLE_HISTORY
	history.ENABLE_HISTORY = true
	t.Cleanup(func() { history.ENABLE_HISTORY = old })
	cfg := history.DefaultConfig()
	cfg.HistoryDir = t.TempDir()
	cfg.BatchTimeout = 50
	cfg.MaxConnections = 4
	if v3 {
		cfg.AllowInit = true
	} else {
		cfg.Format = history.HistoryFormatV2
	}
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Errorf("history close: %v", err)
		}
	})
	if h.IsV3() != v3 {
		t.Fatalf("history IsV3 = %v, want %v", h.IsV3(), v3)
	}
	return h
}

// TestToolsTestDeleteArticlesTrimHistory runs the -trim-history path against a v2 and a v3 index.
func TestToolsTestDeleteArticlesTrimHistory(t *testing.T) {
	for _, m := range toolsTestModes {
		t.Run(m.name, func(t *testing.T) { toolsTestDeleteArticlesTrimHistory(t, m.v3) })
	}
}

func toolsTestDeleteArticlesTrimHistory(t *testing.T, v3 bool) {
	g := toolsTestGroupDB(t)
	h := toolsTestHistory(t, v3)

	const groupID, otherGroupID = 7, 9
	for i, mid := range []string{"<1@test>", "<2@test>", "<3@test>", "<4@test>", "<5@test>"} {
		h.AddArticleAt(mid, groupID, int64(i+1)) // article numbers 1..5 of toolsTestGroupDB
	}
	h.AddArticleAt("<1@test>", otherGroupID, 42) // crossposted
	toolsTestWaitPending(t, h)

	// without trim: history is kept
	if _, err := deleteArticles(g, []int64{4}, 0, new(replySpan)); err != nil {
		t.Fatalf("deleteArticles (keep): %v", err)
	}
	// Trim on a later pass. A pass before the deadline must leave the IDs alone.
	if _, err := deleteArticles(g, []int64{1, 2}, groupID, new(replySpan)); err != nil {
		t.Fatalf("deleteArticles (trim): %v", err)
	}
	var trimAt int64
	if err := g.DB.QueryRow("SELECT MIN(trim_at) FROM expire_history_pending").Scan(&trimAt); err != nil {
		t.Fatal(err)
	}
	deadline := time.Unix(0, trimAt)
	if err := trimDueHistory(g, h, deadline.Add(-time.Nanosecond), nil); err != nil {
		t.Fatal(err)
	}
	if exists, err := h.Exists("<2@test>"); err != nil || !exists {
		t.Fatalf("history before deadline: exists=%v, err=%v", exists, err)
	}
	if err := trimDueHistory(g, h, deadline, nil); err != nil {
		t.Fatal(err)
	}

	var left int
	if err := g.DB.QueryRow("SELECT COUNT(*) FROM articles").Scan(&left); err != nil || left != 2 {
		t.Fatalf("articles left = %d (%v), want 2", left, err)
	}

	check := func(mid string, want []int64) {
		t.Helper()
		got, err := h.LookupGroups(mid)
		if err != nil {
			t.Fatalf("LookupGroups(%s): %v", mid, err)
		}
		if len(got) != len(want) {
			t.Fatalf("LookupGroups(%s) = %v, want %v", mid, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("LookupGroups(%s) = %v, want %v", mid, got, want)
			}
		}
	}
	check("<1@test>", []int64{otherGroupID})
	check("<2@test>", nil)
	check("<3@test>", []int64{groupID})
	check("<4@test>", []int64{groupID}) // deleted without trim: remembered
}

func toolsTestWaitPending(t *testing.T, h *history.History) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for h.GetStats().Pending != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("history ops not committed in time: %+v", h.GetStats())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestToolsTestDeleteArticlesNoOverviewWarning: a delete batch no longer touches the legacy
// overview table (gone since the unified schema), so nothing about it is logged, and the articles
// and their thread rows are deleted.
func TestToolsTestDeleteArticlesNoOverviewWarning(t *testing.T) {
	g := toolsTestGroupDB(t)
	if _, err := g.DB.Exec(`INSERT INTO threads (root_article, parent_article, child_article) VALUES
		(1, NULL, 1), (1, 1, 2), (4, NULL, 4), (4, 4, 5)`); err != nil {
		t.Fatalf("insert threads: %v", err)
	}

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	_, err := deleteArticles(g, []int64{1, 2, 3}, 0, new(replySpan))
	log.SetOutput(prev)
	if err != nil {
		t.Fatalf("deleteArticles: %v", err)
	}
	if strings.Contains(strings.ToLower(buf.String()), "overview") {
		t.Fatalf("log mentions overview:\n%s", buf.String())
	}

	var left int
	if err := g.DB.QueryRow("SELECT COUNT(*) FROM articles WHERE article_num IN (1, 2, 3)").Scan(&left); err != nil || left != 0 {
		t.Fatalf("deleted articles left = %d (%v), want 0", left, err)
	}
	if err := g.DB.QueryRow("SELECT COUNT(*) FROM articles").Scan(&left); err != nil || left != 2 {
		t.Fatalf("articles left = %d (%v), want 2", left, err)
	}
	if err := g.DB.QueryRow("SELECT COUNT(*) FROM threads WHERE root_article = 1 OR child_article IN (1, 2, 3)").Scan(&left); err != nil || left != 0 {
		t.Fatalf("thread rows of deleted articles left = %d (%v), want 0", left, err)
	}
	if err := g.DB.QueryRow("SELECT COUNT(*) FROM threads").Scan(&left); err != nil || left != 2 {
		t.Fatalf("thread rows left = %d (%v), want 2", left, err)
	}
}

// TestToolsTestDeleteArticlesKeepsSurvivingReplyRows: expiring a reply in the middle of a
// thread removes its own row only; a surviving reply below it keeps its row, so it stays in
// the live thread (plan thread-orphan-followups: intake writes reply rows now).
func TestToolsTestDeleteArticlesKeepsSurvivingReplyRows(t *testing.T) {
	g := toolsTestGroupDB(t)
	// thread 4: root 4, reply 5 to 4 (expires), reply 2 to 5 (survives)
	if _, err := g.DB.Exec(`INSERT INTO threads (root_article, parent_article, child_article) VALUES
		(4, NULL, 4), (4, 4, 5), (4, 5, 2)`); err != nil {
		t.Fatalf("insert threads: %v", err)
	}
	if _, err := deleteArticles(g, []int64{5}, 0, new(replySpan)); err != nil {
		t.Fatalf("deleteArticles: %v", err)
	}
	var left int
	if err := g.DB.QueryRow("SELECT COUNT(*) FROM threads WHERE child_article = 5").Scan(&left); err != nil || left != 0 {
		t.Fatalf("row of the expired reply left = %d (%v), want 0", left, err)
	}
	if err := g.DB.QueryRow("SELECT COUNT(*) FROM threads WHERE child_article = 2 AND root_article = 4").Scan(&left); err != nil || left != 1 {
		t.Fatalf("row of the surviving reply = %d (%v), want 1", left, err)
	}
}

// toolsTestCountersGroup creates newsgroup name in the main database with articles 1..n in its
// group database (created through GetGroupDB, so it has the current schema and article_num_seq).
func toolsTestCountersGroup(t *testing.T, db *database.Database, name string, n int) {
	t.Helper()
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: true, LastArticle: int64(n), MessageCount: int64(n), HighWater: n, LowWater: 1}); err != nil {
		t.Fatalf("InsertNewsgroup %s: %v", name, err)
	}
	g, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", name, err)
	}
	defer g.Return()
	for i := 1; i <= n; i++ {
		if _, err := g.DB.Exec("INSERT INTO articles (article_num, message_id) VALUES (?, ?)", i, fmt.Sprintf("<%d@%s>", i, name)); err != nil {
			t.Fatalf("insert article %d: %v", i, err)
		}
	}
}

// toolsTestDeleteAndCount applies the same committed-batch path as the CLI.
func toolsTestDeleteAndCount(t *testing.T, db *database.Database, name string, nums []int64, wantDeleted int) *models.Newsgroup {
	t.Helper()
	g, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", name, err)
	}
	defer g.Return()
	if deleted, err := expireBatch(db, g, name, nums, 0, new(replySpan)); deleted != wantDeleted || err != nil {
		t.Fatalf("expireBatch: deleted=%d err=%v, want %d", deleted, err, wantDeleted)
	}
	ng, err := db.MainDBGetNewsgroup(name)
	if err != nil {
		t.Fatalf("MainDBGetNewsgroup %s: %v", name, err)
	}
	return ng
}

func TestToolsTestUpdateNewsgroupCountersWatermarks(t *testing.T) {
	db := adfOptExpireDB(t)
	const some = "tools.test.counters.some"
	toolsTestCountersGroup(t, db, some, 6)

	// A duplicate number and a missing number contribute no additional delta.
	ng := toolsTestDeleteAndCount(t, db, some, []int64{1, 2, 2, 6, 99}, 3)
	if ng.MessageCount != 3 || ng.LastArticle != 6 || ng.HighWater != 6 || ng.LowWater != 3 {
		t.Fatalf("survivors: message_count %d, last_article %d, high_water %d, low_water %d; want 3, 6, 6, 3",
			ng.MessageCount, ng.LastArticle, ng.HighWater, ng.LowWater)
	}
	ng = toolsTestDeleteAndCount(t, db, some, []int64{1, 2, 6}, 0)
	if ng.MessageCount != 3 || ng.LowWater != 3 {
		t.Fatalf("retry changed counters: %+v", ng)
	}

	const empty = "tools.test.counters.empty"
	toolsTestCountersGroup(t, db, empty, 4)
	ng = toolsTestDeleteAndCount(t, db, empty, []int64{1, 2, 3, 4}, 4)
	if ng.MessageCount != 0 || ng.LastArticle != 4 || ng.HighWater != 4 || ng.LowWater != 5 {
		t.Fatalf("emptied: message_count %d, last_article %d, high_water %d, low_water %d; want 0, 4, 4, 5",
			ng.MessageCount, ng.LastArticle, ng.HighWater, ng.LowWater)
	}

	// Model a count delta already applied by another writer while the group
	// snapshot still has an older value. Also verify the low mark only rises.
	const ahead = "tools.test.counters.ahead"
	toolsTestCountersGroup(t, db, ahead, 4)
	if _, err := database.RetryableExec(db.GetMainDB(),
		`UPDATE newsgroups SET message_count = message_count + 1, last_article = 6, high_water = 6, low_water = 3 WHERE name = ?`, ahead); err != nil {
		t.Fatal(err)
	}
	ng = toolsTestDeleteAndCount(t, db, ahead, []int64{4}, 1)
	if ng.MessageCount != 4 || ng.LastArticle != 6 || ng.HighWater != 6 || ng.LowWater != 3 {
		t.Fatalf("ahead: message_count %d, last_article %d, high_water %d, low_water %d; want 4, 6, 6, 3",
			ng.MessageCount, ng.LastArticle, ng.HighWater, ng.LowWater)
	}
}

func TestExpiryRaisesUnpublishedHighWaterFromSequence(t *testing.T) {
	db := adfOptExpireDB(t)
	const name = "tools.test.counters.unpublished"
	toolsTestCountersGroup(t, db, name, 1)
	groupDB, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatal(err)
	}
	defer groupDB.Return()

	// Simulate a writer that committed article 2 but has yet to look up its
	// assigned number or publish its catalog delta.
	if _, err := groupDB.DB.Exec("INSERT INTO articles (article_num, message_id) VALUES (2, '<late@test>')"); err != nil {
		t.Fatal(err)
	}
	ng := toolsTestDeleteAndCount(t, db, name, []int64{1, 2}, 2)
	if ng.LastArticle != 2 || ng.HighWater != 2 || ng.LowWater != 3 {
		t.Fatalf("watermarks after expiry beat the writer: last=%d high=%d low=%d, want 2, 2, 3",
			ng.LastArticle, ng.HighWater, ng.LowWater)
	}
	if _, err := db.GetMainDB().Exec("UPDATE newsgroups SET message_count = message_count + 1 WHERE name = ?", name); err != nil {
		t.Fatal(err)
	}
	ng, err = db.MainDBGetNewsgroup(name)
	if err != nil || ng.MessageCount != 0 {
		t.Fatalf("catalog after the writer finished: %+v, %v", ng, err)
	}
}

func TestExpiryAccountsForCommittedBatchBeforeLaterFailure(t *testing.T) {
	db := adfOptExpireDB(t)
	const name = "tools.test.counters.partial"
	toolsTestCountersGroup(t, db, name, 3)
	groupDB, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatal(err)
	}
	defer groupDB.Return()
	if _, err := groupDB.DB.Exec(`
		UPDATE articles SET date_sent = '2001-01-01 00:00:00';
		CREATE TRIGGER fail_second_expiry BEFORE DELETE ON articles
		WHEN OLD.article_num = 2 BEGIN SELECT RAISE(ABORT, 'second batch failed'); END;
	`); err != nil {
		t.Fatal(err)
	}

	deleted, _, err := expireArticlesInGroup(db, name, time.Date(2002, 1, 1, 0, 0, 0, 0, time.UTC), 1, false, false, 0)
	if deleted != 1 || err == nil || !strings.Contains(err.Error(), "second batch failed") {
		t.Fatalf("deleted=%d, err=%v", deleted, err)
	}
	ng, err := db.MainDBGetNewsgroup(name)
	if err != nil || ng.MessageCount != 2 || ng.LowWater != 2 || ng.LastArticle != 3 || ng.HighWater != 3 {
		t.Fatalf("catalog after partial expiry: %+v, %v", ng, err)
	}
}

func TestExpiryMatchesPeerCutoff(t *testing.T) {
	db := adfOptExpireDB(t)
	const name = "tools.test.peer.cutoff"
	toolsTestCountersGroup(t, db, name, 4)
	if err := db.SetConfigValue(config.CFG_KEY_PEERDATEMAXAGE, "168"); err != nil {
		t.Fatal(err)
	}
	groupDB, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatal(err)
	}
	defer groupDB.Return()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-db.PeerDateMaxAge())
	layout := "2006-01-02 15:04:05"
	old := cutoff.Add(-time.Second)
	if _, err := groupDB.DB.Exec(`UPDATE articles SET
		date_sent = CASE article_num WHEN 2 THEN ? WHEN 4 THEN ? ELSE ? END,
		headers_json = CASE article_num WHEN 1 THEN ? WHEN 3 THEN 'Injection-Date: invalid' WHEN 4 THEN ? END`,
		cutoff.Format(layout), now.Format(layout), old.Format(layout),
		"Injection-Date: "+cutoff.Add(time.Second).Format(time.RFC1123Z),
		"Injection-Date: "+old.Format(time.RFC1123Z)); err != nil {
		t.Fatal(err)
	}

	if deleted, _, err := expireArticlesInGroup(db, name, cutoff, 2, true, false, 0); err != nil || deleted != 2 {
		t.Fatalf("legacy dry run: deleted=%d err=%v, want 2 from Date", deleted, err)
	}
	if deleted, _, err := expireArticlesInGroup(db, name, cutoff, 2, false, true, 0); err != nil || deleted != 2 {
		t.Fatalf("peer cutoff: deleted=%d err=%v, want 2", deleted, err)
	}
	got, err := db.NNTPArticleNumbers(groupDB, 1, 4, 4)
	if err != nil || len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("survivors=%v err=%v, want [1 2]", got, err)
	}
}
