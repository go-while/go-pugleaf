package database

import (
	"errors"
	"fmt"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

// Commit barrier of the batch writer (A-tools-5b, plan followup-leftovers D-B).
//
// The fetcher hands articles to the batch writer and used to record its progress right away,
// so a batch that was dropped later (group database closed, insert still failing after the
// shutdown grace) left progress past articles that were never stored. The barrier lets a caller
// wait until every article it handed over has been committed or dropped:
//
//   - NoteCaptured counts an article per target group when it is handed to the batch writer
//     (ProcessArticle calls it synchronously, before the capture goroutine starts).
//   - settle counts the articles of a batch once it was committed (batchInsertOverviews
//     succeeded) or dropped (every drop path of the batch writer).
//   - CommitMark takes the dropped baseline of a group at the start of a run, WaitCommitted
//     waits until the group's settled count reaches its captured count and reports a drop
//     since the mark as ErrBatchDropped.
//
// The counters live beside SQ3batch.groupNames, never in TasksMap: expireIdleTasks deletes
// idle tasks, and a task created again must not start the counts from zero. commitMu is a
// leaf lock: nothing else is locked while it is held.
//
// The group count can be satisfied by other callers' articles of the same group. An
// InputBarrier counts only the articles one caller tracked (an mbox-importer input with
// -parallel, where two inputs can feed one group): Track before ProcessArticle,
// NoteCapturedArticle marks a tracked article as captured, Untrack after ProcessArticle
// forgets one that was not captured, and settleArticles settles the captured ones.

// ErrBatchDropped: the batch writer dropped articles of the group since the CommitMark.
var ErrBatchDropped = errors.New("batch writer dropped articles")

// ErrBatchWaitStopped: WaitCommitted returned because the stop channel or the database's
// background stop channel was closed.
var ErrBatchWaitStopped = errors.New("stopped while waiting for the batch writer")

// ErrBatchWaitTimeout: the articles were not settled within the timeout of WaitCommitted.
var ErrBatchWaitTimeout = errors.New("timed out waiting for the batch writer")

// commitFlushEvery is how often a waiting WaitCommitted asks the orchestrator again to write
// its group (requestFlush), so a waiter does not sit out the batch wait.
const commitFlushEvery = 125 * time.Millisecond

// commitCounters are the barrier counts of one newsgroup (commitMu).
type commitCounters struct {
	captured uint64        // articles handed to the batch writer (NoteCaptured)
	settled  uint64        // articles whose batch was committed or dropped (settle)
	dropped  uint64        // the part of settled that was dropped
	changed  chan struct{} // closed and replaced by every settle; nil until a waiter needs it
	// tracked are the articles of this group an InputBarrier tracks (Track), until their
	// batch settles or Untrack forgets them; nil while none are tracked.
	tracked map[*models.Article]trackEntry
}

// trackEntry is a tracked article of one group: its barrier and whether it was captured.
type trackEntry struct {
	b        *InputBarrier
	captured bool
}

// InputBarrier is the commit barrier of one caller's own articles (commitMu).
type InputBarrier struct {
	sq      *SQ3batch
	pending map[string]int // group -> captured tracked articles not settled yet
	dropped int            // tracked articles dropped
	changed chan struct{}  // closed and replaced by every settle; nil until a waiter needs it
}

// CommitMark is the state of one newsgroup at the start of a run (CommitMark).
type CommitMark struct {
	group   string
	dropped uint64
}

// countersLocked returns the counters of group, creating them. sq.commitMu must be held.
func (sq *SQ3batch) countersLocked(group string) *commitCounters {
	if sq.commits == nil {
		sq.commits = make(map[string]*commitCounters)
	}
	c, ok := sq.commits[group]
	if !ok {
		c = &commitCounters{}
		sq.commits[group] = c
	}
	return c
}

// NoteCaptured counts one article for every group in groups as handed to the batch writer.
// It must be called before the article can reach the batch writer, so a waiter that starts
// after the caller returned sees it. A nil pointer is skipped; a nil SQ3batch does nothing.
func (sq *SQ3batch) NoteCaptured(groups []*string) {
	sq.NoteCapturedArticle(nil, groups)
}

// NoteCapturedArticle is NoteCaptured for article; an article an InputBarrier tracks for one
// of groups is counted as pending for that barrier.
func (sq *SQ3batch) NoteCapturedArticle(article *models.Article, groups []*string) {
	if sq == nil || len(groups) == 0 {
		return
	}
	sq.commitMu.Lock()
	defer sq.commitMu.Unlock()
	for _, g := range groups {
		if g == nil {
			continue
		}
		c := sq.countersLocked(*g)
		c.captured++
		if e, ok := c.tracked[article]; ok && !e.captured {
			e.captured = true
			c.tracked[article] = e
			e.b.pending[*g]++
		}
	}
}

// NewInputBarrier returns an empty InputBarrier; a nil SQ3batch returns nil, whose methods
// do nothing.
func (sq *SQ3batch) NewInputBarrier() *InputBarrier {
	if sq == nil {
		return nil
	}
	return &InputBarrier{sq: sq, pending: make(map[string]int)}
}

// Track marks article as one of b's for group. Call it before the article is handed to
// ProcessArticle, and Untrack after ProcessArticle returned.
func (b *InputBarrier) Track(article *models.Article, group string) {
	if b == nil || article == nil {
		return
	}
	b.sq.commitMu.Lock()
	defer b.sq.commitMu.Unlock()
	c := b.sq.countersLocked(group)
	if c.tracked == nil {
		c.tracked = make(map[*models.Article]trackEntry)
	}
	c.tracked[article] = trackEntry{b: b}
}

// Untrack forgets article if ProcessArticle did not capture it for group; a captured one
// stays tracked until its batch settles.
func (b *InputBarrier) Untrack(article *models.Article, group string) {
	if b == nil || article == nil {
		return
	}
	b.sq.commitMu.Lock()
	defer b.sq.commitMu.Unlock()
	c := b.sq.countersLocked(group)
	if e, ok := c.tracked[article]; ok && e.b == b && !e.captured {
		c.untrackLocked(article)
	}
}

// untrackLocked removes article from c.tracked and releases the map once it is empty (the
// counters are never expired). sq.commitMu must be held.
func (c *commitCounters) untrackLocked(article *models.Article) {
	delete(c.tracked, article)
	if len(c.tracked) == 0 {
		c.tracked = nil
	}
}

// settleLocked settles one captured article of group for b. sq.commitMu must be held.
func (b *InputBarrier) settleLocked(group string, dropped bool) {
	if b.pending[group]--; b.pending[group] <= 0 {
		delete(b.pending, group)
	}
	if dropped {
		b.dropped++
	}
	if b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
}

// Wait waits until every article b tracked and the batch writer captured has been settled.
// It returns nil when all of them were committed, an error wrapping ErrBatchDropped as soon
// as one was dropped, ErrBatchWaitStopped when the database's background stop channel is
// closed and ErrBatchWaitTimeout after timeout (<= 0: no timeout). Like WaitCommitted it asks
// the orchestrator to write the groups it waits for (requestFlush).
func (b *InputBarrier) Wait(timeout time.Duration) error {
	if b == nil {
		return nil
	}
	sq := b.sq
	var timeoutC <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutC = timer.C
	}
	var bgStop <-chan struct{}
	if sq.db != nil {
		bgStop = sq.db.backgroundStop()
	}
	var ticker *time.Ticker
	for {
		sq.commitMu.Lock()
		dropped, pending := b.dropped, 0
		groups := make([]string, 0, len(b.pending))
		for g, n := range b.pending {
			groups = append(groups, g)
			pending += n
		}
		var changed chan struct{}
		if pending > 0 && dropped == 0 {
			if b.changed == nil {
				b.changed = make(chan struct{})
			}
			changed = b.changed
		}
		sq.commitMu.Unlock()

		if dropped > 0 {
			return fmt.Errorf("%w: %d articles of this input dropped", ErrBatchDropped, dropped)
		}
		if pending == 0 {
			return nil
		}
		for _, g := range groups {
			sq.requestFlush(g)
		}
		if ticker == nil {
			ticker = time.NewTicker(commitFlushEvery)
			defer ticker.Stop()
		}
		select {
		case <-changed:
		case <-ticker.C:
		case <-bgStop:
			return fmt.Errorf("%w: database stopped (%d articles in %d groups not settled)", ErrBatchWaitStopped, pending, len(groups))
		case <-timeoutC:
			return fmt.Errorf("%w: after %v (%d articles in %d groups not settled)", ErrBatchWaitTimeout, timeout, pending, len(groups))
		}
	}
}

// settle counts n articles of group as committed (dropped false) or dropped (dropped true) and
// wakes the waiters of the group. A settle without a matching NoteCaptured (a test, or a
// capture path that does not count) raises captured with it, so settled never exceeds captured.
func (sq *SQ3batch) settle(group string, n int, dropped bool) {
	if sq == nil || n <= 0 {
		return
	}
	sq.commitMu.Lock()
	defer sq.commitMu.Unlock()
	sq.settleLocked(group, n, dropped)
}

// settleLocked is settle with sq.commitMu held; it returns the counters of group.
func (sq *SQ3batch) settleLocked(group string, n int, dropped bool) *commitCounters {
	c := sq.countersLocked(group)
	c.settled += uint64(n)
	if dropped {
		c.dropped += uint64(n)
	}
	if c.settled > c.captured {
		c.captured = c.settled
	}
	if c.changed != nil {
		close(c.changed)
		c.changed = nil
	}
	return c
}

// settleArticles settles the articles of one batch for group (nil entries count too) and the
// tracked ones among them for their InputBarrier.
func (sq *SQ3batch) settleArticles(group *string, batch []*models.Article, dropped bool) {
	if sq == nil || group == nil || len(batch) == 0 {
		return
	}
	sq.commitMu.Lock()
	defer sq.commitMu.Unlock()
	c := sq.settleLocked(*group, len(batch), dropped)
	if len(c.tracked) == 0 {
		return
	}
	for _, a := range batch {
		if e, ok := c.tracked[a]; ok && e.captured {
			c.untrackLocked(a)
			e.b.settleLocked(*group, dropped)
		}
	}
}

// CommitMark returns the mark of newsgroup for a later WaitCommitted: drops before the mark
// are not reported.
func (sq *SQ3batch) CommitMark(newsgroup string) CommitMark {
	if sq == nil {
		return CommitMark{group: newsgroup}
	}
	sq.commitMu.Lock()
	defer sq.commitMu.Unlock()
	return CommitMark{group: newsgroup, dropped: sq.countersLocked(newsgroup).dropped}
}

// requestFlush asks orchestrator 1 to write the pending articles of group at its next tick
// (rule (c) of BatchInterval). Only that group is written; a request for a group with nothing
// pending, or one being written right now, is used up, and a waiter asks again.
func (sq *SQ3batch) requestFlush(group string) {
	sq.commitMu.Lock()
	defer sq.commitMu.Unlock()
	if sq.flushGroups == nil {
		sq.flushGroups = make(map[string]struct{})
	}
	sq.flushGroups[group] = struct{}{}
}

// RequestFlush asks orchestrator 1 to write the pending articles of all groups at its next
// tick, together: each group is written on its own there, so a group whose write waits for
// its database cannot hold back the others, as it does when it is asked for alone (a tick
// ends only when all its writes ended). Requests are used up as with requestFlush.
func (sq *SQ3batch) RequestFlush(groups ...string) {
	if sq == nil {
		return
	}
	sq.commitMu.Lock()
	defer sq.commitMu.Unlock()
	if sq.flushGroups == nil {
		sq.flushGroups = make(map[string]struct{})
	}
	for _, group := range groups {
		sq.flushGroups[group] = struct{}{}
	}
}

// takeFlushRequests returns the groups requested since the last call and clears them.
func (sq *SQ3batch) takeFlushRequests() map[string]struct{} {
	sq.commitMu.Lock()
	defer sq.commitMu.Unlock()
	req := sq.flushGroups
	sq.flushGroups = nil
	return req
}

// WaitCommitted waits until every article counted by NoteCaptured for the group of m before
// this call has been settled. It returns nil when all of them were committed, an error
// wrapping ErrBatchDropped as soon as an article of the group was dropped since the mark,
// ErrBatchWaitStopped when stop or the database's background stop channel is closed and
// ErrBatchWaitTimeout after timeout (<= 0: no timeout).
//
// The count is per group, not per caller: other captures for the same group that settle
// first can satisfy it (the fetcher runs one download per group at a time). While it waits
// it asks the orchestrator every commitFlushEvery to write this group's pending articles
// (requestFlush); the other groups keep their own batch wait.
func (sq *SQ3batch) WaitCommitted(m CommitMark, stop <-chan struct{}, timeout time.Duration) error {
	if sq == nil {
		return nil
	}
	sq.commitMu.Lock()
	c := sq.countersLocked(m.group)
	target := c.captured
	sq.commitMu.Unlock()

	var timeoutC <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timeoutC = timer.C
	}
	var bgStop <-chan struct{}
	if sq.db != nil {
		bgStop = sq.db.backgroundStop()
	}
	var ticker *time.Ticker
	for {
		sq.commitMu.Lock()
		settled, dropped := c.settled, c.dropped
		var changed chan struct{}
		if settled < target && dropped <= m.dropped {
			if c.changed == nil {
				c.changed = make(chan struct{})
			}
			changed = c.changed
		}
		sq.commitMu.Unlock()

		if dropped > m.dropped {
			return fmt.Errorf("%w: %d articles of '%s' dropped since the mark", ErrBatchDropped, dropped-m.dropped, m.group)
		}
		if settled >= target {
			return nil
		}
		sq.requestFlush(m.group)
		if ticker == nil {
			ticker = time.NewTicker(commitFlushEvery)
			defer ticker.Stop()
		}
		select {
		case <-changed:
		case <-ticker.C:
		case <-stop:
			return fmt.Errorf("%w: '%s' (%d of %d articles settled)", ErrBatchWaitStopped, m.group, settled, target)
		case <-bgStop:
			return fmt.Errorf("%w: '%s' database stopped (%d of %d articles settled)", ErrBatchWaitStopped, m.group, settled, target)
		case <-timeoutC:
			return fmt.Errorf("%w: '%s' after %v (%d of %d articles settled)", ErrBatchWaitTimeout, m.group, timeout, settled, target)
		}
	}
}
