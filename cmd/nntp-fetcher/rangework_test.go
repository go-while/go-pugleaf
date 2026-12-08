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

// The groups the check workers queue come first, follow-up ranges go to the tail; Next ends
// when todo is closed and nothing can come any more.
func TestGroupWorkOrder(t *testing.T) {
	todo := make(chan *nntp.GroupInfo, 3)
	todo <- pgInfo("a", 1)
	todo <- pgInfo("b", 1)
	w := newGroupWork(todo)
	stop := make(chan struct{})
	next := func() string {
		t.Helper()
		gi, ok := w.Next(stop)
		if !ok {
			t.Fatal("Next ended early")
		}
		return fmt.Sprintf("%s%d", gi.Name, gi.FetchStart)
	}
	var order []string
	order = append(order, next()) // a1
	w.Done(pgInfo("a", 2))        // a's follow-up to the tail
	order = append(order, next()) // b1: todo first
	todo <- pgInfo("c", 1)
	w.Done(pgInfo("b", 2))
	order = append(order, next()) // c1: todo first
	w.Done(nil)                   // c done
	close(todo)
	order = append(order, next()) // a2
	w.Done(nil)
	order = append(order, next()) // b2
	w.Done(pgInfo("b", 3))
	order = append(order, next()) // b3
	w.Done(nil)
	if want := []string{"a1", "b1", "c1", "a2", "b2", "b3"}; !slices.Equal(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}
	if gi, ok := w.Next(stop); ok {
		t.Fatalf("Next after all work = %v, want the end", gi)
	}
}

// A closed stop ends Next at once, also with follow-up ranges queued (a shutdown stops after
// the current range).
func TestGroupWorkStop(t *testing.T) {
	todo := make(chan *nntp.GroupInfo, 1)
	todo <- pgInfo("a", 1)
	w := newGroupWork(todo)
	stop := make(chan struct{})
	if _, ok := w.Next(stop); !ok {
		t.Fatal("no first range")
	}
	w.Done(pgInfo("a", 2))
	close(stop)
	if gi, ok := w.Next(stop); ok {
		t.Fatalf("Next after stop = %v, want the end", gi)
	}
	// a worker blocked on an open, empty todo returns on stop too
	w2 := newGroupWork(make(chan *nntp.GroupInfo))
	if _, ok := w2.Next(stop); ok {
		t.Fatal("Next on an open empty todo after stop returned a range")
	}
}

// Many workers, groups with several ranges each, todo fed while they run: every range is
// fetched once, a group never by two workers at once, its ranges in order, and every worker
// ends (run with -race).
func TestGroupWorkConcurrent(t *testing.T) {
	const workers, groups, ranges = 8, 50, 4
	todo := make(chan *nntp.GroupInfo, 2)
	w := newGroupWork(todo)
	stop := make(chan struct{})
	var mu sync.Mutex
	busy := make(map[string]bool)
	seen := make(map[string][]int64)
	var errs []string
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				gi, ok := w.Next(stop)
				if !ok {
					return
				}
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
				w.Done(next)
			}
		}()
	}
	for g := 0; g < groups; g++ {
		todo <- pgInfo(fmt.Sprintf("g%02d", g), 1)
	}
	close(todo)
	wg.Wait()
	if len(errs) > 0 {
		t.Fatal(errs[0])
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

// downloadWorker stays on its group: with both groups already queued on todo (so the base,
// which handed follow-ups to the tail of the queue, would alternate a1 b1 a2 b2 ...), one worker
// fetches every range of the first group before the second; a quit ends the worker at once and
// still balances Next with Done, so a second worker ends too.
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
	downloadWorker(newGroupWork(todo), make(chan struct{}), ranges(&order, 3))
	if want := []string{"a1", "a2", "a3", "b1", "b2", "b3"}; !slices.Equal(order, want) {
		t.Fatalf("order %v, want %v (one group to the end, then the next)", order, want)
	}

	// quit in the middle of a group: the worker returns, the other group stays unfetched by it,
	// and a second worker on the same work still finds b and ends (Done was called)
	todo2 := make(chan *nntp.GroupInfo, 2)
	todo2 <- pgInfo("a", 1)
	todo2 <- pgInfo("b", 1)
	close(todo2)
	w := newGroupWork(todo2)
	var got []string
	downloadWorker(w, make(chan struct{}), func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
		got = append(got, fmt.Sprintf("%s%d", gi.Name, gi.FetchStart))
		if gi.FetchStart == 2 {
			return nil, true // shutdown during a's second range
		}
		return pgInfo(gi.Name, int(gi.FetchStart)+1), false
	})
	if want := []string{"a1", "a2"}; !slices.Equal(got, want) {
		t.Fatalf("with quit: order %v, want %v", got, want)
	}
	var rest []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		downloadWorker(w, make(chan struct{}), ranges(&rest, 1))
	}()
	select {
	case <-done:
	case <-time.After(routeE2EWait): // hang guard only
		t.Fatal("second worker did not end: Next/Done out of balance after a quit")
	}
	if want := []string{"b1"}; !slices.Equal(rest, want) {
		t.Fatalf("second worker fetched %v, want %v", rest, want)
	}

	// quit together with a next range: the worker does not fetch that range, still calls Done,
	// and a second worker takes b and ends
	todoQ := make(chan *nntp.GroupInfo, 2)
	todoQ <- pgInfo("a", 1)
	todoQ <- pgInfo("b", 1)
	close(todoQ)
	wq := newGroupWork(todoQ)
	var gotQ []string
	downloadWorker(wq, make(chan struct{}), func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
		gotQ = append(gotQ, fmt.Sprintf("%s%d", gi.Name, gi.FetchStart))
		return pgInfo(gi.Name, int(gi.FetchStart)+1), true // a next range, but quit
	})
	if want := []string{"a1"}; !slices.Equal(gotQ, want) {
		t.Fatalf("quit with a next range: order %v, want %v", gotQ, want)
	}
	var restQ []string
	doneQ := make(chan struct{})
	go func() {
		defer close(doneQ)
		downloadWorker(wq, make(chan struct{}), ranges(&restQ, 1))
	}()
	select {
	case <-doneQ:
	case <-time.After(routeE2EWait): // hang guard only
		t.Fatal("second worker did not end after a quit with a next range")
	}
	if want := []string{"b1"}; !slices.Equal(restQ, want) {
		t.Fatalf("second worker after a quit with a next range fetched %v, want %v", restQ, want)
	}

	// stop closed in the middle of a group: the worker finishes the group as fetchRange decides
	// (the production fetchRange checks for a shutdown itself and returns quit) and takes no
	// further group once Next sees stop
	todoS := make(chan *nntp.GroupInfo, 2)
	todoS <- pgInfo("a", 1)
	todoS <- pgInfo("b", 1)
	stopS := make(chan struct{})
	var gotS []string
	downloadWorker(newGroupWork(todoS), stopS, func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
		gotS = append(gotS, fmt.Sprintf("%s%d", gi.Name, gi.FetchStart))
		if gi.Name == "a" && gi.FetchStart == 1 {
			close(stopS) // stop arrives during a1
		}
		if gi.FetchStart < 3 {
			return pgInfo(gi.Name, int(gi.FetchStart)+1), false
		}
		return nil, false
	})
	if want := []string{"a1", "a2", "a3"}; !slices.Equal(gotS, want) {
		t.Fatalf("stop mid-group: order %v, want %v (b must not be taken after stop)", gotS, want)
	}

	// stop closed: the worker returns without taking a group
	todo3 := make(chan *nntp.GroupInfo)
	stop := make(chan struct{})
	close(stop)
	called := false
	downloadWorker(newGroupWork(todo3), stop, func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
		called = true
		return nil, false
	})
	if called {
		t.Fatal("worker fetched a range after stop was closed")
	}
}

// Two download workers on one groupWork, both staying on their groups: every group's ranges
// come back to back from one worker (no other group in between on that worker), every group is
// fetched completely exactly once, and both workers end.
func TestDownloadWorkerStaysOnGroupParallel(t *testing.T) {
	const groups, perGroup = 6, 3
	todo := make(chan *nntp.GroupInfo, groups)
	for i := 0; i < groups; i++ {
		todo <- pgInfo(fmt.Sprintf("g%d", i), 1)
	}
	close(todo)
	w := newGroupWork(todo)
	var mu sync.Mutex
	logs := make([][]string, 2) // per worker, in its own order
	var wg sync.WaitGroup
	for id := 0; id < 2; id++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			downloadWorker(w, make(chan struct{}), func(gi *nntp.GroupInfo) (*nntp.GroupInfo, bool) {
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
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(routeE2EWait): // hang guard only
		t.Fatal("download workers did not end")
	}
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
}
