package main

import (
	"fmt"
	"sync"

	"github.com/go-while/go-pugleaf/internal/nntp"
)

// -fetch-articles-per-group: how many article NUMBERS of a group one run covers (numbers the
// provider has no article for count too). A run fetches a group in ranges of at most -max-batch
// numbers; every range writes its progress after its commit barrier as before. Unset it is
// -max-batch (one range per group and run, the old behaviour; a range cut short by an XHDR
// continuation limit is followed by a second, short range up to -max-batch numbers), 0 means
// until the group is caught up, a larger N gives several ranges until N numbers are covered, a
// smaller N caps the single range at N.

// rangeLogEvery: a group that gets many ranges in one run logs its progress every this many.
const rangeLogEvery = 10

// articlesPerGroup returns the per-group budget of a run from -fetch-articles-per-group (set
// tells whether it was given) and the clamped -max-batch, or an error for a negative value.
func articlesPerGroup(n int, set bool, maxBatch int) (int64, error) {
	if !set {
		return int64(maxBatch), nil
	}
	if n < 0 {
		return 0, fmt.Errorf("-fetch-articles-per-group %d: must be 0 (until the group is caught up) or a positive number of articles", n)
	}
	return int64(n), nil
}

// capFirstRange caps the end of a group's first range of a run [start, end] to the per-group
// budget (0 = no budget).
func capFirstRange(start, end, perGroup int64) int64 {
	if perGroup > 0 && end-start+1 > perGroup {
		return start + perGroup - 1
	}
	return end
}

// nextGroupRange decides whether a group gets another range in this run. start is the first
// article of the range that just completed without error, cursor the group's progress after
// it, last the group's last article (GROUP), covered the articles its earlier ranges of this
// run passed, perGroup the budget (0 = until caught up) and maxBatch the range size. It returns
// the next range and the new covered count, or ok false when the group is done for this run:
// the cursor did not pass the range start (nothing stored, a held-back or empty range: the next
// run tries it again, as before), the budget is used up, or the group is caught up.
func nextGroupRange(start, cursor, last, covered, perGroup, maxBatch int64) (nStart, nEnd, nCovered int64, ok bool) {
	if cursor < start {
		return 0, 0, covered, false
	}
	covered += cursor - start + 1
	if perGroup > 0 && covered >= perGroup {
		return 0, 0, covered, false
	}
	if cursor >= last {
		return 0, 0, covered, false
	}
	nStart = cursor + 1
	nEnd = nStart + maxBatch - 1
	if nEnd > last {
		nEnd = last
	}
	if perGroup > 0 && nEnd-nStart+1 > perGroup-covered {
		nEnd = nStart + (perGroup - covered) - 1
	}
	return nStart, nEnd, covered, true
}

// groupWork hands the download workers of a pass their next range: the groups the check
// workers queue on todo (TodoQ) and the follow-up ranges the workers hand back with Done.
//
// The nntp-fetcher's download workers stay on a group (downloadWorker): a worker fetches the
// group's next range of this run right after the last one (until the -fetch-articles-per-group
// budget is used up, the group is caught up, a range fails or stores nothing, or a shutdown)
// and then calls Done(nil), so the FIFO below stays empty there. Done(next) still queues a
// follow-up range at the tail of a FIFO that Next serves when todo has nothing waiting (kept
// for callers that want turns between groups).
// With -download-max-par N, N groups are fetched at the same time; groups checked later wait on
// todo until a worker is free (no yielding between ranges: the operator asked for whole groups).
//
// Next returns false once todo is closed and drained, the FIFO is empty and no handed-out range
// can queue a follow-up any more (or stop is closed), so the download workers end exactly as
// they did when TodoQ was closed and drained; the TodoQ close by the check side is unchanged.
type groupWork struct {
	todo <-chan *nntp.GroupInfo

	mu        sync.Mutex
	again     []*nntp.GroupInfo
	active    int           // ranges handed out by Next and not yet Done
	receiving int           // workers blocked on todo outside mu (a range they take counts as active)
	todoDone  bool          // todo is closed and drained
	wake      chan struct{} // closed (and replaced) when waiting workers have to look again
}

func newGroupWork(todo <-chan *nntp.GroupInfo) *groupWork {
	return &groupWork{todo: todo, wake: make(chan struct{})}
}

// broadcastLocked wakes every worker waiting in Next (the caller holds mu).
func (w *groupWork) broadcastLocked() {
	close(w.wake)
	w.wake = make(chan struct{})
}

// finishedLocked reports that no range is left and none can come (the caller holds mu).
func (w *groupWork) finishedLocked() bool {
	return w.todoDone && len(w.again) == 0 && w.active == 0 && w.receiving == 0
}

// Next returns the next range to fetch: from todo first, else from the follow-up FIFO. It
// blocks while there is none but more may come, and returns false when the pass has no work
// left or stop is closed. Every range it returns must be handed back with Done.
func (w *groupWork) Next(stop <-chan struct{}) (*nntp.GroupInfo, bool) {
	for {
		select {
		case <-stop:
			return nil, false
		default:
		}
		w.mu.Lock()
		if !w.todoDone {
			select {
			case gi, ok := <-w.todo:
				if !ok {
					w.todoDone = true
					w.broadcastLocked()
				} else if gi != nil {
					w.active++
					w.mu.Unlock()
					return gi, true
				}
			default:
			}
		}
		if len(w.again) > 0 {
			gi := w.again[0]
			w.again[0] = nil
			w.again = w.again[1:]
			w.active++
			w.mu.Unlock()
			return gi, true
		}
		if w.finishedLocked() {
			w.mu.Unlock()
			return nil, false
		}
		wake := w.wake
		recv := !w.todoDone
		if recv {
			w.receiving++
		}
		w.mu.Unlock()

		if !recv {
			select {
			case <-wake:
			case <-stop:
				return nil, false
			}
			continue
		}
		select {
		case gi, ok := <-w.todo:
			w.mu.Lock()
			w.receiving--
			if ok && gi != nil {
				w.active++
				w.mu.Unlock()
				return gi, true
			}
			if !ok {
				w.todoDone = true
				w.broadcastLocked()
			}
			w.mu.Unlock()
		case <-wake:
			w.mu.Lock()
			w.receiving--
			if w.finishedLocked() {
				w.broadcastLocked()
			}
			w.mu.Unlock()
		case <-stop:
			w.mu.Lock()
			w.receiving--
			w.broadcastLocked()
			w.mu.Unlock()
			return nil, false
		}
	}
}

// Done hands back a range Next returned; next, when not nil, is the group's follow-up range
// and goes to the tail of the FIFO.
func (w *groupWork) Done(next *nntp.GroupInfo) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.active--
	if next != nil {
		w.again = append(w.again, next)
	}
	if next != nil || w.finishedLocked() {
		w.broadcastLocked()
	}
}

// downloadWorker is one download worker of a pass: it takes a group from work and stays on it,
// fetching the group's next range of this run right after the last one, until fetchRange
// returns no next range (budget used up, group caught up, a range failed or stored nothing) or
// quit (shutdown, database stop); then it hands the group back with Done(nil) and takes the
// next one. It returns when work has nothing left, stop is closed, or fetchRange said quit.
func downloadWorker(work *groupWork, stop <-chan struct{}, fetchRange func(*nntp.GroupInfo) (next *nntp.GroupInfo, quit bool)) {
	for {
		gi, ok := work.Next(stop)
		if !ok {
			return // no range left in this pass, or a shutdown
		}
		next, quit := fetchRange(gi)
		for next != nil && !quit {
			next, quit = fetchRange(next)
		}
		work.Done(nil)
		if quit {
			return
		}
	}
}
