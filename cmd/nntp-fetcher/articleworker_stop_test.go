package main

// The article workers of a pass (articleWorker) keep serving the DownloadArticles runs in
// flight after a DB stop: they end only when runPass closes GetQ. They used to return on a DB
// stop as soon as GetQ was empty, while a run in flight (DownloadArticles does not watch the DB
// stop) still waited for its items and its feeder blocked on GetQ until the run's stall limit,
// forever without one. Hang guards only (routeE2EWait, PUGLEAF_TEST_DEADLINE): no step asserts
// a duration.
//
// Why the worker loop and not a whole runPass: a pass needs a processor, the batch writer and
// the commit barrier, and once db.StopChan is closed the batch workers exit when idle, so the
// run's progress waits out CommitWaitTimeout; and no observable event tells that every article
// worker has passed its DB-stop check with GetQ empty before the run's next item comes, so a
// runPass-level test could not hang the old code deterministically. The worker loop is the
// GetQ consumer contract itself: take an item, fetch it from the provider, answer on its
// ReturnQ, until GetQ is closed.

import (
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/processor"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestFetchArticleWorkerServesAfterDBStop: the run's feeder hands one item, the worker fetches
// it from a fake provider and answers; GetQ is then empty (unbuffered) while the run still has
// an item to come, as after a DB stop with the run in flight. The second item is taken and
// answered too, and the worker ends when GetQ is closed. articleWorker has no access to the
// database (common.ShutdownChan stays open): a DB stop cannot end it.
func TestFetchArticleWorkerServesAfterDBStop(t *testing.T) {
	const group = "worker.stop.test"
	st := fakeserver.NewStore()
	st.AddGroup(group, "article worker after a DB stop")
	var ids []string
	for i := 1; i <= 2; i++ {
		a := routeE2EArticle("w", group, i)
		st.AddArticle(group, a)
		ids = append(ids, a.MessageID)
	}
	srv, err := fakeserver.Start(fakeserver.Options{Addr: "127.0.0.1:0", Store: st, Deadline: routeE2EWait})
	if err != nil {
		t.Fatalf("fake provider: %v", err)
	}
	t.Cleanup(srv.Close)
	pool := nntp.NewPool(&nntp.BackendConfig{
		Host:           srv.Host(),
		Port:           srv.Port(),
		MaxConns:       1,
		ConnectTimeout: 30 * time.Second,
		Provider:       &config.Provider{Name: "worker-stop", Host: srv.Host(), Port: srv.Port()},
	})
	t.Cleanup(func() { _ = pool.ClosePool() })

	getQ := make(chan *processor.BatchItem)              // unbuffered: empty between the items
	returnQ := make(chan *processor.BatchItem, len(ids)) // the run's ReturnQ
	var downloaded, notFound int
	done := make(chan struct{})
	go func() {
		defer close(done)
		articleWorker(pool, getQ, func(nf bool) {
			if nf {
				notFound++
			} else {
				downloaded++
			}
		})
	}()
	for i, id := range ids {
		id, g := id, group
		item := &processor.BatchItem{MessageID: &id, ArticleNum: int64(i + 1), GroupName: &g, ReturnQ: returnQ}
		select {
		case getQ <- item:
		case <-time.After(routeE2EWait):
			t.Fatalf("hang guard (%v): article %d not taken: the worker ended while its run waits for items", routeE2EWait, i+1)
		}
		select {
		case got := <-returnQ:
			if got != item || got.Error != nil || got.Article == nil || got.Article.MessageID != id {
				t.Fatalf("article %d answered with error %v, article %v", i+1, got.Error, got.Article != nil)
			}
		case <-time.After(routeE2EWait):
			t.Fatalf("hang guard (%v): article %d not answered", routeE2EWait, i+1)
		}
	}
	close(getQ) // runPass closes GetQ after the pass
	select {
	case <-done:
	case <-time.After(routeE2EWait):
		t.Fatalf("hang guard (%v): the worker does not end when GetQ is closed", routeE2EWait)
	}
	if downloaded != len(ids) || notFound != 0 {
		t.Fatalf("counted downloaded %d notfound %d, want %d and 0", downloaded, notFound, len(ids))
	}
}
