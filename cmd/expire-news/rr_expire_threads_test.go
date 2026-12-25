package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// rr4Thread creates newsgroup name with one thread: article 1 (old), 2 answers 1, 3 answers 2.
func rr4Thread(t *testing.T, db *database.Database, name string) *database.GroupDB {
	t.Helper()
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: true}); err != nil {
		t.Fatalf("InsertNewsgroup %s: %v", name, err)
	}
	g, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", name, err)
	}
	t.Cleanup(g.Return)
	for _, a := range []struct {
		num       int64
		refs, day string
	}{{1, "", "2024-01-01"}, {2, "<rr4-1@rs>", "2024-01-20"}, {3, "<rr4-1@rs> <rr4-2@rs>", "2024-01-25"}} {
		if _, err := g.DB.Exec(`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, path, headers_json, body_text, downloaded)
			VALUES (?, ?, 'rr4', 'rr4@rr4.invalid', ?, ?, ?, 10, 1, 'not-for-mail', 'Subject: rr4', 'body', 1)`,
			a.num, fmt.Sprintf("<rr4-%d@rs>", a.num), a.day+" 10:00:00", a.day, a.refs); err != nil {
			t.Fatalf("insert article %d: %v", a.num, err)
		}
	}
	if threaded, _, err := db.ThreadPendingGroup(name, 0); err != nil || threaded != 3 {
		t.Fatalf("thread %s: %d articles, %v; want 3", name, threaded, err)
	}
	return g
}

// When the first article of a thread expires or is pruned, the replies that stay are in a
// thread again after the run: the web group view lists threads by their thread_cache row.
func TestRRRepliesOfExpiredRootStayThreaded(t *testing.T) {
	db := adfOptExpireDB(t)
	runs := map[string]func(name string) (int, int, error){
		"rr4.root.expired": func(name string) (int, int, error) {
			return expireArticlesInGroup(db, name, time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC), 10, false, false, 0)
		},
		"rr4.root.pruned": func(name string) (int, int, error) {
			return pruneArticlesInGroup(db, name, 2, 10, false, 0, 0)
		},
	}
	for name, run := range runs {
		g := rr4Thread(t, db, name)
		if deleted, _, err := run(name); err != nil || deleted != 1 {
			t.Fatalf("%s: %d articles deleted, %v; want article 1 only", name, deleted, err)
		}
		var rootOf2, rootOf3, cacheRows int64
		err := g.DB.QueryRow(`SELECT
			(SELECT COALESCE(MAX(root_article), 0) FROM threads WHERE child_article = 2),
			(SELECT COALESCE(MAX(root_article), 0) FROM threads WHERE child_article = 3),
			(SELECT COUNT(*) FROM thread_cache WHERE thread_root = 2)`).Scan(&rootOf2, &rootOf3, &cacheRows)
		if err != nil || rootOf2 != 2 || rootOf3 != 2 || cacheRows != 1 {
			t.Errorf("%s: after article 1 is gone, articles 2 and 3 are in threads %d and %d with %d thread_cache rows of 2 (%v); want 2, 2 and 1",
				name, rootOf2, rootOf3, cacheRows, err)
		}
	}
}

// With -trim-history a run over $all also does the due history trims of a group that was
// deactivated after an expiry, and expires nothing in it. main keeps process-wide state, so the
// run is a child of the test binary.
func TestRRInactiveGroupHistoryTrimsRun(t *testing.T) {
	const childData = "RR4_EXPIRE_NEWS_TEST_DATA"
	const inactive, active = "rr4.trim.inactive", "rr4.trim.active"
	if data := os.Getenv(childData); data != "" {
		flag.CommandLine = flag.NewFlagSet("expire-news", flag.ExitOnError)
		os.Args = []string{"expire-news", "-data", data, "-group", "$all", "-days", "1", "-force", "-trim-history"}
		main()
		return
	}

	db := adfOptExpireDB(t)
	toolsTestCountersGroup(t, db, inactive, 2)
	toolsTestCountersGroup(t, db, active, 1)
	ng, err := db.MainDBGetNewsgroup(inactive)
	if err != nil {
		t.Fatal(err)
	}
	groupDB, err := db.GetGroupDB(inactive)
	if err != nil {
		t.Fatal(err)
	}
	defer groupDB.Return()
	// both articles are old; article 1 expired with a history trim while the group was active
	if _, err := groupDB.DB.Exec("UPDATE articles SET date_sent = '2000-01-01 00:00:00'"); err != nil {
		t.Fatal(err)
	}
	if _, err := expireBatch(db, groupDB, inactive, []int64{1}, ng.ID, new(replySpan)); err != nil {
		t.Fatal(err)
	}
	if _, err := groupDB.DB.Exec("UPDATE expire_history_pending SET trim_at = 1"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateNewsgroupActive(inactive, false); err != nil {
		t.Fatal(err)
	}

	oldHistory := history.ENABLE_HISTORY
	history.ENABLE_HISTORY = true
	defer func() { history.ENABLE_HISTORY = oldHistory }()
	cfg := history.DefaultConfig()
	cfg.HistoryDir = filepath.Join(db.GetDataDir(), "history")
	cfg.BatchTimeout = 50
	cfg.AllowInit = true // a new v3 index, as with -history-init
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	dueID, keptID := "<1@"+inactive+">", "<2@"+inactive+">"
	h.AddArticleAt(dueID, ng.ID, 1)
	h.AddArticleAt(keptID, ng.ID, 2)
	toolsTestWaitPending(t, h)

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait) // only stops a hung child
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestRRInactiveGroupHistoryTrimsRun$")
	cmd.Dir = db.GetDataDir()
	cmd.Env = append(os.Environ(), childData+"="+db.GetDataDir())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("expire-news -group $all -trim-history: %v\n%s", err, output)
	}

	if exists, err := h.Exists(dueID); err != nil || exists {
		t.Errorf("history of the expired article of the inactive group: exists=%v, err=%v; want it trimmed", exists, err)
	}
	if exists, err := h.Exists(keptID); err != nil || !exists {
		t.Errorf("history of the remaining article: exists=%v, err=%v; want true", exists, err)
	}
	got, err := db.NNTPArticleNumbers(groupDB, 1, 2, 2)
	if err != nil || len(got) != 1 || got[0] != 2 {
		t.Errorf("articles of the inactive group = %v, err=%v; want [2]: an inactive group is not expired", got, err)
	}
}
