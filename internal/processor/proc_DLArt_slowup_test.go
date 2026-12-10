package processor

// Slow and broken upstreams (review council round 0 on fetcher-hung-article): pool back-pressure
// is not an outage, a single failed connect does not stop a run, many hung articles in a row
// do, a reply that drips below the read timeout ends at the total ARTICLE deadline, a run that
// returns closes the connections still in flight for it, and the retry pass is interruptible
// and counts no attempt for local failures.
//
// No wall-clock assertion: testWait (PUGLEAF_TEST_DEADLINE) is only a hang guard. Where a
// test proves that something ends early, the configured timeout it must beat is far above
// testWait, so the old behaviour trips the hang guard instead of passing slowly.

import (
	"errors"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// dueRows returns the fetch_retries rows of the env's group that are due within 48 h.
func (e *dlFakeEnv) dueRows() []database.FetchRetry {
	e.t.Helper()
	rows, err := e.pdb.DueFetchRetries(dlFakeProvider, e.group, time.Now().Add(48*time.Hour), 1000)
	if err != nil {
		e.t.Fatalf("DueFetchRetries: %v", err)
	}
	return rows
}

// waitCount waits until get() reaches want, at most testWait (a hang guard).
func waitCount(t *testing.T, what string, get func() int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for get() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%s: %d within %v, want %d", what, get(), testWait, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A: all slots busy is local back-pressure. One slot is held by another pool user for the
// whole run and the other one hangs on an article for longer than PoolWaitTimeout, so the
// second worker's pool waits time out. Those items are retries without an attempt and the
// run completes.
func TestDLArtPoolBusyIsNotAnOutage(t *testing.T) {
	const high = 20
	group := dlFakeNewGroup()
	hungID := dlFakeMsgID(group, 3)
	f := &dlFake{high: high, hungIDs: map[string]bool{hungID: true}}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.MaxConns = 2
		cfg.ReadTimeout = 2 * time.Second // > PoolWaitTimeout
		cfg.PoolWaitTimeout = 200 * time.Millisecond
		cfg.ConnectTimeout = 5 * time.Second
	})
	held, err := e.pool.Get(nntp.MODE_READER_MV) // another pool user (a check worker, XHDR of another group)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer func() { _ = e.pool.Put(held) }()

	if err := e.run(1, high); err != nil {
		t.Fatalf("DownloadArticles stopped on pool back-pressure: %v", err)
	}
	e.wantProgress(high)
	rows := e.dueRows()
	got := e.stored()
	if len(got)+len(rows) != high {
		t.Errorf("%d stored + %d retries, want %d together", len(got), len(rows), high)
	}
	sawHung := false
	for _, r := range rows {
		if r.Attempts != 0 {
			t.Errorf("retry %s has %d attempts, want 0", r.MessageID, r.Attempts)
		}
		if got[r.MessageID] != 0 {
			t.Errorf("retry %s is stored too", r.MessageID)
		}
		sawHung = sawHung || r.MessageID == hungID
	}
	if !sawHung {
		t.Errorf("hung article %s not in fetch_retries (%v)", hungID, rows)
	}
}

// B: one refused connect among working ones is a retry without an attempt; the run
// completes and its progress moves. (K refused in a row stop the run:
// TestDLArtNoConnectionStopsRun.)
func TestDLArtSingleRefusedConnectContinues(t *testing.T) {
	const high = 20
	group := dlFakeNewGroup()
	f := &dlFake{high: high, refuseIDs: map[int]bool{3: true}} // conn 1: XHDR, then one dial per ARTICLE
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.IdleExpire = time.Nanosecond // no pooled connection is reused: every ARTICLE dials
		cfg.ConnectTimeout = 5 * time.Second
	})
	if err := e.run(1, high); err != nil {
		t.Fatalf("DownloadArticles stopped on a single failed connect: %v", err)
	}
	if f.refused.Load() != 1 {
		t.Fatalf("%d connections refused, want 1: the test did not reach the fault", f.refused.Load())
	}
	e.wantProgress(high)
	rows := e.dueRows()
	if len(rows) != 1 || rows[0].Attempts != 0 {
		t.Fatalf("fetch_retries = %v, want one row with 0 attempts", rows)
	}
	if got := e.stored(); len(got) != high-1 || got[rows[0].MessageID] != 0 {
		t.Errorf("%d stored (retry %s stored %d times), want %d and not the retry", len(got), rows[0].MessageID, got[rows[0].MessageID], high-1)
	}
}

// G: a provider that hangs on every article from some point on (12 in a row). After
// downloadConsecutiveLimit(MaxConns) timeouts in a row with no answered ARTICLE in between
// the run stops like an outage: progress kept, no retries recorded. The retry pass (one
// ARTICLE at a time) stops after downloadConsecutiveLimit(1): the tried rows count an
// attempt, the others stay as they are.
func TestDLArtManyHungStopsRun(t *testing.T) {
	const high = 16
	group := dlFakeNewGroup()
	hungIDs := make(map[string]bool)
	failures := make(map[string]string)
	for n := int64(5); n <= high; n++ {
		hungIDs[dlFakeMsgID(group, n)] = true
		failures[dlFakeMsgID(group, n)] = "seeded"
	}
	f := &dlFake{high: high, hungIDs: hungIDs}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.ReadTimeout = time.Second
		cfg.ConnectTimeout = 5 * time.Second
	})
	err := e.run(1, high)
	if !errors.Is(err, nntp.ErrArticleTimeout) {
		t.Fatalf("DownloadArticles error %v, want one wrapping nntp.ErrArticleTimeout (the run stops)", err)
	}
	e.wantProgress(0)
	if rows := e.dueRows(); len(rows) != 0 {
		t.Fatalf("fetch_retries after a stopped run: %v, want none", rows)
	}

	if err := e.pdb.UpdateFetchProgress(dlFakeProvider, group, 0, failures); err != nil {
		t.Fatal(err)
	}
	if err := e.proc.RetryFetchArticles(group, e.pdb, e.stop); !errors.Is(err, nntp.ErrArticleTimeout) {
		t.Fatalf("RetryFetchArticles error %v, want one wrapping nntp.ErrArticleTimeout", err)
	}
	tried := 0
	rows := e.dueRows()
	for _, r := range rows {
		switch r.Attempts {
		case 0:
		case 1:
			tried++
		default:
			t.Errorf("retry %s has %d attempts", r.MessageID, r.Attempts)
		}
	}
	if want := downloadConsecutiveLimit(1); len(rows) != len(failures) || tried != want {
		t.Errorf("%d rows, %d with an attempt; want %d rows, %d tried", len(rows), tried, len(failures), want)
	}
}

// G must not trip on a few scattered hung articles (nntp.perl.org, 2 connections: 1122, 1124
// and 1125 hang, 1123 answers). At the end of a range their timeouts complete one after
// another with no answer in between (22 and 24 hang on both connections, 25 waits for the
// first to free, nothing answers after them); the limit scales with the connections
// (downloadConsecutiveLimit), so the run completes, the progress reaches the end and the
// three are retries. With a fixed limit of 3 the run stopped.
func TestDLArtScatteredHungCompletes(t *testing.T) {
	const high = 25 // the hung articles end the range
	group := dlFakeNewGroup()
	hungIDs := map[string]bool{
		dlFakeMsgID(group, 22): true, // 1122
		dlFakeMsgID(group, 24): true, // 1124 (23 = 1123 answers)
		dlFakeMsgID(group, 25): true, // 1125
	}
	f := &dlFake{high: high, hungIDs: hungIDs}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.MaxConns = 2
		cfg.ReadTimeout = time.Second
		cfg.ConnectTimeout = 5 * time.Second
	})
	if err := e.run(1, high); err != nil {
		t.Fatalf("DownloadArticles stopped on scattered hung articles: %v", err)
	}
	e.wantProgress(high)
	rows := e.dueRows()
	if len(rows) != len(hungIDs) {
		t.Fatalf("fetch_retries = %v, want the %d hung articles", rows, len(hungIDs))
	}
	for _, r := range rows {
		if !hungIDs[r.MessageID] || r.Attempts != 0 {
			t.Errorf("retry %s (attempts %d): want only the hung articles, 0 attempts", r.MessageID, r.Attempts)
		}
	}
	if got := e.stored(); len(got) != high-len(hungIDs) {
		t.Errorf("%d stored, want %d", len(got), high-len(hungIDs))
	}
}

// A range with a long run of hung articles: the first downloadStallRunsForRecord runs stop
// for consecutive timeouts (each counted in fetch_stalls at the range start, progress kept,
// nothing recorded); the next run is in record mode: it completes, the hung articles are
// retries without attempts, the progress reaches the end and the stall row is gone.
//
// Between the runs the cursor is set back to a higher value, as DownloadArticlesFromDate
// restores its original cursor after a failed date rescan: that must not clear the count.
func TestDLArtStalledRangeRecordMode(t *testing.T) {
	const restored = 100 // the original cursor a date rescan restores
	const high = 16
	group := dlFakeNewGroup()
	hungIDs := make(map[string]bool)
	for n := int64(5); n <= high; n++ {
		hungIDs[dlFakeMsgID(group, n)] = true
	}
	f := &dlFake{high: high, hungIDs: hungIDs}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.ReadTimeout = time.Second
		cfg.ConnectTimeout = 5 * time.Second
	})
	stalls := func() int {
		t.Helper()
		n, err := e.pdb.FetchStalls(dlFakeProvider, group, 1)
		if err != nil {
			t.Fatalf("FetchStalls: %v", err)
		}
		return n
	}
	for run := 1; run <= downloadStallRunsForRecord; run++ {
		if err := e.pdb.UpdateProgress(dlFakeProvider, group, 0); err != nil { // the rescan's cursor
			t.Fatal(err)
		}
		if err := e.run(1, high); !errors.Is(err, nntp.ErrArticleTimeout) {
			t.Fatalf("run %d: error %v, want a stop wrapping nntp.ErrArticleTimeout", run, err)
		}
		e.wantProgress(0)
		if rows := e.dueRows(); len(rows) != 0 {
			t.Fatalf("run %d: fetch_retries %v after a stopped run, want none", run, rows)
		}
		if n := stalls(); n != run {
			t.Fatalf("run %d: %d stalls counted, want %d", run, n, run)
		}
		if err := e.pdb.UpdateProgress(dlFakeProvider, group, restored); err != nil { // restore
			t.Fatal(err)
		}
		if n := stalls(); n != run {
			t.Fatalf("run %d: restoring the cursor to %d left %d stalls, want %d", run, restored, n, run)
		}
	}
	if err := e.pdb.UpdateProgress(dlFakeProvider, group, 0); err != nil {
		t.Fatal(err)
	}

	if err := e.run(1, high); err != nil {
		t.Fatalf("record-mode run: %v", err)
	}
	e.wantProgress(high)
	rows := e.dueRows()
	if len(rows) != len(hungIDs) {
		t.Fatalf("fetch_retries = %d rows, want the %d hung articles", len(rows), len(hungIDs))
	}
	for _, r := range rows {
		if !hungIDs[r.MessageID] || r.Attempts != 0 {
			t.Errorf("retry %s (attempts %d): want only the hung articles, 0 attempts", r.MessageID, r.Attempts)
		}
	}
	if got := e.stored(); len(got) != high-len(hungIDs) {
		t.Errorf("%d stored, want %d", len(got), high-len(hungIDs))
	}
	if n := stalls(); n != 0 {
		t.Errorf("%d stalls left after the record-mode run, want the row gone", n)
	}
}

func TestDownloadConsecutiveLimit(t *testing.T) {
	for _, c := range []struct{ parallel, want int }{{0, 3}, {1, 3}, {2, 5}, {10, 21}} {
		if got := downloadConsecutiveLimit(c.parallel); got != c.want {
			t.Errorf("downloadConsecutiveLimit(%d) = %d, want %d", c.parallel, got, c.want)
		}
	}
}

// C: a reply that drips a line well below the read timeout and never ends is cut at the total
// ARTICLE deadline: a per-article error, the connection closed, the run completes. The read
// timeout is far above the hang guard, so without the total deadline the run never returns.
func TestDLArtDripArticleEndsAtTotalDeadline(t *testing.T) {
	const high = 10
	group := dlFakeNewGroup()
	dripID := dlFakeMsgID(group, 4)
	f := &dlFake{high: high, dripIDs: map[string]bool{dripID: true}, dripEvery: 50 * time.Millisecond}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.ReadTimeout = 10 * testWait
		cfg.ArticleTimeout = time.Second
		cfg.ConnectTimeout = 5 * time.Second
	})
	if err := e.run(1, high); err != nil {
		t.Fatalf("DownloadArticles: %v", err)
	}
	e.wantProgress(high)
	rows := e.dueRows()
	if len(rows) != 1 || rows[0].MessageID != dripID {
		t.Fatalf("fetch_retries = %v, want only %s", rows, dripID)
	}
	if got := e.stored(); len(got) != high-1 || got[dripID] != 0 {
		t.Errorf("%d stored, want %d without the dripping one", len(got), high-1)
	}
	waitCount(t, "dripping connections closed by the client", f.dripClosed.Load, 1)
}

// D: a run that returns (here: an expired login) closes the connections still in flight for
// it, so no worker and no pool slot stays pinned on a hung reply. The read timeout is far
// above the hang guard.
func TestDLArtStoppedRunClosesInFlight(t *testing.T) {
	const high = 10
	group := dlFakeNewGroup()
	f := &dlFake{high: high, hungIDs: map[string]bool{dlFakeMsgID(group, 1): true}, auth480From: 3}
	f.auth480Left.Store(1)
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.ReadTimeout = 10 * testWait
		cfg.ConnectTimeout = 5 * time.Second
	})
	if err := e.run(1, high); !errors.Is(err, nntp.ErrAuthRequired) {
		t.Fatalf("DownloadArticles error %v, want one wrapping nntp.ErrAuthRequired", err)
	}
	waitHungClosed(t, f, 1)
	if n := f.hungReused.Load(); n != 0 {
		t.Errorf("%d commands sent on the hung connection, want 0", n)
	}
}

// I: the retry pass returns at once on stop, also from a running ARTICLE (its connection is
// closed), and leaves the row as it is.
func TestRetryPassInterruptible(t *testing.T) {
	const high = 3
	group := dlFakeNewGroup()
	hungID := dlFakeMsgID(group, 2)
	f := &dlFake{high: high, hungIDs: map[string]bool{hungID: true}}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.ReadTimeout = 10 * testWait
		cfg.ConnectTimeout = 5 * time.Second
	})
	if err := e.pdb.UpdateFetchProgress(dlFakeProvider, group, high, map[string]string{hungID: "seeded"}); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- e.proc.RetryFetchArticles(group, e.pdb, stop) }()
	waitCount(t, "ARTICLE commands", f.articles.Load, 1) // the hung ARTICLE is running
	close(stop)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("RetryFetchArticles returned nil after stop")
		}
	case <-time.After(testWait):
		t.Fatalf("RetryFetchArticles did not return within %v after stop", testWait)
	}
	waitHungClosed(t, f, 1)
	if rows := e.dueRows(); len(rows) != 1 || rows[0].Attempts != 0 {
		t.Fatalf("retry rows after an interrupted pass: %v, want the row with 0 attempts", rows)
	}
}

// J: a local failure of the retry pass (the commit barrier) counts no attempt: the rows stay
// due as they were.
func TestRetryLocalFailureCountsNoAttempt(t *testing.T) {
	const high = 3
	group := dlFakeNewGroup()
	f := &dlFake{high: high}
	e := dlFakeSetup(t, group, f, nil)
	failures := map[string]string{dlFakeMsgID(group, 1): "seeded", dlFakeMsgID(group, 2): "seeded"}
	if err := e.pdb.UpdateFetchProgress(dlFakeProvider, group, high, failures); err != nil {
		t.Fatal(err)
	}
	orig := downloadWaitCommitted
	t.Cleanup(func() { downloadWaitCommitted = orig })
	downloadWaitCommitted = func(sq *database.SQ3batch, m database.CommitMark, stop <-chan struct{}, d time.Duration) error {
		return database.ErrBatchWaitTimeout
	}
	if err := e.proc.RetryFetchArticles(group, e.pdb, e.stop); err != nil {
		t.Fatalf("RetryFetchArticles: %v", err)
	}
	rows, err := e.pdb.DueFetchRetries(dlFakeProvider, group, time.Now(), 100)
	if err != nil || len(rows) != len(failures) {
		t.Fatalf("rows still due after a commit-wait failure: %v, %v (want %d)", rows, err, len(failures))
	}
	for _, r := range rows {
		if r.Attempts != 0 {
			t.Errorf("retry %s counted %d attempts for a local failure, want 0", r.MessageID, r.Attempts)
		}
	}
}
