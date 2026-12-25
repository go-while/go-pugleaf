package main

// Tests of the xref-history slice xref-rebuild-trim: the history trim passes the article number
// of every deleted row, so the exact "groupID:articleNum" token is removed. Until the history
// writer stores numbers (slice xref-history), the real index keeps plain group IDs: the number
// checks against it run only when xrefHistoryStoresNumbers reports it ("needs xref-history writer").

import (
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/history"
)

// xrefRemoveCall is one recorded RemoveArticleAt call
type xrefRemoveCall struct {
	messageID  string
	groupID    int64
	articleNum int64
}

// xrefRecordingRemover implements historyRemover and records the calls
type xrefRecordingRemover struct {
	mu    sync.Mutex
	calls []xrefRemoveCall
	fail  bool
}

func (r *xrefRecordingRemover) RemoveArticleAt(messageID string, groupID, articleNum int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, xrefRemoveCall{messageID, groupID, articleNum})
}

func (r *xrefRecordingRemover) GetStats() history.HistoryStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return history.HistoryStats{Errors: int64(len(r.calls))}
	}
	return history.HistoryStats{TotalCommitted: int64(len(r.calls))}
}

// xrefHistoryStoresNumbers reports whether the history writer stores "groupID:articleNum" tokens
// (true once slice xref-history is merged). It adds and removes a probe row.
func xrefHistoryStoresNumbers(t *testing.T, h *history.History) bool {
	t.Helper()
	const probe, probeGroup = "<xref-number-probe@test>", 999999
	h.AddArticleAt(probe, probeGroup, 5)
	toolsTestWaitPending(t, h)
	locs, err := h.LookupLocations(probe)
	if err != nil {
		t.Fatalf("LookupLocations(probe): %v", err)
	}
	ok := len(locs) == 1 && locs[0].ArticleNum == 5
	h.RemoveArticleAt(probe, probeGroup, 0)
	if ok {
		h.RemoveArticleAt(probe, probeGroup, 5)
	}
	toolsTestWaitPending(t, h)
	return ok
}

// TestXrefExpireTrimPassesArticleNumbers: deleteArticles removes each deleted article with its
// own article number; numbers without a row are not passed.
func TestXrefExpireTrimPassesArticleNumbers(t *testing.T) {
	g := toolsTestGroupDB(t)
	rec := &xrefRecordingRemover{}
	if _, err := deleteArticles(g, []int64{2, 5, 99}, 7, new(replySpan)); err != nil {
		t.Fatalf("deleteArticles: %v", err)
	}
	if err := trimDueHistory(g, rec, time.Now().Add(historyRetentionAfterExpiry), nil); err != nil {
		t.Fatal(err)
	}
	sort.Slice(rec.calls, func(i, j int) bool { return rec.calls[i].articleNum < rec.calls[j].articleNum })
	want := []xrefRemoveCall{{"<2@test>", 7, 2}, {"<5@test>", 7, 5}}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Fatalf("RemoveArticleAt calls = %v, want %v", rec.calls, want)
	}

	// no trim: nothing is selected or removed
	if _, err := deleteArticles(g, []int64{1}, 0, new(replySpan)); err != nil {
		t.Fatalf("deleteArticles without trim: %v", err)
	}
	if err := trimDueHistory(g, rec, time.Now().Add(historyRetentionAfterExpiry), nil); err != nil {
		t.Fatal(err)
	}
	if len(rec.calls) != 2 {
		t.Fatalf("calls after a delete without trim: %v", rec.calls)
	}
}

func TestExpiryHistoryTrimRetriesFailedFlush(t *testing.T) {
	g := toolsTestGroupDB(t)
	if _, err := deleteArticles(g, []int64{1, 2}, 7, new(replySpan)); err != nil {
		t.Fatal(err)
	}
	// A bulk import may restore a Message-ID before expiry revisits history.
	if _, err := g.DB.Exec("INSERT INTO articles (article_num, message_id) VALUES (6, '<2@test>')"); err != nil {
		t.Fatal(err)
	}

	due := time.Now().Add(historyRetentionAfterExpiry)
	broken := &xrefRecordingRemover{fail: true}
	if err := trimDueHistory(g, broken, due, nil); err == nil {
		t.Fatal("trim succeeded despite a failed history flush")
	}
	rec := &xrefRecordingRemover{}
	if err := trimDueHistory(g, rec, due, nil); err != nil {
		t.Fatal(err)
	}
	if err := trimDueHistory(g, rec, due, nil); err != nil {
		t.Fatal(err)
	}
	want := []xrefRemoveCall{{"<1@test>", 7, 1}}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Fatalf("retried removals = %v, want %v", rec.calls, want)
	}
}

func TestExpiryHistoryTrimRestartsDelayForRestoredArticle(t *testing.T) {
	g := toolsTestGroupDB(t)
	if _, err := deleteArticles(g, []int64{1}, 7, new(replySpan)); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := g.DB.Exec("UPDATE expire_history_pending SET trim_at = ?", now.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := g.DB.Exec("INSERT INTO articles (article_num, message_id) VALUES (6, '<1@test>')"); err != nil {
		t.Fatal(err)
	}
	if _, err := deleteArticles(g, []int64{6}, 7, new(replySpan)); err != nil {
		t.Fatal(err)
	}

	rec := &xrefRecordingRemover{}
	if err := trimDueHistory(g, rec, now, nil); err != nil {
		t.Fatal(err)
	}
	if len(rec.calls) != 0 {
		t.Fatalf("old deadline removed a re-expired article: %v", rec.calls)
	}
	if err := trimDueHistory(g, rec, time.Now().Add(historyRetentionAfterExpiry), nil); err != nil {
		t.Fatal(err)
	}
	want := []xrefRemoveCall{{"<1@test>", 7, 6}}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Fatalf("removals at the new deadline = %v, want %v", rec.calls, want)
	}
}

func TestExpiryWithoutTrimCancelsPreviousSchedule(t *testing.T) {
	g := toolsTestGroupDB(t)
	if _, err := deleteArticles(g, []int64{1, 2}, 7, new(replySpan)); err != nil {
		t.Fatal(err)
	}
	if _, err := g.DB.Exec("INSERT INTO articles (article_num, message_id) VALUES (6, '<1@test>')"); err != nil {
		t.Fatal(err)
	}
	if _, err := deleteArticles(g, []int64{6}, 0, new(replySpan)); err != nil {
		t.Fatal(err)
	}

	rec := &xrefRecordingRemover{}
	if err := trimDueHistory(g, rec, time.Now().Add(historyRetentionAfterExpiry), nil); err != nil {
		t.Fatal(err)
	}
	want := []xrefRemoveCall{{"<2@test>", 7, 2}}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Fatalf("removals = %v, want %v", rec.calls, want)
	}
}

// TestXrefExpireTrimKeepsOtherGroupToken: against the real index, the deleted article's token
// goes and the crosspost's token of the other group stays (with its number once the writer
// stores numbers).
func TestXrefExpireTrimKeepsOtherGroupToken(t *testing.T) {
	for _, m := range toolsTestModes {
		t.Run(m.name, func(t *testing.T) { xrefExpireTrimKeepsOtherGroupToken(t, m.v3) })
	}
}

func xrefExpireTrimKeepsOtherGroupToken(t *testing.T, v3 bool) {
	g := toolsTestGroupDB(t)
	h := toolsTestHistory(t, v3)
	numbers := xrefHistoryStoresNumbers(t, h)
	if !numbers {
		t.Logf("history writer stores no article numbers yet: number checks skipped (needs xref-history writer)")
	}

	const groupID, otherGroupID = 7, 9
	h.AddArticleAt("<3@test>", groupID, 3)
	h.AddArticleAt("<3@test>", otherGroupID, 11)
	h.AddArticleAt("<4@test>", groupID, 4)
	toolsTestWaitPending(t, h)

	if _, err := deleteArticles(g, []int64{3}, groupID, new(replySpan)); err != nil {
		t.Fatalf("deleteArticles: %v", err)
	}
	if err := trimDueHistory(g, h, time.Now().Add(historyRetentionAfterExpiry), nil); err != nil {
		t.Fatal(err)
	}

	locs, err := h.LookupLocations("<3@test>")
	if err != nil || len(locs) != 1 || locs[0].GroupID != otherGroupID {
		t.Fatalf("<3@test> after trim = %v, %v; want only group %d", locs, err, otherGroupID)
	}
	if numbers && locs[0].ArticleNum != 11 {
		t.Fatalf("<3@test> after trim = %v, want %d:11", locs, otherGroupID)
	}
	locs, err = h.LookupLocations("<4@test>")
	if err != nil || len(locs) != 1 || locs[0].GroupID != groupID {
		t.Fatalf("<4@test> (not deleted) = %v, %v; want group %d", locs, err, groupID)
	}
	if numbers && locs[0].ArticleNum != 4 {
		t.Fatalf("<4@test> = %v, want %d:4", locs, groupID)
	}
}
