package main

// The article workers of a pass (articleWorker) keep serving the DownloadArticles runs in
// flight after a DB stop: they end only when runPass closes GetQ. They used to return on a DB
// stop as soon as GetQ was empty, while a run in flight (DownloadArticles does not watch the DB
// stop) still waited for its items and its feeder blocked on GetQ until the run's stall limit,
// forever without one. Hang guards only (routeE2EWait, PUGLEAF_TEST_DEADLINE): no step asserts
// a duration.

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/processor"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestFetchArticleWorkerGetQContract pins the GetQ consumer contract of articleWorker against a
// fake provider (kit Store mode): every item it takes is fetched and answered on its ReturnQ,
// an item that comes after GetQ was empty is still taken, and the worker ends when GetQ is
// closed. No DB stop is in play here: TestFetchRunPassArticleWorkersServeAfterDBStop is the
// pass with the stop.
func TestFetchArticleWorkerGetQContract(t *testing.T) {
	const group = "worker.stop.test"
	st := fakeserver.NewStore()
	st.AddGroup(group, "article worker GetQ contract")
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

// TestFetchRunPassArticleWorkersServeAfterDBStop: a whole pass against a fake provider (kit Store
// mode, one group of 3 articles, 2 connections and so 2 article workers) with its DB stop closed
// during the download. The pass's GetQ is unbuffered, so it is empty whenever a worker looks,
// and the run's feeder hands out one item at a time. Each article worker serves one article and
// waits at testHookArticleServed until both have; the second closes db.StopChan
// (common.ShutdownChan stays open). The run's third article is handed out only after that: the
// workers must take it, the run completes and runPass returns with 3 articles downloaded. An
// article worker that returns on the DB stop leaves the third article on a send nobody takes
// and the pass hangs (hang guard).
func TestFetchRunPassArticleWorkersServeAfterDBStop(t *testing.T) {
	const group = "worker.stop.pass"
	const articles = 3
	st := fakeserver.NewStore()
	st.AddGroup(group, "article workers after a DB stop")
	for i := 1; i <= articles; i++ {
		st.AddArticle(group, routeE2EArticle("p", group, i))
	}
	srv, err := fakeserver.Start(fakeserver.Options{Addr: "127.0.0.1:0", Store: st, Deadline: routeE2EWait})
	if err != nil {
		t.Fatalf("fake provider: %v", err)
	}
	t.Cleanup(srv.Close)
	e, groups := openStopTestDB(t, []string{group})
	pool := nntp.NewPool(&nntp.BackendConfig{
		Host:           srv.Host(),
		Port:           srv.Port(),
		MaxConns:       2,
		ConnectTimeout: 30 * time.Second,
		Provider:       &config.Provider{Name: "worker-stop-pass", Host: srv.Host(), Port: srv.Port()},
	})
	t.Cleanup(func() { _ = pool.ClosePool() })
	// the processor as the processor package's own download tests build it (no history, no
	// hostname check); ProcessArticle uses the global history.MsgIdCache
	proc := &processor.Processor{DB: e.db, Pool: pool, MsgIdCache: history.NewMsgIdItemCache()}
	bq := &processor.BatchQueue{
		Check: make(chan *string, 1),
		TodoQ: make(chan *nntp.GroupInfo, processor.DownloadMaxPar),
		GetQ:  make(chan *processor.BatchItem), // unbuffered: empty whenever a worker looks
	}
	savedBatch := processor.Batch
	processor.Batch = bq // DownloadArticles feeds processor.Batch.GetQ (main sets it per pass)
	e.afterPass(t, "processor.Batch", func() { processor.Batch = savedBatch })
	// After the DB stop the batch orchestrators exit once they have been idle for about 2 s
	// (database.DefaultShutDownCounter); on a loaded host that can happen before the third
	// article's batch is queued, and its commit barrier would then wait CommitWaitTimeout (5 min)
	// before the run gives up (progress held back). The test bounds that wait below the hang
	// guard instead of depending on the host's speed: either way the run ends (committed, or on
	// that error path) and every assertion below holds; the commit itself is not asserted.
	savedCommitWait := processor.CommitWaitTimeout
	processor.CommitWaitTimeout = routeE2EWait / 4
	e.afterPass(t, "processor.CommitWaitTimeout", func() { processor.CommitWaitTimeout = savedCommitWait })

	var served atomic.Int64
	var holdGuard atomic.Bool // the second worker never served (reported by the test goroutine)
	release := make(chan struct{})
	hook := func() {
		switch served.Add(1) {
		case 1: // hold this worker: the other one takes the next article
			select {
			case <-release:
			case <-time.After(hookGuard):
				holdGuard.Store(true)
			}
		case 2: // both workers served one: the DB stop, with the run in flight
			e.stopDB()
			close(release)
		}
	}
	testHookArticleServed.Store(&hook)
	t.Cleanup(func() { testHookArticleServed.Store(nil) }) // after the pass wait (LIFO)

	done := e.startPass(t, proc, pool, bq, groups, passOptions{
		db:               e.db,
		progressDB:       e.progressDB,
		fetchActiveOnly:  true,
		downloadMaxPar:   1,
		articlesPerGroup: 1000,
	})
	holdMsg := fmt.Sprintf("hook guard (%v): the second article worker never served an article", hookGuard)
	res := waitPass(t, done, func() string {
		if holdGuard.Load() {
			return holdMsg
		}
		return ""
	})
	if holdGuard.Load() {
		t.Fatal(holdMsg)
	}
	if !e.db.IsDBshutdown() {
		t.Fatalf("the DB stop never closed: %d articles served", served.Load())
	}
	if res.downloaded != articles {
		t.Fatalf("pass downloaded %d articles, want %d (the run in flight after the DB stop was not served)", res.downloaded, articles)
	}
	if got := srv.Count("ARTICLE"); got != articles {
		t.Errorf("%d ARTICLE commands, want %d", got, articles)
	}
}
