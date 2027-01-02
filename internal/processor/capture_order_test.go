package processor

// Plan artnum-intake-order: the batch writer numbers a group's articles in the order their
// captures reach it, so ProcessArticle's capture goroutines must hand them over in call order.
// Hooks, channels and polls with a hang guard (testWait) only; no timing asserts.

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

func TestCaptureOrderChain(t *testing.T) {
	var o captureOrder
	p1, d1 := o.next()
	if p1 != nil {
		t.Fatalf("first capture has a predecessor")
	}
	p2, d2 := o.next()
	if p2 != (<-chan struct{})(d1) {
		t.Fatalf("second capture does not wait for the first")
	}
	p3, _ := o.next()
	if p3 != (<-chan struct{})(d2) {
		t.Fatalf("third capture does not wait for the second")
	}
	close(d1)
	waitCaptureTurn(p2) // returns: the first capture finished
	waitCaptureTurn(nil)
}

// captureOrderProcess processes one bulk article of group and returns its message-id.
func captureOrderProcess(t *testing.T, proc *Processor, group string, i int) string {
	t.Helper()
	msgid := fmt.Sprintf("<artnum-order-%d-%d@test.invalid>", time.Now().UnixNano(), i)
	art, err := nntp.ParseLegacyArticleLines(msgid, flNntpdbArticleLines(group, msgid, i), true)
	if err != nil {
		t.Fatalf("ParseLegacyArticleLines %d: %v", i, err)
	}
	if resp, err := proc.ProcessArticle(art, group, true); err != nil || resp != history.CasePass {
		t.Fatalf("ProcessArticle %d = %d, %v; want CasePass", i, resp, err)
	}
	return msgid
}

// captureOrderStored returns the message-ids of group in article number order.
func captureOrderStored(t *testing.T, db *database.Database, group string) []string {
	t.Helper()
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB(%s): %v", group, err)
	}
	defer groupDB.Return()
	rows, err := database.RetryableQuery(groupDB.DB, "SELECT message_id FROM articles ORDER BY article_num")
	if err != nil {
		t.Fatalf("select articles: %v", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return ids
}

// captureOrderIsStored reports whether group stores msgid (a failed lookup counts as no).
func captureOrderIsStored(db *database.Database, group, msgid string) bool {
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		if groupDB != nil {
			groupDB.Return()
		}
		return false
	}
	defer groupDB.Return()
	stored, err := groupDB.LookupMsgIdInArticlesDB(msgid)
	return err == nil && stored
}

// captureParkedForTurn reports whether a goroutine waits in waitCaptureTurn.
func captureParkedForTurn() bool {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Contains(string(buf[:n]), "processor.waitCaptureTurn")
}

// The first article's capture is held in its goroutine. The second article must not get a
// number before it: either it is stored meanwhile (the old per-article race) or it waits for its
// turn; then the first is released and both must be numbered in intake order.
func TestCaptureOrderHeldFirstCaptureKeepsNumbers(t *testing.T) {
	db := flNntpdbOpenDB(t)
	proc := &Processor{DB: db, MsgIdCache: history.NewMsgIdItemCache()}
	group := fmt.Sprintf("artnum.held.t%d", time.Now().UnixNano())
	mark := db.Batch.CommitMark(group)

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFirst) // never leave the capture goroutine parked
	var calls atomic.Int64
	hold := func() {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	testBeforeCapture.Store(&hold)
	t.Cleanup(func() { testBeforeCapture.Store(nil) })

	first := captureOrderProcess(t, proc, group, 1)
	histDrainRecv(t, entered, "first capture at the hook")
	second := captureOrderProcess(t, proc, group, 2)

	// wait until the second capture either got stored or waits for its turn (hang guard only)
	guard := time.After(testWait)
	for !captureOrderIsStored(db, group, second) && !captureParkedForTurn() {
		select {
		case <-guard:
			t.Fatalf("second capture neither stored nor waiting for its turn within %v", testWait)
		case <-time.After(20 * time.Millisecond):
		}
	}
	releaseFirst()
	if err := db.Batch.WaitCommitted(mark, nil, testWait); err != nil {
		t.Fatalf("WaitCommitted: %v", err)
	}
	got := captureOrderStored(t, db, group)
	if want := []string{first, second}; !slices.Equal(got, want) {
		t.Fatalf("articles in number order %v, want intake order %v", got, want)
	}
}

// Many articles handed over in a row are numbered in exactly that order.
func TestCaptureOrderManyArticles(t *testing.T) {
	db := flNntpdbOpenDB(t)
	proc := &Processor{DB: db, MsgIdCache: history.NewMsgIdItemCache()}
	group := fmt.Sprintf("artnum.many.t%d", time.Now().UnixNano())
	mark := db.Batch.CommitMark(group)

	const n = 300
	want := make([]string, 0, n)
	for i := 0; i < n; i++ {
		want = append(want, captureOrderProcess(t, proc, group, i))
	}
	if err := db.Batch.WaitCommitted(mark, nil, testWait); err != nil {
		t.Fatalf("WaitCommitted after %d articles: %v", n, err)
	}
	got := captureOrderStored(t, db, group)
	if len(got) != n {
		t.Fatalf("%d articles stored, want %d", len(got), n)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("article number %d holds the article handed over as %d (%s), want %s", i+1, slices.Index(want, got[i]), got[i], want[i])
		}
	}
}
