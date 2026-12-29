package processor

// No connection to the provider is not an article failure (arc1-ca, provider gmane: 47,637
// fetch_retries rows "failed to get connection: failed to create connection: ...", the
// progress moved past every range). And every due retry is fetched in one pass, fetchRetryBatch
// of them behind one commit barrier instead of one batch-writer batch per article.
//
// No wall-clock assertion: testWait (PUGLEAF_TEST_DEADLINE) is only a hang guard.

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// The XHDR connection works, every connection after it is closed by the provider right
// after the greeting (and pooled connections expire at once, so every ARTICLE needs a new
// one). The run must stop with ErrNoConnection, keep the progress and record no retry; the
// retry path must leave its rows untouched (no attempt counted).
func TestDLArtNoConnectionStopsRun(t *testing.T) {
	const high = 30
	group := dlFakeNewGroup()
	f := &dlFake{high: high, refuseFrom: 2}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.IdleExpire = time.Nanosecond // no pooled connection is reused: ARTICLE dials
		cfg.ConnectTimeout = 5 * time.Second
	})
	if err := e.pdb.UpdateProgress(dlFakeProvider, group, 0); err != nil {
		t.Fatal(err)
	}

	err := e.run(1, high)
	if err == nil {
		t.Fatal("DownloadArticles returned nil although no ARTICLE connection could be made")
	}
	if !errors.Is(err, nntp.ErrNoConnection) {
		t.Fatalf("DownloadArticles error %v does not wrap nntp.ErrNoConnection", err)
	}
	if f.refused.Load() == 0 {
		t.Fatal("the provider refused no connection: the test did not reach the fault")
	}
	if f.articles.Load() != 0 {
		t.Errorf("%d ARTICLE commands reached the provider, want 0", f.articles.Load())
	}
	e.wantProgress(0)
	due, err := e.pdb.DueFetchRetries(dlFakeProvider, group, time.Now().Add(48*time.Hour), 100)
	if err != nil || len(due) != 0 {
		t.Fatalf("fetch_retries after a connection failure: %v, %v (want none)", due, err)
	}
	// an outage stop is not a stalled range: it never leads to record mode
	if stops, err := e.pdb.FetchStalls(dlFakeProvider, group, 1); err != nil || stops != 0 {
		t.Fatalf("fetch_stalls after an outage stop: %d, %v (want 0)", stops, err)
	}

	// rows already in fetch_retries: a connection failure counts no attempt
	ids := map[string]string{dlFakeMsgID(group, 3): "cut off ARTICLE", dlFakeMsgID(group, 4): "cut off ARTICLE"}
	if err := e.pdb.UpdateFetchProgress(dlFakeProvider, group, 0, ids); err != nil {
		t.Fatal(err)
	}
	if err := e.proc.RetryFetchArticles(group, e.pdb, e.stop); !errors.Is(err, nntp.ErrNoConnection) {
		t.Fatalf("RetryFetchArticles error %v, want one wrapping nntp.ErrNoConnection", err)
	}
	due, err = e.pdb.DueFetchRetries(dlFakeProvider, group, time.Now().Add(time.Hour), 100)
	if err != nil || len(due) != len(ids) {
		t.Fatalf("retry rows after a connection failure: %v, %v (want %d)", due, err, len(ids))
	}
	for _, r := range due {
		if r.Attempts != 0 {
			t.Errorf("retry %s counted %d attempts on a connection failure, want 0", r.MessageID, r.Attempts)
		}
	}
	if f.articles.Load() != 0 {
		t.Errorf("%d ARTICLE commands reached the provider, want 0", f.articles.Load())
	}
}

// All due retries of a group are tried in one pass, fetchRetryBatch at a time: one commit barrier
// for each set and no batch-writer batch per article, then every row finished by its outcome
// (stored: deleted; 430: deleted).
func TestDLArtRetriesBatched(t *testing.T) {
	const high = 50
	const retried = 40
	const batches = (retried + 1 + fetchRetryBatch - 1) / fetchRetryBatch
	group := dlFakeNewGroup()
	f := &dlFake{high: high}
	e := dlFakeSetup(t, group, f, nil)

	ids := make(map[string]string)
	for n := int64(1); n <= retried; n++ {
		ids[dlFakeMsgID(group, n)] = "cut off ARTICLE"
	}
	missing := fmt.Sprintf("<missing.%s@fakeserver.invalid>", group)
	ids[missing] = "cut off ARTICLE"
	if err := e.pdb.UpdateFetchProgress(dlFakeProvider, group, high, ids); err != nil {
		t.Fatal(err)
	}

	var barriers atomic.Int64
	orig := downloadWaitCommitted
	t.Cleanup(func() { downloadWaitCommitted = orig })
	downloadWaitCommitted = func(sq *database.SQ3batch, m database.CommitMark, stop <-chan struct{}, d time.Duration) error {
		barriers.Add(1)
		return orig(sq, m, stop, d)
	}

	logs := postCommitCaptureLog(t)
	if err := e.proc.RetryFetchArticles(group, e.pdb, e.stop); err != nil {
		t.Fatalf("RetryFetchArticles: %v", err)
	}
	if n := barriers.Load(); n != batches {
		t.Errorf("%d commit barriers for %d retries, want %d", n, retried, batches)
	}
	e.wantStoredRange(1, retried)
	due, err := e.pdb.DueFetchRetries(dlFakeProvider, group, time.Now().Add(48*time.Hour), 100)
	if err != nil || len(due) != 0 {
		t.Fatalf("retry rows left: %v, %v (want none: stored or not on the provider)", due, err)
	}
	if n := f.articles.Load(); n != retried+1 {
		t.Errorf("%d ARTICLE commands, want %d", n, retried+1)
	}
	// the batch writer logs one line per batch it writes for the group; its own flush can split one
	out := logs.String()
	if n := strings.Count(out, fmt.Sprintf("ng: '%s' with ", group)); n == 0 || n > retried/2 {
		t.Errorf("%d batches written for the group, want about %d\n%s", n, batches, out)
	}
}
