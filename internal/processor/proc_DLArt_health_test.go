package processor

// Council round 1 on fetcher-hung-article: runHealth (reused crossposts are no upstream
// answer, local failures count nothing, record mode stops a provider that answers nothing),
// record mode keeps its stall row when the cursor did not move, and temporary intake
// failures of the retry pass are local.
//
// No wall-clock assertion: testWait (PUGLEAF_TEST_DEADLINE) is only a hang guard.

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

func TestRunHealthReusedIsNoAnswer(t *testing.T) {
	noConn := fmt.Errorf("x: %w", nntp.ErrNoConnection)
	h := runHealth{limit: 3}
	h.failed(noConn)
	h.article(true) // a reused crosspost: no reset
	h.failed(noConn)
	h.article(true)
	if v := h.failed(noConn); v != healthOutage {
		t.Fatalf("third ErrNoConnection with only reused articles in between: %v, want healthOutage", v)
	}

	h = runHealth{limit: 3}
	h.failed(noConn)
	h.failed(noConn)
	h.article(false) // a fetched article resets
	if v := h.failed(noConn); v != healthGoOn {
		t.Fatalf("ErrNoConnection after a fetched article: %v, want healthGoOn", v)
	}
	h.answered() // 430 resets too
	h.failed(noConn)
	if v := h.failed(noConn); v != healthGoOn {
		t.Fatalf("second ErrNoConnection after a 430: %v, want healthGoOn", v)
	}
}

func TestRunHealthLocalCountsNothing(t *testing.T) {
	h := runHealth{limit: 3, record: true}
	for i := 0; i < 100; i++ {
		if v := h.failed(fmt.Errorf("%w: lookup", errDownloadLocal)); v != healthGoOn {
			t.Fatalf("local failure %d: %v", i, v)
		}
		if v := h.failed(fmt.Errorf("busy: %w", nntp.ErrPoolWaitTimeout)); v != healthGoOn {
			t.Fatalf("pool busy %d: %v", i, v)
		}
	}
	if h.completed != 0 || h.noConn != 0 || h.timeouts != 0 {
		t.Fatalf("local failures counted: %+v", h)
	}
}

func TestRunHealthTimeouts(t *testing.T) {
	timeout := fmt.Errorf("x: %w", nntp.ErrArticleTimeout)
	h := runHealth{limit: 5}
	for i := 1; i < 5; i++ {
		if v := h.failed(timeout); v != healthGoOn {
			t.Fatalf("timeout %d: %v", i, v)
		}
	}
	if v := h.failed(timeout); v != healthHung {
		t.Fatalf("fifth timeout: %v, want healthHung", v)
	}

	// record mode: timeouts never stop the run while the provider answers now and then
	h = runHealth{limit: 5, record: true}
	h.answered()
	for i := 0; i < 1000; i++ {
		if v := h.failed(timeout); v != healthGoOn {
			t.Fatalf("record mode, timeout %d after an answer: %v", i, v)
		}
	}
	// ... but a provider that answers nothing is stopped after downloadRecordSilentFactor x limit
	h = runHealth{limit: 5, record: true}
	for i := 1; i < downloadRecordSilentFactor*5; i++ {
		if v := h.failed(timeout); v != healthGoOn {
			t.Fatalf("record mode, timeout %d without any answer: %v", i, v)
		}
	}
	if v := h.failed(timeout); v != healthSilentRecord {
		t.Fatalf("record mode, timeout %d without any answer: %v, want healthSilentRecord", downloadRecordSilentFactor*5, v)
	}
}

// silentEnv is a fake provider whose articles 1..hungTo hang, with the range from 1 already
// stopped downloadStallRunsForRecord times (the next run is in record mode). MaxConns 2:
// limit 5, silent threshold downloadRecordSilentFactor x 5.
func silentEnv(t *testing.T, high, hungTo int64) (*dlFakeEnv, *dlFake, map[string]bool) {
	t.Helper()
	group := dlFakeNewGroup()
	hungIDs := make(map[string]bool)
	for n := int64(1); n <= hungTo; n++ {
		hungIDs[dlFakeMsgID(group, n)] = true
	}
	f := &dlFake{high: high, hungIDs: hungIDs}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.MaxConns = 2
		cfg.ReadTimeout = 500 * time.Millisecond
		cfg.ConnectTimeout = 5 * time.Second
	})
	for i := 0; i < downloadStallRunsForRecord; i++ {
		if _, err := e.pdb.RecordFetchStall(dlFakeProvider, group, 1, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return e, f, hungIDs
}

// silentCheckpoint checks the state after a record-mode run stopped by the silent threshold:
// the progress P moved past the part with outcomes (threshold - MaxConns <= P <= threshold,
// the items in flight are not passed), every hung id up to P is a retry row with 0 attempts,
// and the stall row is gone. It returns P.
func silentCheckpoint(t *testing.T, e *dlFakeEnv, err error) int64 {
	t.Helper()
	const maxConns = 2
	threshold := int64(downloadRecordSilentFactor * downloadConsecutiveLimit(maxConns))
	if !errors.Is(err, nntp.ErrArticleTimeout) {
		t.Fatalf("record-mode run against a silent provider: %v, want a stop wrapping nntp.ErrArticleTimeout", err)
	}
	p := e.progress()
	if p < threshold-maxConns || p > threshold {
		t.Fatalf("progress after the silent stop = %d, want %d..%d (the part with outcomes)", p, threshold-maxConns, threshold)
	}
	rows := e.dueRows()
	got := make(map[string]int)
	for _, r := range rows {
		got[r.MessageID] = r.Attempts + 1
	}
	for n := int64(1); n <= p; n++ {
		if a := got[dlFakeMsgID(e.group, n)]; a != 1 {
			t.Errorf("hung article %d (below the checkpoint %d) is not a retry row with 0 attempts (%d)", n, p, a-1)
		}
	}
	if int64(len(rows)) > threshold {
		t.Errorf("%d retry rows, want at most the %d tried", len(rows), threshold)
	}
	if n, err := e.pdb.FetchStalls(dlFakeProvider, e.group, 1); err != nil || n != 0 {
		t.Errorf("stall row after the checkpoint: %d, %v; want gone", n, err)
	}
	return p
}

// Record mode against a provider that hangs on everything: the run stops after the silent
// threshold, records the tried ids and moves the cursor past them (not the whole range);
// the next run (normal mode) stops for consecutive timeouts again and counts a stall at its
// new start.
func TestDLArtRecordModeHangAllAdvances(t *testing.T) {
	const high = 60
	e, f, _ := silentEnv(t, high, high)
	p := silentCheckpoint(t, e, e.run(1, high))
	if n := f.articles.Load(); n >= high {
		t.Errorf("%d ARTICLE commands: the run waited out the whole range of %d", n, high)
	}

	if err := e.run(p+1, high); !errors.Is(err, nntp.ErrArticleTimeout) {
		t.Fatalf("the run after the checkpoint: %v, want a stop for ARTICLE timeouts", err)
	}
	e.wantProgress(p)
	if n, err := e.pdb.FetchStalls(dlFakeProvider, e.group, p+1); err != nil || n != 1 {
		t.Fatalf("stalls at the new start %d: %d, %v; want 1", p+1, n, err)
	}
}

// A hung prefix longer than the silent threshold followed by healthy articles: the
// record-mode run passes the prefix part with outcomes, and the next run gets past the rest
// of the prefix and stores the healthy articles. Before, every record-mode run stopped at the
// same place and the range never moved.
func TestDLArtRecordModeHungPrefixPassed(t *testing.T) {
	const high, hungTo = 40, 22 // 22 > threshold 20: the stop comes before a healthy article
	e, _, hungIDs := silentEnv(t, high, hungTo)
	p := silentCheckpoint(t, e, e.run(1, high))

	// the rest of the prefix (at most hungTo-p < limit hung in a row) and the healthy part
	if err := e.run(p+1, high); err != nil {
		t.Fatalf("the run after the checkpoint: %v", err)
	}
	e.wantProgress(high)
	got := e.stored()
	if len(got) != high-hungTo {
		t.Errorf("%d stored, want the %d healthy articles", len(got), high-hungTo)
	}
	rows := e.dueRows()
	inRows := make(map[string]bool)
	for _, r := range rows {
		inRows[r.MessageID] = true
	}
	for id := range hungIDs {
		if !inRows[id] {
			t.Errorf("hung article %s is not a retry row", id)
		}
	}
	if len(rows) != len(hungIDs) {
		t.Errorf("%d retry rows, want the %d hung articles", len(rows), len(hungIDs))
	}
}

// A record-mode run that does not move the cursor (nothing listed in the range) keeps the
// stall row.
func TestDLArtRecordModeNoMoveKeepsStall(t *testing.T) {
	const high = 5
	group := dlFakeNewGroup()
	// GROUP reports up to 30, but only 1-5 exist: 10-20 is an empty interior range (221, no records)
	f := &dlFake{high: high, groupNumbers: func(_ int, g fakeserver.Group) fakeserver.Group { g.High = 30; return g }}
	e := dlFakeSetup(t, group, f, nil)
	const start, end = 10, 20
	for i := 0; i < downloadStallRunsForRecord; i++ {
		if _, err := e.pdb.RecordFetchStall(dlFakeProvider, group, start, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.run(start, end); err != nil && !errors.Is(err, ErrUpToDate) {
		t.Fatalf("DownloadArticles over an empty range: %v", err)
	}
	if n, err := e.pdb.FetchStalls(dlFakeProvider, group, start); err != nil || n != downloadStallRunsForRecord {
		t.Fatalf("stalls after a record-mode run that moved nothing: %d, %v; want %d", n, err, downloadStallRunsForRecord)
	}
}

// The retry pass's timeout count is reset only by a real upstream answer: a row whose article
// is already stored (no upstream contact) between hung ones does not reset it. Rows 1, 2, 4
// and 5 hang, 3 is stored: the pass stops after 1, 2 and 4 (3 timeouts in a row with no answer)
// and leaves 5 untried.
func TestRetryPassStoredRowIsNoAnswer(t *testing.T) {
	const high = 5
	group := dlFakeNewGroup()
	id := func(n int64) string { return dlFakeMsgID(group, n) }
	f := &dlFake{high: high, hungIDs: map[string]bool{id(1): true, id(2): true, id(4): true, id(5): true}}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.ReadTimeout = 500 * time.Millisecond
		cfg.ConnectTimeout = 5 * time.Second
	})
	// store article 3 through the retry pass itself
	if err := e.pdb.UpdateFetchProgress(dlFakeProvider, group, high, map[string]string{id(3): "seeded"}); err != nil {
		t.Fatal(err)
	}
	if err := e.proc.RetryFetchArticles(group, e.pdb, e.stop); err != nil {
		t.Fatalf("storing article 3: %v", err)
	}
	if got := e.stored(); got[id(3)] != 1 {
		t.Fatalf("article 3 not stored by the retry pass")
	}
	// all five rows in one checkpoint: the same next_attempt, so the pass takes them in id order
	seed := map[string]string{id(1): "seeded", id(2): "seeded", id(3): "seeded", id(4): "seeded", id(5): "seeded"}
	if err := e.pdb.UpdateFetchProgress(dlFakeProvider, group, high, seed); err != nil {
		t.Fatal(err)
	}
	if err := e.proc.RetryFetchArticles(group, e.pdb, e.stop); !errors.Is(err, nntp.ErrArticleTimeout) {
		t.Fatalf("RetryFetchArticles: %v, want a stop wrapping nntp.ErrArticleTimeout", err)
	}
	attempts := make(map[string]int)
	for _, r := range e.dueRows() {
		attempts[r.MessageID] = r.Attempts + 1
	}
	for _, c := range []struct {
		n    int64
		want int // attempts+1; 0: no row
	}{{1, 2}, {2, 2}, {3, 0}, {4, 2}, {5, 1}} {
		if got := attempts[id(c.n)]; got != c.want {
			t.Errorf("row %d: attempts+1 = %d, want %d (1, 2, 4 tried; 3 stored and gone; 5 untried)", c.n, got, c.want)
		}
	}
}

func TestRetryIntakeLocal(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("%w: history: busy", common.ErrIntakeTemporary), true},
		{fmt.Errorf("%w: no group database could be opened", common.ErrIntakeTemporary), true},
		{fmt.Errorf("%w: missing header", common.ErrIntakeRejected), false},
		{errors.New("parse error"), false},
		{nil, false},
	} {
		if got := retryIntakeLocal(c.err); got != c.want {
			t.Errorf("retryIntakeLocal(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
