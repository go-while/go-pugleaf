package main

// Copy/xref mode (docs/copy-xref-mode.md) in the transfer: with common.CopyXrefMode an
// article with hide > 0 is not offered (booked as skipped), without it every article is.
// Databases live below t.TempDir(); txIHaveWait is only a hang guard.

import (
	"strings"
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/nntp-testkit/fakeserver"
)

func TestCopyXrefTransferSkipsHidden(t *testing.T) {
	old := common.CopyXrefMode
	t.Cleanup(func() { common.CopyXrefMode = old })
	txIHaveMode(t, "always")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "tx.copyxref.hidden"
	ids := txIHaveSeed(t, db, group, 3)
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	_, err = gdb.DB.Exec(`UPDATE articles SET hide = 1 WHERE message_id = ?`, *ids[1])
	gdb.Return()
	if err != nil {
		t.Fatalf("hide article: %v", err)
	}
	s := txIHavePeer(t, &fakeserver.PeerOptions{NoStream: true})
	pool := txIHavePool(t, s)
	conn, _, err := transferGetConn(pool, s.Host())
	if err != nil {
		t.Fatalf("transferGetConn: %v", err)
	}
	var mux sync.Mutex
	var offered []string
	send := func(article *models.Article, newsgroup string) (int, int, error) {
		mux.Lock()
		defer mux.Unlock()
		offered = append(offered, article.MessageID)
		return 235, 100, nil
	}
	rs := txIHaveStartWorker(t, db, conn, send)
	defer txIHaveStopWorker(t, rs)

	for _, on := range []bool{false, true} {
		common.CopyXrefMode = on
		mux.Lock()
		offered = nil
		mux.Unlock()
		progress, offsetQ := txIHaveProgress(&group)
		resp := txIHaveSendJob(t, txIHaveJob(&group, ids, progress, offsetQ))
		if resp == nil || resp.Err != nil {
			t.Fatalf("copy/xref %v: job response: %+v", on, resp)
		}
		mux.Lock()
		got := append([]string(nil), offered...)
		mux.Unlock()
		hiddenSent := false
		for _, id := range got {
			if id == *ids[1] {
				hiddenSent = true
			}
		}
		progress.Mux.RLock()
		skipped := progress.Skipped
		progress.Mux.RUnlock()
		switch {
		case on && (len(got) != 2 || hiddenSent || skipped != 1):
			t.Errorf("copy/xref on: offered %q, skipped %d; want the 2 visible articles and 1 skipped", got, skipped)
		case !on && (len(got) != 3 || skipped != 0):
			t.Errorf("copy/xref off: offered %q, skipped %d; want all 3 and 0 skipped", got, skipped)
		}
	}
}

// TestCopyXrefTransferHiddenCrosspost: hide is per group row, so a crosspost hidden in a.b
// but visible in c.d is not sent from c.d in copy/xref mode; a crosspost visible in both
// groups and an article of c.d alone are.
func TestCopyXrefTransferHiddenCrosspost(t *testing.T) {
	copyXrefResetGroupCache(t)
	old := common.CopyXrefMode
	t.Cleanup(func() { common.CopyXrefMode = old })
	common.CopyXrefMode = true
	txIHaveMode(t, "always")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	const hiddenID, visibleID, aloneID = "<cx-hidden@tx.invalid>", "<cx-visible@tx.invalid>", "<cx-alone@tx.invalid>"
	insert := func(group string, num int, msgid, newsgroups string, hide int) {
		t.Helper()
		gdb, err := db.GetGroupDB(group)
		if err != nil {
			t.Fatalf("GetGroupDB %s: %v", group, err)
		}
		defer gdb.Return()
		head := "Newsgroups: " + newsgroups + "\nXref: srchost a.b:12 c.d:34"
		if _, err := gdb.DB.Exec(
			`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, path, headers_json, body_text, hide)
			 VALUES (?, ?, 'cx', 'tester@tx.invalid', '2024-01-01 00:00:00', 'Mon, 01 Jan 2024 00:00:00 +0000', '', 10, 1, 'not-for-mail', ?, 'body', ?)`,
			num, msgid, head, hide); err != nil {
			t.Fatalf("insert %s into %s: %v", msgid, group, err)
		}
	}
	for _, g := range []string{"a.b", "c.d"} {
		if err := db.InsertNewsgroup(&models.Newsgroup{Name: g, Active: true}); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", g, err)
		}
	}
	insert("a.b", 1, hiddenID, "a.b,c.d", 1)
	insert("c.d", 1, hiddenID, "a.b,c.d", 0)
	insert("a.b", 2, visibleID, "a.b,c.d", 0)
	insert("c.d", 2, visibleID, "a.b,c.d", 0)
	insert("c.d", 3, aloneID, "c.d", 0)

	s := txIHavePeer(t, &fakeserver.PeerOptions{NoStream: true})
	pool := txIHavePool(t, s)
	conn, _, err := transferGetConn(pool, s.Host())
	if err != nil {
		t.Fatalf("transferGetConn: %v", err)
	}
	var mux sync.Mutex
	var offered []string
	send := func(article *models.Article, newsgroup string) (int, int, error) {
		mux.Lock()
		defer mux.Unlock()
		offered = append(offered, article.MessageID)
		return 235, 100, nil
	}
	rs := txIHaveStartWorker(t, db, conn, send)
	defer txIHaveStopWorker(t, rs)

	group := "c.d"
	ids := []*string{new(string), new(string), new(string)}
	*ids[0], *ids[1], *ids[2] = hiddenID, visibleID, aloneID
	progress, offsetQ := txIHaveProgress(&group)
	resp := txIHaveSendJob(t, txIHaveJob(&group, ids, progress, offsetQ))
	if resp == nil || resp.Err != nil {
		t.Fatalf("job response: %+v", resp)
	}
	mux.Lock()
	got := strings.Join(offered, " ")
	mux.Unlock()
	progress.Mux.RLock()
	skipped := progress.Skipped
	progress.Mux.RUnlock()
	if strings.Contains(got, hiddenID) || !strings.Contains(got, visibleID) || !strings.Contains(got, aloneID) || skipped != 1 {
		t.Errorf("offered %q, skipped %d; want %s and %s offered, %s skipped", got, skipped, visibleID, aloneID, hiddenID)
	}
}

// TestCopyXrefTransferCrosspostLookup (review r2 findings 1 and 2): the hide check of a
// crosspost finds the local group case-insensitively (hidden copy in A.B, Newsgroups a.b) and
// splits Newsgroups like the importer (';'); a failed lookup (g.h has no hide column) keeps
// the article back as retry, so the progress DB does not mark the group done. Only the
// crosspost visible everywhere is sent.
func TestCopyXrefTransferCrosspostLookup(t *testing.T) {
	copyXrefResetGroupCache(t)
	old := common.CopyXrefMode
	t.Cleanup(func() { common.CopyXrefMode = old })
	common.CopyXrefMode = true
	txIHaveMode(t, "always")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	const caseID, semiID, failID, visibleID = "<cx-case@tx.invalid>", "<cx-semi@tx.invalid>", "<cx-fail@tx.invalid>", "<cx-vis@tx.invalid>"
	insert := func(group string, num int, msgid, newsgroups string, hide int) {
		t.Helper()
		gdb, err := db.GetGroupDB(group)
		if err != nil {
			t.Fatalf("GetGroupDB %s: %v", group, err)
		}
		defer gdb.Return()
		if _, err := gdb.DB.Exec(
			`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, path, headers_json, body_text, hide)
			 VALUES (?, ?, 'cx', 'tester@tx.invalid', '2024-01-01 00:00:00', 'Mon, 01 Jan 2024 00:00:00 +0000', '', 10, 1, 'not-for-mail', ?, 'body', ?)`,
			num, msgid, "Newsgroups: "+newsgroups+"\nXref: srchost x.y:1", hide); err != nil {
			t.Fatalf("insert %s into %s: %v", msgid, group, err)
		}
	}
	for _, g := range []string{"A.B", "e.f", "g.h", "c.d"} {
		if err := db.InsertNewsgroup(&models.Newsgroup{Name: g, Active: true}); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", g, err)
		}
	}
	insert("A.B", 1, caseID, "a.b,c.d", 1)
	insert("c.d", 1, caseID, "a.b,c.d", 0)
	insert("e.f", 1, semiID, "e.f;c.d", 1)
	insert("c.d", 2, semiID, "e.f;c.d", 0)
	insert("g.h", 1, failID, "g.h,c.d", 0)
	insert("c.d", 3, failID, "g.h,c.d", 0)
	insert("A.B", 2, visibleID, "a.b,c.d", 0)
	insert("c.d", 4, visibleID, "a.b,c.d", 0)
	gdb, err := db.GetGroupDB("g.h")
	if err != nil {
		t.Fatalf("GetGroupDB g.h: %v", err)
	}
	_, err = gdb.DB.Exec(`ALTER TABLE articles RENAME COLUMN hide TO hide_gone`)
	gdb.Return()
	if err != nil {
		t.Fatalf("break g.h: %v", err)
	}

	s := txIHavePeer(t, &fakeserver.PeerOptions{NoStream: true})
	pool := txIHavePool(t, s)
	conn, _, err := transferGetConn(pool, s.Host())
	if err != nil {
		t.Fatalf("transferGetConn: %v", err)
	}
	var mux sync.Mutex
	var offered []string
	send := func(article *models.Article, newsgroup string) (int, int, error) {
		mux.Lock()
		defer mux.Unlock()
		offered = append(offered, article.MessageID)
		return 235, 100, nil
	}
	rs := txIHaveStartWorker(t, db, conn, send)
	defer txIHaveStopWorker(t, rs)

	group := "c.d"
	var ids []*string
	for _, id := range []string{caseID, semiID, failID, visibleID} {
		id := id
		ids = append(ids, &id)
	}
	progress, offsetQ := txIHaveProgress(&group)
	resp := txIHaveSendJob(t, txIHaveJob(&group, ids, progress, offsetQ))
	if resp == nil || resp.Err != nil {
		t.Fatalf("job response: %+v", resp)
	}
	mux.Lock()
	got := strings.Join(offered, " ")
	mux.Unlock()
	progress.Mux.RLock()
	skipped, retry := progress.Skipped, progress.Retry
	progress.Mux.RUnlock()
	if got != visibleID || skipped != 2 || retry != 1 {
		t.Errorf("offered %q, skipped %d, retry %d; want only %s offered, 2 skipped (%s, %s), 1 retry (%s)",
			got, skipped, retry, visibleID, caseID, semiID, failID)
	}
}

// copyXrefResetGroupCache empties the run-wide group name cache before and after the test:
// every test has its own database.
func copyXrefResetGroupCache(t *testing.T) {
	t.Helper()
	reset := func() {
		copyXrefGroupCache.mu.Lock()
		copyXrefGroupCache.m = make(map[string][]string)
		copyXrefGroupCache.mu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// TestCopyXrefLocalGroupsCached: the case-insensitive group lookup is memoized for the run,
// so a second lookup of the same name in another case does not query the newsgroups table
// again (the renamed row is not seen).
func TestCopyXrefLocalGroupsCached(t *testing.T) {
	copyXrefResetGroupCache(t)
	db := txIHaveOpenDB(t)
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: "A.B", Active: true}); err != nil {
		t.Fatalf("InsertNewsgroup: %v", err)
	}
	got, err := copyXrefLocalGroups(db, "a.b")
	if err != nil || len(got) != 1 || got[0] != "A.B" {
		t.Fatalf("first lookup = %q, %v; want [A.B]", got, err)
	}
	if _, err := database.RetryableExec(db.GetMainDB(), "UPDATE newsgroups SET name = 'z.z' WHERE name = 'A.B'"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	got, err = copyXrefLocalGroups(db, "A.b")
	if err != nil || len(got) != 1 || got[0] != "A.B" {
		t.Errorf("second lookup = %q, %v; want the cached [A.B]", got, err)
	}
}
