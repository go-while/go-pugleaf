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

// Record mode against a provider that hangs on every article of the range: the run stops
// after downloadRecordSilentFactor x limit tries without an answer, keeps the progress,
// records nothing and keeps the stall row (record mode stays for the next run).
func TestDLArtRecordModeSilentProviderStops(t *testing.T) {
	const high = 30
	group := dlFakeNewGroup()
	hungIDs := make(map[string]bool)
	for n := int64(1); n <= high; n++ {
		hungIDs[dlFakeMsgID(group, n)] = true
	}
	f := &dlFake{high: high, hungIDs: hungIDs}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.ReadTimeout = 500 * time.Millisecond
		cfg.ConnectTimeout = 5 * time.Second
	})
	for i := 0; i < downloadStallRunsForRecord; i++ {
		if _, err := e.pdb.RecordFetchStall(dlFakeProvider, group, 1, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	err := e.run(1, high)
	if !errors.Is(err, nntp.ErrArticleTimeout) {
		t.Fatalf("record-mode run against a silent provider: %v, want a stop wrapping nntp.ErrArticleTimeout", err)
	}
	e.wantProgress(0)
	if rows := e.dueRows(); len(rows) != 0 {
		t.Fatalf("fetch_retries after the silent stop: %d rows, want none", len(rows))
	}
	if n, err := e.pdb.FetchStalls(dlFakeProvider, group, 1); err != nil || n != downloadStallRunsForRecord {
		t.Fatalf("stalls after the silent stop: %d, %v; want %d (kept)", n, err, downloadStallRunsForRecord)
	}
	if n := f.articles.Load(); n >= high {
		t.Errorf("%d ARTICLE commands: the run waited out the whole range of %d", n, high)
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
