package main

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/nntp"
)

func TestArticlesPerGroupFlag(t *testing.T) {
	for _, c := range []struct {
		n       int
		set     bool
		want    int64
		wantErr bool
	}{
		{0, false, 1000, false},   // not given: -max-batch, one range per run
		{0, true, 0, false},       // 0: until caught up
		{2500, true, 2500, false}, // several ranges
		{500, true, 500, false},   // caps the one range
		{-1, true, 0, true},       // refused
	} {
		got, err := articlesPerGroup(c.n, c.set, 1000)
		if (err != nil) != c.wantErr || (err == nil && got != c.want) {
			t.Errorf("articlesPerGroup(%d, set=%t, 1000) = %d, %v; want %d (error %t)", c.n, c.set, got, err, c.want, c.wantErr)
		}
	}
}

// pgRanges plays a run of one group through capFirstRange and nextGroupRange as the fetcher
// does: every range completes (the cursor moves to its end). It returns the ranges.
func pgRanges(first, last, perGroup, maxBatch int64) []string {
	start := first
	end := min(start+maxBatch-1, last)
	end = capFirstRange(start, end, perGroup)
	var out []string
	var covered int64
	for {
		out = append(out, fmt.Sprintf("%d-%d", start, end))
		var ok bool
		start, end, covered, ok = nextGroupRange(start, end, last, covered, perGroup, maxBatch)
		if !ok || len(out) > 100 {
			return out
		}
	}
}

func TestNextGroupRange(t *testing.T) {
	for _, c := range []struct {
		name                     string
		first, last, perGroup, b int64
		want                     []string
	}{
		{"unset = max-batch: one range", 1, 5000, 1000, 1000, []string{"1-1000"}},
		{"2500 with max-batch 1000: three ranges", 1, 5000, 2500, 1000, []string{"1-1000", "1001-2000", "2001-2500"}},
		{"500 with max-batch 1000: one range of 500", 1, 5000, 500, 1000, []string{"1-500"}},
		{"0: until caught up", 1, 2345, 0, 1000, []string{"1-1000", "1001-2000", "2001-2345"}},
		{"budget above the backlog: until caught up", 101, 1200, 5000, 500, []string{"101-600", "601-1100", "1101-1200"}},
		{"caught up in the first range", 1, 7, 0, 1000, []string{"1-7"}},
	} {
		if got := pgRanges(c.first, c.last, c.perGroup, c.b); !slices.Equal(got, c.want) {
			t.Errorf("%s: ranges %v, want %v", c.name, got, c.want)
		}
	}

	// the cursor did not pass the range start (nothing stored, a held-back range, the -1 of a
	// date rescan that found nothing): no next range, whatever the budget
	for _, cursor := range []int64{-1, 0, 1000} {
		if _, _, _, ok := nextGroupRange(1001, cursor, 5000, 1000, 0, 1000); ok {
			t.Errorf("cursor %d before the range start 1001: a next range was planned", cursor)
		}
	}
	// a range cut short (XHDR continuation limit at 1500 of 1001-2000) counts what it passed
	s, e, cov, ok := nextGroupRange(1001, 1500, 5000, 1000, 2500, 1000)
	if !ok || s != 1501 || e != 2500 || cov != 1500 {
		t.Errorf("after a short range: %d-%d covered %d ok %t; want 1501-2500 covered 1500", s, e, cov, ok)
	}
}

func pgInfo(name string, n int) *nntp.GroupInfo {
	return &nntp.GroupInfo{Name: name, FetchStart: int64(n), FetchEnd: int64(n)}
}

// guarded runs f in a goroutine and fails the test with a clear message if f has not returned
// within routeE2EWait (a hang guard only, no timing assert). What f wrote is safe to read once
// guarded returned; f may use t.Errorf, not t.Fatal.
func guarded(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(routeE2EWait): // hang guard only
		t.Fatalf("%s did not return (hang guard)", what)
	}
}

// parkedNextGroup starts nextGroup(todo, stop) in a goroutine on an open, unbuffered, empty
// todo and returns once that call is known to have been parked in nextGroup's blocking select:
// todo is received only there, so the nil sent here is taken only by a call blocked in that
// select waiting on the empty todo. nextGroup skips the nil; with todo open and empty and stop
// open, its only way on is to wait in that select again. The call's result arrives on the
// returned channel.
//
// Go cannot observe "parked right now" without runtime internals or a production hook (and a
// hook called just before the select would leave the same gap), so this handshake is the
// deterministic form: the call was blocked on the empty todo before the test acts, and has
// nothing left to do but wait.
func parkedNextGroup(t *testing.T, todo chan *nntp.GroupInfo, stop <-chan struct{}) <-chan bool {
	t.Helper()
	ended := make(chan bool, 1)
	go func() {
		_, ok := nextGroup(todo, stop)
		ended <- ok
	}()
	select {
	case todo <- nil:
	case ok := <-ended:
		t.Fatalf("nextGroup on an open, empty todo returned (ok %t) instead of waiting", ok)
	case <-time.After(routeE2EWait): // hang guard only
		t.Fatal("nextGroup never waited on the open, empty todo (hang guard)")
	}
	return ended
}

// waitEnded waits (hang guard only) for a parkedNextGroup call to return and wants false.
func waitEnded(t *testing.T, ended <-chan bool, what string) {
	t.Helper()
	select {
	case ok := <-ended:
		if ok {
			t.Fatalf("%s: nextGroup returned a group, want the end", what)
		}
	case <-time.After(routeE2EWait): // hang guard only
		t.Fatalf("%s: nextGroup did not return (hang guard)", what)
	}
}

// nextGroup hands out the queued groups in todo order, skips a nil entry, and ends once todo
// is closed and drained; a call blocked on an open, empty todo ends when todo is closed.
func TestGroupWorkOrder(t *testing.T) {
	todo := make(chan *nntp.GroupInfo, 3)
	todo <- pgInfo("a", 1)
	todo <- nil
	todo <- pgInfo("b", 1)
	close(todo)
	stop := make(chan struct{})
	var order []string
	guarded(t, "nextGroup over a closed todo", func() {
		for {
			gi, ok := nextGroup(todo, stop)
			if !ok {
				return
			}
			order = append(order, gi.Name)
		}
	})
	if want := []string{"a", "b"}; !slices.Equal(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}

	// blocked first (handshake), then todo is closed: todo is received only in the blocking
	// select, so the close is seen there
	open := make(chan *nntp.GroupInfo)
	ended := parkedNextGroup(t, open, stop)
	close(open)
	waitEnded(t, ended, "todo closed while nextGroup waited on it")
}

// A closed stop ends nextGroup at once, also with groups still queued on todo (a shutdown takes
// no further group), and ends a call that was parked on an open, empty todo. Which check sees the
// stop (the one before the blocking select or the select itself) depends on scheduling, so this
// does not prove on its own that the select's stop case wakes a blocked call; the todo-close case
// in TestGroupWorkOrder has no such gap.
func TestGroupWorkStop(t *testing.T) {
	todo := make(chan *nntp.GroupInfo, 1)
	todo <- pgInfo("a", 1)
	stop := make(chan struct{})
	close(stop)
	guarded(t, "nextGroup after stop", func() {
		if gi, ok := nextGroup(todo, stop); ok {
			t.Errorf("nextGroup after stop = %v, want the end", gi)
		}
	})

	// blocked first (handshake), then stop is closed: the call had been waiting on the empty
	// todo and its only way on is the stop (seen by the check before the select or in it)
	stop2 := make(chan struct{})
	ended := parkedNextGroup(t, make(chan *nntp.GroupInfo), stop2)
	close(stop2)
	waitEnded(t, ended, "stop closed while nextGroup waited on an open, empty todo")
}

// Many download workers started as runPass starts them (startDownloadWorkers), groups with
// several ranges each, todo fed while they run: every range is fetched once, a group never by
// two workers at once, its ranges in order, every worker ends and calls exited once (run with
// -race).
func TestGroupWorkConcurrent(t *testing.T) {
	const workers, groups, ranges = 8, 50, 4
	todo := make(chan *nntp.GroupInfo, 2)
	stop := make(chan struct{})
	var mu sync.Mutex
	busy := make(map[string]bool)
	seen := make(map[string][]int64)
	var errs []string
	exits := 0
	var wg sync.WaitGroup
	startDownloadWorkers(workers, &wg, todo, stop, func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
		mu.Lock()
		if busy[gi.Name] {
			errs = append(errs, gi.Name+" fetched by two workers at once")
		}
		busy[gi.Name] = true
		seen[gi.Name] = append(seen[gi.Name], gi.FetchStart)
		mu.Unlock()
		var next *nntp.GroupInfo
		if gi.FetchStart < ranges {
			next = pgInfo(gi.Name, int(gi.FetchStart)+1)
		}
		mu.Lock()
		busy[gi.Name] = false
		mu.Unlock()
		return next, false
	}, func() {
		mu.Lock()
		exits++
		mu.Unlock()
	})
	// the producer (the check workers' part) and the workers' end under one hang guard: workers
	// that stop taking groups block the producer on the small todo
	guarded(t, "feeding todo and ending the download workers", func() {
		for g := 0; g < groups; g++ {
			todo <- pgInfo(fmt.Sprintf("g%02d", g), 1)
		}
		close(todo)
		wg.Wait()
	})
	if len(errs) > 0 {
		t.Fatal(errs[0])
	}
	if exits != workers {
		t.Fatalf("exited called %d times, want %d", exits, workers)
	}
	if len(seen) != groups {
		t.Fatalf("%d groups fetched, want %d", len(seen), groups)
	}
	for name, got := range seen {
		if !slices.Equal(got, []int64{1, 2, 3, 4}) {
			t.Errorf("%s: ranges %v, want [1 2 3 4]", name, got)
		}
	}
}

// downloadWorker stays on its group: with both groups already queued on todo (so a loop that
// handed a follow-up back to the end of the queue would alternate a1 b1 a2 b2 ...), one worker
// fetches every range of the first group before the second; a quit ends the worker at once
// without taking another group, so a second worker on the same todo still finds b and ends.
//
// Checked on the test host with a throwaway shim (never committed): downloadWorker replaced by
// an old-style loop that queues fetchRange's next range on a FIFO behind the groups waiting on
// todo (todo first, then the FIFO, as groupWork did before the FIFO was removed) fails this
// test with order [a1 b1 a2 b2 a3 b3], and TestDownloadWorkerStaysOnGroupParallel fails too.
func TestDownloadWorkerStaysOnGroup(t *testing.T) {
	ranges := func(order *[]string, perGroup int) func(*nntp.GroupInfo) (*nntp.GroupInfo, bool) {
		return func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
			*order = append(*order, fmt.Sprintf("%s%d", gi.Name, gi.FetchStart))
			if int(gi.FetchStart) < perGroup {
				return pgInfo(gi.Name, int(gi.FetchStart)+1), false
			}
			return nil, false
		}
	}
	todo := make(chan *nntp.GroupInfo, 2)
	todo <- pgInfo("a", 1)
	todo <- pgInfo("b", 1)
	close(todo)
	var order []string
	guarded(t, "worker on two queued groups", func() { downloadWorker(todo, make(chan struct{}), ranges(&order, 3)) })
	if want := []string{"a1", "a2", "a3", "b1", "b2", "b3"}; !slices.Equal(order, want) {
		t.Fatalf("order %v, want %v (one group to the end, then the next)", order, want)
	}

	// quit in the middle of a group: the worker returns, the other group stays unfetched by it,
	// and a second worker on the same todo still finds b and ends
	todo2 := make(chan *nntp.GroupInfo, 2)
	todo2 <- pgInfo("a", 1)
	todo2 <- pgInfo("b", 1)
	close(todo2)
	var got []string
	guarded(t, "worker that quits mid-group", func() {
		downloadWorker(todo2, make(chan struct{}), func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
			got = append(got, fmt.Sprintf("%s%d", gi.Name, gi.FetchStart))
			if gi.FetchStart == 2 {
				return nil, true // shutdown during a's second range
			}
			return pgInfo(gi.Name, int(gi.FetchStart)+1), false
		})
	})
	if want := []string{"a1", "a2"}; !slices.Equal(got, want) {
		t.Fatalf("with quit: order %v, want %v", got, want)
	}
	var rest []string
	guarded(t, "second worker after a quit", func() { downloadWorker(todo2, make(chan struct{}), ranges(&rest, 1)) })
	if want := []string{"b1"}; !slices.Equal(rest, want) {
		t.Fatalf("second worker fetched %v, want %v", rest, want)
	}

	// quit together with a next range: the worker does not fetch that range, and a second
	// worker takes b and ends
	todoQ := make(chan *nntp.GroupInfo, 2)
	todoQ <- pgInfo("a", 1)
	todoQ <- pgInfo("b", 1)
	close(todoQ)
	var gotQ []string
	guarded(t, "worker that quits with a next range", func() {
		downloadWorker(todoQ, make(chan struct{}), func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
			gotQ = append(gotQ, fmt.Sprintf("%s%d", gi.Name, gi.FetchStart))
			return pgInfo(gi.Name, int(gi.FetchStart)+1), true // a next range, but quit
		})
	})
	if want := []string{"a1"}; !slices.Equal(gotQ, want) {
		t.Fatalf("quit with a next range: order %v, want %v", gotQ, want)
	}
	var restQ []string
	guarded(t, "second worker after a quit with a next range", func() { downloadWorker(todoQ, make(chan struct{}), ranges(&restQ, 1)) })
	if want := []string{"b1"}; !slices.Equal(restQ, want) {
		t.Fatalf("second worker after a quit with a next range fetched %v, want %v", restQ, want)
	}

	// stop closed in the middle of a group: the worker finishes the group as fetchRange decides
	// (the production fetchRange checks for a shutdown itself and returns quit) and takes no
	// further group once nextGroup sees stop
	todoS := make(chan *nntp.GroupInfo, 2)
	todoS <- pgInfo("a", 1)
	todoS <- pgInfo("b", 1)
	stopS := make(chan struct{})
	var gotS []string
	guarded(t, "worker with a stop mid-group", func() {
		downloadWorker(todoS, stopS, func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
			gotS = append(gotS, fmt.Sprintf("%s%d", gi.Name, gi.FetchStart))
			if gi.Name == "a" && gi.FetchStart == 1 {
				close(stopS) // stop arrives during a1
			}
			if gi.FetchStart < 3 {
				return pgInfo(gi.Name, int(gi.FetchStart)+1), false
			}
			return nil, false
		})
	})
	if want := []string{"a1", "a2", "a3"}; !slices.Equal(gotS, want) {
		t.Fatalf("stop mid-group: order %v, want %v (b must not be taken after stop)", gotS, want)
	}

	// stop closed: the worker returns without taking a group
	todo3 := make(chan *nntp.GroupInfo)
	stop := make(chan struct{})
	close(stop)
	called := false
	guarded(t, "worker after stop", func() {
		downloadWorker(todo3, stop, func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
			called = true
			return nil, false
		})
	})
	if called {
		t.Fatal("worker fetched a range after stop was closed")
	}
}

// Two download workers on one todo, both staying on their groups: every group's ranges come
// back to back from one worker (no other group in between on that worker), every group is
// fetched completely exactly once, and both workers end. The same through startDownloadWorkers
// (runPass's entry): no more groups are open (first range fetched, last not yet) than there are
// workers, which a worker that took another group before its own was done would break.
func TestDownloadWorkerStaysOnGroupParallel(t *testing.T) {
	const groups, perGroup = 6, 3
	queue := func() chan *nntp.GroupInfo {
		todo := make(chan *nntp.GroupInfo, groups)
		for i := 0; i < groups; i++ {
			todo <- pgInfo(fmt.Sprintf("g%d", i), 1)
		}
		close(todo)
		return todo
	}
	waitDone := func(wg *sync.WaitGroup) {
		t.Helper()
		guarded(t, "two download workers", wg.Wait)
	}
	todo := queue()
	var mu sync.Mutex
	logs := make([][]string, 2) // per worker, in its own order
	var wg sync.WaitGroup
	for id := 0; id < 2; id++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			downloadWorker(todo, make(chan struct{}), func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
				mu.Lock()
				logs[id] = append(logs[id], fmt.Sprintf("%s:%d", gi.Name, gi.FetchStart))
				mu.Unlock()
				if int(gi.FetchStart) < perGroup {
					return pgInfo(gi.Name, int(gi.FetchStart)+1), false
				}
				return nil, false
			})
		}(id)
	}
	waitDone(&wg)
	seen := map[string]int{}
	for id, l := range logs {
		for i := 0; i < len(l); i += perGroup {
			if i+perGroup > len(l) {
				t.Fatalf("worker %d: %v ends inside a group", id, l)
			}
			name := strings.SplitN(l[i], ":", 2)[0]
			for k := 0; k < perGroup; k++ {
				if want := fmt.Sprintf("%s:%d", name, k+1); l[i+k] != want {
					t.Fatalf("worker %d: %v, want %s's ranges back to back (got %s at %d)", id, l, name, l[i+k], i+k)
				}
			}
			seen[name]++
		}
	}
	if len(seen) != groups {
		t.Fatalf("groups fetched %v, want all %d", seen, groups)
	}
	for g, n := range seen {
		if n != 1 {
			t.Fatalf("group %s fetched %d times, want once", g, n)
		}
	}

	// through startDownloadWorkers: count the open groups
	open, maxOpen := 0, 0
	var wg2 sync.WaitGroup
	startDownloadWorkers(2, &wg2, queue(), make(chan struct{}), func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
		mu.Lock()
		defer mu.Unlock()
		if gi.FetchStart == 1 {
			open++
			maxOpen = max(maxOpen, open)
		}
		if int(gi.FetchStart) < perGroup {
			return pgInfo(gi.Name, int(gi.FetchStart)+1), false
		}
		open--
		return nil, false
	}, func() {})
	waitDone(&wg2)
	if maxOpen > 2 || open != 0 {
		t.Fatalf("startDownloadWorkers: up to %d groups open at once with 2 workers (%d left open), want at most 2 and none left", maxOpen, open)
	}
}
