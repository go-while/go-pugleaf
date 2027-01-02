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
	"io"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

func TestRunHealthReusedIsNoAnswer(t *testing.T) {
	hung := fmt.Errorf("x: %w", nntp.ErrArticleTimeout)
	h := runHealth{limit: 3}
	h.failed(hung)
	h.article(true) // a reused crosspost: no reset
	h.failed(hung)
	h.article(true)
	if v := h.failed(hung); v != healthHung {
		t.Fatalf("third timeout with only reused articles in between: %v, want healthHung", v)
	}

	h = runHealth{limit: 3}
	h.failed(hung)
	h.failed(hung)
	h.article(false) // a fetched article resets
	if v := h.failed(hung); v != healthGoOn {
		t.Fatalf("timeout after a fetched article: %v, want healthGoOn", v)
	}
	h.answered() // 430 resets too
	h.failed(hung)
	if v := h.failed(hung); v != healthGoOn {
		t.Fatalf("second timeout after a 430: %v, want healthGoOn", v)
	}
}

// An article that could not be asked for ends the run at once: the progress must not pass it.
func TestRunHealthNoConnection(t *testing.T) {
	h := runHealth{limit: 3}
	h.answered()
	if v := h.failed(fmt.Errorf("x: %w", nntp.ErrNoConnection)); v != healthOutage {
		t.Fatalf("first ErrNoConnection after an answer: %v, want healthOutage", v)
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
	if h.completed != 0 || h.broken != 0 {
		t.Fatalf("local failures counted: %+v", h)
	}
}

func TestRunHealthTimeouts(t *testing.T) {
	t.Run("hangs", func(t *testing.T) { runHealthBroken(t, nntp.ErrArticleTimeout) })
	t.Run("hangs up", func(t *testing.T) { runHealthBroken(t, io.EOF) })
}

func runHealthBroken(t *testing.T, broke error) {
	timeout := fmt.Errorf("x: %w", broke)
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
	return silentEnvWith(t, high, func(group string, f *dlFake) {
		f.hungIDs = make(map[string]bool)
		for n := int64(1); n <= hungTo; n++ {
			f.hungIDs[dlFakeMsgID(group, n)] = true
		}
	}, nil)
}

// silentEnvWith is silentEnv with the faults set by setup (on the new group's fake) and the
// backend config changed by tune (after the defaults: MaxConns 2, ReadTimeout 500 ms).
func silentEnvWith(t *testing.T, high int64, setup func(group string, f *dlFake), tune func(cfg *nntp.BackendConfig)) (*dlFakeEnv, *dlFake, map[string]bool) {
	t.Helper()
	group := dlFakeNewGroup()
	f := &dlFake{high: high}
	setup(group, f)
	hungIDs := f.hungIDs
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.MaxConns = 2
		cfg.ReadTimeout = 500 * time.Millisecond
		cfg.ConnectTimeout = 5 * time.Second
		if tune != nil {
			tune(cfg)
		}
	})
	for i := 0; i < downloadStallRunsForRecord; i++ {
		if _, err := e.pdb.RecordFetchStall(dlFakeProvider, group, 1, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return e, f, hungIDs
}

// silentCheckpoint checks the state after a record-mode run from 1 stopped by the silent
// threshold (silentCheckpointFrom).
func silentCheckpoint(t *testing.T, e *dlFakeEnv, err error) int64 {
	t.Helper()
	return silentCheckpointFrom(t, e, err, 1)
}

// silentCheckpointFrom checks the state after a record-mode run from start stopped by the
// silent threshold: the progress P moved past the part with outcomes (start-1 + threshold -
// MaxConns <= P <= start-1 + threshold + MaxConns: the items in flight at the stop finish and
// are counted, the queued ones are skipped), every hung id from start up to P is a retry row
// with 0 attempts, the stall row of start is gone and the rest starts in record mode (a stall
// row at P+1 with downloadStallRunsForRecord stops). It returns P.
func silentCheckpointFrom(t *testing.T, e *dlFakeEnv, err error, start int64) int64 {
	t.Helper()
	const maxConns = 2
	threshold := int64(downloadRecordSilentFactor * downloadConsecutiveLimit(maxConns))
	if !errors.Is(err, nntp.ErrArticleTimeout) {
		t.Fatalf("record-mode run against a silent provider: %v, want a stop wrapping nntp.ErrArticleTimeout", err)
	}
	p := e.progress()
	lo, hi := start-1+threshold-maxConns, start-1+threshold+maxConns
	if p < lo || p > hi {
		t.Fatalf("progress after the silent stop = %d, want %d..%d (the part with outcomes)", p, lo, hi)
	}
	if n, err := e.pdb.FetchStalls(dlFakeProvider, e.group, p+1); err != nil || n != downloadStallRunsForRecord {
		t.Errorf("stall row of the rest at %d: %d, %v; want %d (record mode at once)", p+1, n, err, downloadStallRunsForRecord)
	}
	rows := e.dueRows()
	got := make(map[string]int)
	for _, r := range rows {
		got[r.MessageID] = r.Attempts + 1
	}
	for n := start; n <= p; n++ {
		if a := got[dlFakeMsgID(e.group, n)]; a != 1 {
			t.Errorf("hung article %d (below the checkpoint %d) is not a retry row with 0 attempts (%d)", n, p, a-1)
		}
	}
	for n := hi + 1; n <= hi+20; n++ { // never tried: the queued items were skipped
		if got[dlFakeMsgID(e.group, n)] != 0 {
			t.Errorf("article %d (after the last one tried, %d) is a retry row", n, hi)
		}
	}
	if n, err := e.pdb.FetchStalls(dlFakeProvider, e.group, start); err != nil || n != 0 {
		t.Errorf("stall row of %d after the checkpoint: %d, %v; want gone", start, n, err)
	}
	return p
}

// Record mode against a provider that hangs on everything: the run stops after the silent
// threshold, records the tried ids and moves the cursor past them (not the whole range); the
// rest stays in record mode, so the next run passes the next chunk the same way at once.
func TestDLArtRecordModeHangAllAdvances(t *testing.T) {
	const high = 100
	e, f, _ := silentEnv(t, high, high)
	p := silentCheckpoint(t, e, e.run(1, high))
	if n := f.articles.Load(); n >= high {
		t.Errorf("%d ARTICLE commands: the run waited out the whole range of %d", n, high)
	}
	p2 := silentCheckpointFrom(t, e, e.run(p+1, high), p+1)
	if p2 <= p {
		t.Fatalf("the second record-mode run did not advance: %d after %d", p2, p)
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

	// the rest of the prefix and the healthy part, in record mode (the stall row at p+1)
	if err := e.run(p+1, high); err != nil {
		t.Fatalf("the run after the checkpoint: %v", err)
	}
	e.wantProgress(high)
	if n, err := e.pdb.FetchStalls(dlFakeProvider, e.group, p+1); err != nil || n != 0 {
		t.Errorf("stall row of %d after the completed run: %d, %v; want gone", p+1, n, err)
	}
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

// silentNoPass checks a record-mode run stopped by the silent threshold that may pass nothing:
// the cursor stays at 0 and the tried ids are retry rows with 0 attempts.
func silentNoPass(t *testing.T, e *dlFakeEnv, err error) {
	t.Helper()
	if !errors.Is(err, nntp.ErrArticleTimeout) {
		t.Fatalf("record-mode run against a silent provider: %v, want a stop wrapping nntp.ErrArticleTimeout", err)
	}
	e.wantProgress(0)
	rows := e.dueRows()
	if len(rows) == 0 {
		t.Fatal("no retry rows: the tried ids were not recorded")
	}
	for _, r := range rows {
		if r.Attempts != 0 {
			t.Errorf("retry %s has %d attempts, want 0", r.MessageID, r.Attempts)
		}
	}
}

// An XHDR reply out of order (101-400, then 1-100; the high part hangs, the low part is
// healthy and not even handed out at the silent stop: more than the download queue's 128
// items come before it) must not let the checkpoint pass 1-100: the complete listing names
// 1 without an outcome, so the cursor stays below 1 and the tried ids are rows. Before (an
// ascending listing assumed), the checkpoint passed 1-100 unfetched.
func TestDLArtRecordModeUnorderedListingPassesNothing(t *testing.T) {
	const high, split = 400, 100
	e, _, _ := silentEnvWith(t, high, func(group string, f *dlFake) {
		f.hungIDs = make(map[string]bool)
		for n := int64(split + 1); n <= high; n++ {
			f.hungIDs[dlFakeMsgID(group, n)] = true
		}
		f.xhdrOrder = func(nums []int64) []int64 {
			var hi, lo []int64
			for _, n := range nums {
				if n > split {
					hi = append(hi, n)
				} else {
					lo = append(lo, n)
				}
			}
			return append(hi, lo...)
		}
	}, nil)
	silentNoPass(t, e, e.run(1, high))
}

// With the complete listing known its order does not matter: a listing out of order whose
// low numbers all get their outcome (2, 1, 3, 4, ..., all hanging) is checkpointed like an
// ordered one.
func TestDLArtRecordModeUnorderedListingCheckpoints(t *testing.T) {
	const high = 60
	e, _, _ := silentEnvWith(t, high, func(group string, f *dlFake) {
		f.hungIDs = make(map[string]bool)
		for n := int64(1); n <= high; n++ {
			f.hungIDs[dlFakeMsgID(group, n)] = true
		}
		f.xhdrOrder = func(nums []int64) []int64 {
			if len(nums) > 1 {
				nums[0], nums[1] = nums[1], nums[0] // 2, 1, 3, ...
			}
			return nums
		}
	}, nil)
	silentCheckpoint(t, e, e.run(1, high))
}

// A complete listing with a dropped reply line (the record of article 5 malformed) gets no
// partial checkpoint either: article 5 has no outcome and no retry row, and a checkpoint past
// the tried part (about 20) would pass it unfetched. Nothing is passed.
func TestDLArtRecordModeDroppedLinePassesNothing(t *testing.T) {
	const high = 60
	e, _, _ := silentEnvWith(t, high, func(group string, f *dlFake) {
		f.hungIDs = make(map[string]bool)
		for n := int64(1); n <= high; n++ {
			f.hungIDs[dlFakeMsgID(group, n)] = true
		}
		f.xhdrLines = func(lines []string) []string {
			for i, l := range lines {
				if strings.HasPrefix(l, "5 ") {
					lines[i] = "x" + l // no article number: dropped by the client
				}
			}
			return lines
		}
	}, nil)
	silentNoPass(t, e, e.run(1, high))
	for _, r := range e.dueRows() {
		if r.MessageID == dlFakeMsgID(e.group, 5) {
			t.Errorf("article 5 (its line dropped, never requested) is a retry row")
		}
	}
}

// The hold is for lines without a known number only: a record outside the range (99 for
// 1-70) names its number and cannot stand for one below the checkpoint, so the record-mode
// run passes the part with outcomes as usual; a malformed extra line holds it.
func TestDLArtRecordModeOutOfRangeLineCheckpoints(t *testing.T) {
	const high, last = 60, 70 // GROUP reports 70, 61-70 do not exist
	for _, tc := range []struct {
		name  string
		extra string
		pass  bool
	}{
		{"out-of-range-record", "99 <outside@record.invalid>", true},
		{"malformed-line", "abc <malformed@record.invalid>", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _, _ := silentEnvWith(t, last, func(group string, f *dlFake) {
				f.st = dlFakeStore(group, high)
				f.groupNumbers = func(_ int, g fakeserver.Group) fakeserver.Group { g.High = last; return g }
				f.hungIDs = make(map[string]bool)
				for n := int64(1); n <= high; n++ {
					f.hungIDs[dlFakeMsgID(group, n)] = true
				}
				f.xhdrLines = func(lines []string) []string {
					if len(lines) == 0 {
						return lines
					}
					return append(lines, tc.extra)
				}
			}, nil)
			err := e.run(1, last)
			if tc.pass {
				silentCheckpoint(t, e, err)
			} else {
				silentNoPass(t, e, err)
			}
		})
	}
}

// A record of the range named only in the reply to a later window: the first reply (1-60)
// stops at 30 without article 5 (a capped reply), the re-ask 31-60 names 5 in place of 60.
// 5 is inside the listed range but outside the window that named it, so it is dropped and
// never listed in its own window; the record-mode checkpoint stays below it (at most 4)
// instead of passing it with the tried part (about 20).
func TestDLArtRecordModeMisplacedRecordHoldsCheckpoint(t *testing.T) {
	const high = 60
	e, _, _ := silentEnvWith(t, high, func(group string, f *dlFake) {
		f.hungIDs = make(map[string]bool)
		for n := int64(1); n <= high; n++ {
			f.hungIDs[dlFakeMsgID(group, n)] = true
		}
		f.xhdrLines = func(lines []string) []string {
			switch {
			case len(lines) > 0 && strings.HasPrefix(lines[0], "1 "): // the first window: 1-30 without 5
				var out []string
				for _, l := range lines {
					var n int64
					if _, err := fmt.Sscanf(l, "%d ", &n); err == nil && n <= 30 && n != 5 {
						out = append(out, l)
					}
				}
				return out
			case len(lines) > 0 && strings.HasPrefix(lines[0], "31 "): // the re-ask: 5 in place of 60
				for i, l := range lines {
					if strings.HasPrefix(l, "60 ") {
						lines[i] = "5 " + dlFakeMsgID(group, 5)
					}
				}
			}
			return lines
		}
	}, nil)
	err := e.run(1, high)
	if !errors.Is(err, nntp.ErrArticleTimeout) {
		t.Fatalf("record-mode run against a silent provider: %v, want a stop wrapping nntp.ErrArticleTimeout", err)
	}
	if p := e.progress(); p > 4 {
		t.Fatalf("progress after the silent stop = %d, want at most 4 (below the misplaced article 5)", p)
	}
	for _, r := range e.dueRows() {
		if r.MessageID == dlFakeMsgID(e.group, 5) {
			t.Errorf("article 5 (never listed in its window) is a retry row")
		}
	}
}

// A listing that names a number twice gets no partial checkpoint: nothing is passed.
func TestDLArtRecordModeDuplicateListingPassesNothing(t *testing.T) {
	const high = 60
	e, _, _ := silentEnvWith(t, high, func(group string, f *dlFake) {
		f.hungIDs = make(map[string]bool)
		for n := int64(1); n <= high; n++ {
			f.hungIDs[dlFakeMsgID(group, n)] = true
		}
		f.xhdrOrder = func(nums []int64) []int64 {
			out := make([]int64, 0, len(nums)+1)
			for _, n := range nums {
				out = append(out, n)
				if n == 5 {
					out = append(out, 5) // listed twice
				}
			}
			return out
		}
	}, nil)
	silentNoPass(t, e, e.run(1, high))
}

// A slow first article (a reply that drips until its total ARTICLE deadline) with fast
// failures behind it: the silent threshold is reached while article 1 is still in flight. The
// run drains, article 1 ends at its deadline as a recorded failure, and the cursor passes it.
// Before, the checkpoint stopped below article 1 and every record-mode run repeated that.
func TestDLArtRecordModeSlowFirstArticlePassed(t *testing.T) {
	const high = 60
	var slowID string
	e, f, _ := silentEnvWith(t, high, func(group string, f *dlFake) {
		slowID = dlFakeMsgID(group, 1)
		f.dripIDs = map[string]bool{slowID: true}
		f.dripEvery = 50 * time.Millisecond
		f.failIDs = make(map[string]bool)
		for n := int64(2); n <= high; n++ {
			f.failIDs[dlFakeMsgID(group, n)] = true
		}
	}, func(cfg *nntp.BackendConfig) {
		cfg.ReadTimeout = 10 * testWait // the drip never trips the per-Read deadline
		cfg.ArticleTimeout = 3 * time.Second
	})
	err := e.run(1, high)
	if err == nil {
		t.Fatal("record-mode run against a provider that answers nothing returned nil")
	}
	p := e.progress()
	if p < 1 {
		t.Fatalf("progress after the silent stop = %d: the cursor did not pass the slow first article", p)
	}
	rows := e.dueRows()
	inRows := make(map[string]bool)
	for _, r := range rows {
		inRows[r.MessageID] = true
	}
	if !inRows[slowID] {
		t.Errorf("the slow first article %s is not a retry row", slowID)
	}
	for n := int64(1); n <= p; n++ {
		if id := dlFakeMsgID(e.group, n); !inRows[id] {
			t.Errorf("article %d below the checkpoint %d is not a retry row", n, p)
		}
	}
	waitCount(t, "dripping connections closed by the client", f.dripClosed.Load, 1)
}

// While the run drains after a silent stop, an item that finds no connection has no outcome: it
// gets no row and the checkpoint stays below it. Article 1 drips (in flight at the stop), 2-60
// answer 503 at once; every ARTICLE dials (IdleExpire), and from connection 23 on (XHDR + 21
// articles before it) the provider refuses. The silent stop comes with article 21; article 22
// is then refused (or skipped), and so is article 1 when it is asked for again: the cursor
// stays, and neither is a row.
func TestDLArtRecordModeDrainRefusedIsNoOutcome(t *testing.T) {
	const high = 60
	var slowID string
	e, _, _ := silentEnvWith(t, high, func(group string, f *dlFake) {
		slowID = dlFakeMsgID(group, 1)
		f.dripIDs = map[string]bool{slowID: true}
		f.dripEvery = 50 * time.Millisecond
		f.failIDs = make(map[string]bool)
		for n := int64(2); n <= high; n++ {
			f.failIDs[dlFakeMsgID(group, n)] = true
		}
		f.refuseFrom = 23
	}, func(cfg *nntp.BackendConfig) {
		cfg.IdleExpire = time.Nanosecond // every ARTICLE dials
		cfg.ReadTimeout = 10 * testWait
		cfg.ArticleTimeout = 3 * time.Second
	})
	if err := e.run(1, high); err == nil || !strings.Contains(err.Error(), "record mode") {
		t.Fatalf("record-mode run against a provider that answers nothing: %v", err)
	}
	e.wantProgress(0)
	rows := e.dueRows()
	if len(rows) == 0 {
		t.Error("the failures before the silent stop are no retry rows")
	}
	for _, r := range rows {
		if r.MessageID == slowID || r.MessageID == dlFakeMsgID(e.group, 22) {
			t.Errorf("%s (refused while draining) is a retry row", r.MessageID)
		}
	}
}

// A record-mode run that does not move the cursor (the range listed nothing but a reply line
// was dropped, so it is not shown empty) keeps the stall row. A record-mode run over a range
// listed completely empty moves the cursor past it, and the stall row goes with it
// (fetcher-empty-gap: the range is done).
func TestDLArtRecordModeNoMoveKeepsStall(t *testing.T) {
	const high = 5
	const start, end = 10, 20
	for _, tc := range []struct {
		name      string
		reply     []string // XHDR reply for 10-20; nil: the store's (221, no records)
		progress  int64
		wantStall int
	}{
		{"dropped-line-no-move", []string{"221 message-id fields follow", "abc <bad@stall.invalid>", "."}, 0, downloadStallRunsForRecord},
		{"empty-range-moves", nil, end, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := dlFakeNewGroup()
			// GROUP reports up to 30, but only 1-5 exist: 10-20 is an empty interior range
			f := &dlFake{high: high, groupNumbers: func(_ int, g fakeserver.Group) fakeserver.Group { g.High = 30; return g }}
			if tc.reply != nil {
				f.xhdrReply = map[string][]string{"message-id 10-20": tc.reply}
			}
			e := dlFakeSetup(t, group, f, nil)
			for i := 0; i < downloadStallRunsForRecord; i++ {
				if _, err := e.pdb.RecordFetchStall(dlFakeProvider, group, start, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.run(start, end); err != nil && !errors.Is(err, ErrUpToDate) {
				t.Fatalf("DownloadArticles over an empty range: %v", err)
			}
			e.wantProgress(tc.progress)
			if n, err := e.pdb.FetchStalls(dlFakeProvider, group, start); err != nil || n != tc.wantStall {
				t.Fatalf("stalls after the record-mode run: %d, %v; want %d", n, err, tc.wantStall)
			}
		})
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
