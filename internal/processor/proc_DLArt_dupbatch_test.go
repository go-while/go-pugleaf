package processor

// The batched dupe check of DownloadArticles (plan fetcher-batched-dupcheck, wave 1): the feeder
// collects the listing of a range (a chunk of at most maxLines lines), checks all its
// message-ids with one lookup, then prepares and queues the items in listing order.
//
// Pinned here: one lookup per chunk with every message-id of it, before any item is prepared;
// stored ids go to the return queue as duplicates, the rest to the download queue, in listing
// order; a failed lookup queues nothing and fails the feeder; a stop while the listing is
// collected or between the lookup and the queueing queues nothing and keeps the XHDR reader
// unblocked; against the fake provider one lookup per range (a re-fetch of a stored range is
// all duplicates without an ARTICLE). The failed lookup of a whole run is
// proc_DLArt_dupbatch_fail_test.go.
//
// No wall-clock assertion: testWait (PUGLEAF_TEST_DEADLINE) is only a hang guard; the order is
// taken from channels and the calls the feeder makes.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// dupBatchFeeder runs feedDownloadRun with a recording lookup and prepare.
type dupBatchFeeder struct {
	xhdr    chan nntp.HeaderLine
	runDone chan struct{}
	stopped chan struct{}
	done    chan struct{}
	handed  atomic.Int64

	mu      sync.Mutex
	events  []string   // "lookup <n ids>" and "prepare <article number>", in call order
	lookups [][]string // the message-ids of every lookup call

	queued   int64 // valid after done
	complete bool  // valid after done
	err      error // valid after done
}

// dupBatchStart runs feedDownloadRun on fresh channels. lookup answers the dupe check (after
// the call is recorded); prepare builds a duplicate for a stored id and a download request
// carrying the message-id and article number otherwise. The caller closes f.xhdr.
func dupBatchStart(xhdrCap, maxLines int, returnQ, getQ chan *BatchItem, lookup func(f *dupBatchFeeder, msgids []string) (map[string]bool, error)) *dupBatchFeeder {
	f := &dupBatchFeeder{
		xhdr:    make(chan nntp.HeaderLine, xhdrCap),
		runDone: make(chan struct{}),
		stopped: make(chan struct{}),
		done:    make(chan struct{}),
	}
	recLookup := func(msgids []string) (map[string]bool, error) {
		f.mu.Lock()
		f.events = append(f.events, fmt.Sprintf("lookup %d", len(msgids)))
		f.lookups = append(f.lookups, slices.Clone(msgids))
		f.mu.Unlock()
		return lookup(f, msgids)
	}
	prepare := func(hdr nntp.HeaderLine, stored bool) *BatchItem {
		f.mu.Lock()
		f.events = append(f.events, fmt.Sprintf("prepare %d", hdr.ArticleNum))
		f.mu.Unlock()
		if stored {
			return &BatchItem{Error: errIsDuplicateError, ArticleNum: hdr.ArticleNum}
		}
		id := hdr.Value
		return &BatchItem{MessageID: &id, ArticleNum: hdr.ArticleNum, ReturnQ: returnQ}
	}
	go func() {
		defer close(f.done)
		f.queued, f.complete, f.err = feedDownloadRun(f.xhdr, f.runDone, f.stopped, returnQ, getQ, maxLines, recLookup, prepare, &f.handed)
	}()
	return f
}

// snapshot returns copies of the recorded events and lookups.
func (f *dupBatchFeeder) snapshot() ([]string, [][]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events), slices.Clone(f.lookups)
}

// dupBatchLine is listing line n with message-id id.
func dupBatchLine(n int64, id string) nntp.HeaderLine {
	return nntp.HeaderLine{ArticleNum: n, Value: id}
}

// dupBatchNums returns the article numbers of the items in q (drained), in queue order.
func dupBatchNums(q chan *BatchItem) []int64 {
	var nums []int64
	for len(q) > 0 {
		nums = append(nums, (<-q).ArticleNum)
	}
	return nums
}

// dupBatchWaitStopped fails unless ch is closed within testWait (a hang guard).
func dupBatchWaitStopped(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testWait):
		t.Fatalf("%s: not done within %v", what, testWait)
	}
}

// dupBatchFillXhdr sends n more lines to xhdr; every send must complete (the feeder keeps
// draining the channel after it stopped queueing, as XHdrStreamed needs).
func dupBatchFillXhdr(t *testing.T, xhdr chan nntp.HeaderLine, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case xhdr <- dupBatchLine(int64(1000+i), fmt.Sprintf("<late-%d@dupbatch.invalid>", i)):
		case <-time.After(testWait):
			t.Fatalf("xhdr send %d blocked: the feeder stopped draining the listing", i)
		}
	}
}

// One lookup for the whole listing, before any item is prepared; stored ids (also one listed
// twice) are duplicates on the return queue, the others go to the download queue in listing
// order. A message-id listed twice and not stored is queued twice, as with the per-id lookup
// (the first copy is not stored yet when the second is checked).
func TestDLArtDupBatchFeederOneLookupInOrder(t *testing.T) {
	stored := map[string]bool{"<a@dupbatch.invalid>": true, "<c@dupbatch.invalid>": true}
	lines := []nntp.HeaderLine{
		dupBatchLine(1, "<a@dupbatch.invalid>"),
		dupBatchLine(2, "<b@dupbatch.invalid>"),
		dupBatchLine(3, "<c@dupbatch.invalid>"),
		dupBatchLine(4, "<b@dupbatch.invalid>"),
		dupBatchLine(5, "<d@dupbatch.invalid>"),
		dupBatchLine(6, "<a@dupbatch.invalid>"),
	}
	returnQ := make(chan *BatchItem, 16)
	getQ := make(chan *BatchItem, 16)
	f := dupBatchStart(16, 1000, returnQ, getQ, func(_ *dupBatchFeeder, msgids []string) (map[string]bool, error) {
		out := make(map[string]bool)
		for _, id := range msgids {
			if stored[id] {
				out[id] = true
			}
		}
		return out, nil
	})
	for _, l := range lines {
		f.xhdr <- l
	}
	close(f.xhdr)
	dupBatchWaitStopped(t, f.done, "feeder")
	dupBatchWaitStopped(t, f.stopped, "stopped")
	if f.err != nil || !f.complete || f.queued != 3 || f.handed.Load() != 6 {
		t.Fatalf("err=%v complete=%v queued=%d handed=%d, want nil/true/3/6", f.err, f.complete, f.queued, f.handed.Load())
	}
	events, lookups := f.snapshot()
	wantEvents := []string{"lookup 6", "prepare 1", "prepare 2", "prepare 3", "prepare 4", "prepare 5", "prepare 6"}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("calls %q, want %q (one lookup of the whole listing, then prepare in listing order)", events, wantEvents)
	}
	var wantIDs []string
	for _, l := range lines {
		wantIDs = append(wantIDs, l.Value)
	}
	if len(lookups) != 1 || !slices.Equal(lookups[0], wantIDs) {
		t.Fatalf("lookups %q, want one with %q", lookups, wantIDs)
	}
	if got := dupBatchNums(getQ); !slices.Equal(got, []int64{2, 4, 5}) {
		t.Errorf("download queue %v, want [2 4 5] (the unstored ones, in listing order)", got)
	}
	var dups []int64
	for len(returnQ) > 0 {
		it := <-returnQ
		if !errors.Is(it.Error, errIsDuplicateError) {
			t.Errorf("return queue item %d: error %v, want the duplicate", it.ArticleNum, it.Error)
		}
		dups = append(dups, it.ArticleNum)
	}
	if !slices.Equal(dups, []int64{1, 3, 6}) {
		t.Errorf("duplicates %v, want [1 3 6]", dups)
	}
}

// A listing above maxLines is checked in chunks of maxLines: one lookup per chunk, each
// before the items of its chunk, the queue order is the listing order.
func TestDLArtDupBatchFeederChunks(t *testing.T) {
	returnQ := make(chan *BatchItem, 16)
	getQ := make(chan *BatchItem, 16)
	f := dupBatchStart(16, 3, returnQ, getQ, func(*dupBatchFeeder, []string) (map[string]bool, error) {
		return map[string]bool{}, nil
	})
	for n := int64(1); n <= 7; n++ {
		f.xhdr <- dupBatchLine(n, fmt.Sprintf("<%d@dupbatch.invalid>", n))
	}
	close(f.xhdr)
	dupBatchWaitStopped(t, f.done, "feeder")
	if f.err != nil || !f.complete || f.queued != 7 || f.handed.Load() != 7 {
		t.Fatalf("err=%v complete=%v queued=%d handed=%d, want nil/true/7/7", f.err, f.complete, f.queued, f.handed.Load())
	}
	events, _ := f.snapshot()
	want := []string{
		"lookup 3", "prepare 1", "prepare 2", "prepare 3",
		"lookup 3", "prepare 4", "prepare 5", "prepare 6",
		"lookup 1", "prepare 7",
	}
	if !slices.Equal(events, want) {
		t.Fatalf("calls %q, want %q", events, want)
	}
	if got := dupBatchNums(getQ); !slices.Equal(got, []int64{1, 2, 3, 4, 5, 6, 7}) {
		t.Errorf("download queue %v, want 1..7 in order", got)
	}
	if len(returnQ) != 0 {
		t.Errorf("return queue holds %d items, want 0", len(returnQ))
	}
}

// A failed lookup: no item of the chunk is prepared or queued, the feeder returns the error
// (not complete), closes stopped and keeps draining the listing until it closes.
func TestDLArtDupBatchFeederLookupFails(t *testing.T) {
	const xhdrCap = 4
	errLookup := errors.New("database is locked (injected)")
	returnQ := make(chan *BatchItem, 16)
	getQ := make(chan *BatchItem, 16)
	f := dupBatchStart(xhdrCap, 2, returnQ, getQ, func(*dupBatchFeeder, []string) (map[string]bool, error) {
		return nil, errLookup
	})
	f.xhdr <- dupBatchLine(1, "<1@dupbatch.invalid>")
	f.xhdr <- dupBatchLine(2, "<2@dupbatch.invalid>") // the chunk is full: the lookup runs
	dupBatchWaitStopped(t, f.stopped, "stopped after the failed lookup")
	dupBatchFillXhdr(t, f.xhdr, 3*xhdrCap)
	select {
	case <-f.done:
		t.Fatalf("feeder returned before the listing closed")
	default:
	}
	close(f.xhdr)
	dupBatchWaitStopped(t, f.done, "feeder after the listing closed")
	if !errors.Is(f.err, errLookup) || f.complete || f.queued != 0 || f.handed.Load() != 0 {
		t.Fatalf("err=%v complete=%v queued=%d handed=%d, want the lookup error/false/0/0", f.err, f.complete, f.queued, f.handed.Load())
	}
	events, _ := f.snapshot()
	if !slices.Equal(events, []string{"lookup 2"}) {
		t.Fatalf("calls %q, want only the failed lookup", events)
	}
	if len(returnQ) != 0 || len(getQ) != 0 {
		t.Fatalf("returnQ=%d getQ=%d after a failed lookup, want 0/0", len(returnQ), len(getQ))
	}
}

// runDone while the listing is collected: no lookup (the run closes the group DB after it),
// nothing queued, the listing is drained until it closes.
func TestDLArtDupBatchFeederStopWhileListing(t *testing.T) {
	const xhdrCap = 4
	returnQ := make(chan *BatchItem, 16)
	getQ := make(chan *BatchItem, 16)
	f := dupBatchStart(xhdrCap, 1000, returnQ, getQ, func(*dupBatchFeeder, []string) (map[string]bool, error) {
		return map[string]bool{}, nil
	})
	f.xhdr <- dupBatchLine(1, "<1@dupbatch.invalid>")
	close(f.runDone)
	dupBatchWaitStopped(t, f.stopped, "stopped after runDone")
	dupBatchFillXhdr(t, f.xhdr, 3*xhdrCap)
	close(f.xhdr)
	dupBatchWaitStopped(t, f.done, "feeder after the listing closed")
	if f.err != nil || f.complete || f.queued != 0 || f.handed.Load() != 0 {
		t.Fatalf("err=%v complete=%v queued=%d handed=%d, want nil/false/0/0", f.err, f.complete, f.queued, f.handed.Load())
	}
	if events, _ := f.snapshot(); len(events) != 0 {
		t.Fatalf("calls %q after runDone during the listing, want none", events)
	}
	if len(returnQ) != 0 || len(getQ) != 0 {
		t.Fatalf("returnQ=%d getQ=%d, want 0/0", len(returnQ), len(getQ))
	}
}

// runDone between the lookup and the queueing (closed by the lookup itself): no item is
// prepared or queued, the listing is drained until it closes.
func TestDLArtDupBatchFeederStopAfterLookup(t *testing.T) {
	const xhdrCap = 4
	returnQ := make(chan *BatchItem, 16)
	getQ := make(chan *BatchItem, 16)
	f := dupBatchStart(xhdrCap, 2, returnQ, getQ, func(f *dupBatchFeeder, _ []string) (map[string]bool, error) {
		close(f.runDone)
		return map[string]bool{}, nil
	})
	f.xhdr <- dupBatchLine(1, "<1@dupbatch.invalid>")
	f.xhdr <- dupBatchLine(2, "<2@dupbatch.invalid>")
	dupBatchWaitStopped(t, f.stopped, "stopped after runDone")
	dupBatchFillXhdr(t, f.xhdr, 3*xhdrCap)
	close(f.xhdr)
	dupBatchWaitStopped(t, f.done, "feeder after the listing closed")
	if f.err != nil || f.complete || f.queued != 0 || f.handed.Load() != 0 {
		t.Fatalf("err=%v complete=%v queued=%d handed=%d, want nil/false/0/0", f.err, f.complete, f.queued, f.handed.Load())
	}
	if events, _ := f.snapshot(); !slices.Equal(events, []string{"lookup 2"}) {
		t.Fatalf("calls %q, want only the lookup (no prepare after runDone)", events)
	}
	if len(returnQ) != 0 || len(getQ) != 0 {
		t.Fatalf("returnQ=%d getQ=%d, want 0/0", len(returnQ), len(getQ))
	}
}

// Against the fake provider: every range is checked with one lookup of all its message-ids.
// A re-fetch of a stored range is all duplicates (no ARTICLE) and moves the progress; a range
// over stored and new articles fetches only the new ones.
func TestDLArtDupBatchOneLookupPerRange(t *testing.T) {
	const high = 1500
	group := dlFakeNewGroup()
	e := dlFakeSetup(t, group, &dlFake{high: high}, nil)
	logs := postCommitCaptureLog(t)

	var mu sync.Mutex
	var sizes []int // message-ids per lookup call
	prev := downloadLookupMsgIds
	downloadLookupMsgIds = func(groupDB *database.GroupDB, msgids []string) (map[string]bool, error) {
		mu.Lock()
		sizes = append(sizes, len(msgids))
		mu.Unlock()
		return prev(groupDB, msgids)
	}
	t.Cleanup(func() { downloadLookupMsgIds = prev })
	lookupSizes := func() []int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(sizes)
	}

	// 1. a new range: one lookup of its 1000 ids, all fetched
	if err := e.run(1, 1000); err != nil {
		t.Fatalf("DownloadArticles 1-1000: %v", err)
	}
	if got := lookupSizes(); !slices.Equal(got, []int{1000}) {
		t.Fatalf("lookups (ids per call) after 1-1000: %v, want [1000]", got)
	}
	if n := e.srv.Count("ARTICLE"); n != 1000 {
		t.Fatalf("ARTICLE commands = %d, want 1000", n)
	}
	e.wantStoredRange(1, 1000)
	e.wantProgress(1000)

	// 2. the same range again (a reset cursor): one lookup, all duplicates, no ARTICLE
	if err := e.pdb.UpdateProgress(dlFakeProvider, group, 0); err != nil {
		t.Fatalf("reset progress: %v", err)
	}
	if err := e.run(1, 1000); err != nil {
		t.Fatalf("DownloadArticles 1-1000 again: %v", err)
	}
	if got := lookupSizes(); !slices.Equal(got, []int{1000, 1000}) {
		t.Fatalf("lookups (ids per call) after the re-fetch: %v, want [1000 1000]", got)
	}
	if n := e.srv.Count("ARTICLE"); n != 1000 {
		t.Fatalf("ARTICLE commands = %d after the re-fetch of a stored range, want still 1000", n)
	}
	e.wantStoredRange(1, 1000)
	e.wantProgress(1000)
	// every duplicate is counted before the run ends (the run's summary line), not only the
	// ones received before the feeder's release
	if want := "processed 1000 articles [gotQueued=-1] (dups: 1000, gots: 0,"; !strings.Contains(logs.String(), want) {
		t.Errorf("the re-fetch's summary line does not count all duplicates: no %q in the log", want)
	}

	// 3. stored and new articles: one lookup of the 600 ids, only the 500 new ones fetched
	if err := e.run(901, high); err != nil {
		t.Fatalf("DownloadArticles 901-%d: %v", high, err)
	}
	if got := lookupSizes(); !slices.Equal(got, []int{1000, 1000, 600}) {
		t.Fatalf("lookups (ids per call) after 901-%d: %v, want [1000 1000 600]", high, got)
	}
	if n := e.srv.Count("ARTICLE"); n != high {
		t.Fatalf("ARTICLE commands = %d, want %d (only the new articles fetched)", n, high)
	}
	e.wantStoredRange(1, high)
	e.wantProgress(high)
}
