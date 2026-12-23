package feed

import (
	"fmt"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// MaxTransitWindow is the per-stage limit for one rolling connection.
const MaxTransitWindow = 1 << 17

// TransitPipeline controls one rolling MODE STREAM connection. Zero Takes
// retains the batch sender. Checks includes wanted articles awaiting a slot.
type TransitPipeline struct {
	Checks, Takes   int
	Bytes           int64
	Direct          bool
	SendBufferBytes int // SO_SNDBUF request, independent of the application window
}

func (p TransitPipeline) Validate() error {
	if p.SendBufferBytes < 0 || p.SendBufferBytes > 1<<31-1 {
		return fmt.Errorf("transit send buffer must fit a non-negative signed 32-bit socket option")
	}
	if p.SendBufferBytes != 0 && p.Takes == 0 {
		return fmt.Errorf("-transit-send-buffer requires -transit-takethis-window")
	}
	if p.Takes == 0 && !p.Direct {
		return nil
	}
	if p.Takes < 1 || p.Takes > MaxTransitWindow || p.Checks < 1 || p.Checks > MaxTransitWindow || p.Bytes < 1 {
		return fmt.Errorf("rolling transit needs CHECK and TAKETHIS windows in 1..%d and a positive byte budget", MaxTransitWindow)
	}
	return nil
}

// Bound channel allocations by the work one connection could actually
// hold. Each reservation includes framing, even for an empty body. The
// first article may exceed the byte window and travel alone.
func (p TransitPipeline) depth(q *TransitMemory) int {
	n := p.Takes
	if !p.Direct {
		n = max(n, p.Checks)
	}
	n = min(n, q.total.Articles, q.perPeer.Articles)
	return int(min(int64(n), max(1, p.Bytes/transitFramingBytes)))
}

type flightStage uint8

const (
	awaitCheck flightStage = iota
	awaitBody
	awaitTake
)

type flight struct {
	stage    flightStage
	offered  uint8
	out      Outgoing
	attempts int
	sent     time.Duration // since the worker's replyBase, preserving monotonic time
}

// Other replies keep the socket read deadline alive. Wake at the earliest
// possible missing reply, scanning only when that bound expires. Settling
// a request can only move the next deadline later. A 238 waiting locally
// for a body slot has no outstanding request.
func (w *transitWorker) watchReplies(pending map[string]flight, now time.Time, timeout time.Duration) (<-chan time.Time, error) {
	if timeout <= 0 {
		return nil, nil
	}
	if now.Before(w.replyCheck) {
		return w.replyTimer.C, nil
	}
	next := now.Add(timeout)
	for id, f := range pending {
		if f.stage == awaitBody {
			continue
		}
		due := w.replyBase.Add(f.sent).Add(timeout)
		if !due.After(now) {
			return nil, fmt.Errorf("feed: timed out waiting for streaming reply to %s", id)
		}
		if due.Before(next) {
			next = due
		}
	}
	w.replyCheck = next
	if w.replyTimer == nil {
		w.replyTimer = time.NewTimer(next.Sub(now))
	} else {
		w.replyTimer.Reset(next.Sub(now))
	}
	return w.replyTimer.C, nil
}

// claimNext borrows one more immutable payload without releasing earlier
// claims. The connection tracks these in pending until settlement or error.
// Only the primary's own worker does this. A departing primary stops its
// workers before dropping rows, and standby claims keep the batch protocol.
func (w *transitWorker) claimNext(peer int64, now time.Time, space int64) (flight, bool) {
	p := w.peer
	if p == nil || p.id != peer {
		return flight{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	row := p.take(w, now, false, space)
	if row == nil {
		return flight{}, false
	}
	return flight{out: row.outgoing(), attempts: row.item.Attempts}, true
}

// An underfilled window can miss a shared wake if another worker has
// less byte credit. Poll only while waiting, sooner for a known retry.
func (w *transitWorker) retryAlarm(now time.Time, wait time.Duration) <-chan time.Time {
	p := w.peer
	p.mu.Lock()
	for _, h := range [...]transitRetries{p.deferred, p.released} {
		if len(h) > 0 && h[0].next.After(now) {
			wait = min(wait, h[0].next.Sub(now))
		}
	}
	p.mu.Unlock()
	if w.retryTimer == nil {
		w.retryTimer = time.NewTimer(wait)
	} else {
		w.retryTimer.Reset(wait)
	}
	return w.retryTimer.C
}

// A strict peer can reject a lax-only CHECK with an untagged 501.
func isolateTransitID(id string) bool {
	return common.LaxMessageID() && laxOnlyMessageID(id)
}

// sendWindow is the only writer. The existing demuxer reads concurrently.
// The first article is already claimed and may exceed the byte budget alone.
// Every other reservation covers both phases, even while waiting for a 238.
func (pf *peerFeed) sendWindow(t *streamTransport, owner batchOwner, first Outgoing, attempts int, cs *connStats, ready <-chan struct{}) (err error) {
	cfg := pf.s.cfg.Pipeline
	// A custom dialer may have supplied smaller request channels. This
	// goroutine consumes them too, so it must never block pushing into one.
	cfg.Checks = min(cfg.Checks, cap(t.rrCheck))
	cfg.Takes = min(cfg.Takes, cap(t.rrTake))
	isolated := isolateTransitID(first.Article.MessageID)
	w := owner.queue.(*transitWorker)
	pending := make(map[string]flight)
	var wanted []string
	var used int64
	checks, takes, waiting, refused := 0, 0, 0, 0
	// Keep replies aligned with their articles until stats and the queue
	// have consumed them. Never wait for another reply to fill a batch.
	var out [nntp.StreamCheckBatch]Outgoing
	var results [nntp.StreamCheckBatch]Result
	var retries map[string]int
	count, offered := 0, 0
	flush := func(ok bool) {
		if count == 0 {
			return
		}
		pf.settleRun(owner, out[:count], results[:count], offered, ok, retries, cs)
		clear(out[:count])
		clear(results[:count])
		clear(retries)
		count, offered = 0, 0
		if ok {
			pf.setDown(false)
		}
	}
	settle := func(r Result, ok bool) {
		f := pending[r.MessageID]
		delete(pending, r.MessageID)
		used -= int64(f.out.wireSize())
		if f.attempts != 0 && r.Outcome == OutcomeDefer {
			if retries == nil {
				retries = make(map[string]int)
			}
			retries[r.MessageID] = f.attempts
		}
		out[count], results[count] = f.out, r
		offered += int(f.offered)
		count++
		if count == len(results) {
			flush(ok)
		}
	}
	defer func() {
		flush(true)
		logLaxWaiting(t.peerName, waiting)
		logLaxRefused(t.peerName, refused)
		if err != nil {
			for id := range pending {
				settle(Result{MessageID: id, Outcome: OutcomeDefer, Err: err.Error()}, false)
			}
			flush(false)
		}
	}()
	var sentAt time.Time
	sendTake := func(id string) error {
		f := pending[id]
		t.conn.Lock()
		_, _, e, skip := t.conn.SendTakeThisArticleStreaming(f.out.Article, &t.identity, f.out.Newsgroup, t.demux, t.rrTake, t.job, 0, 1)
		t.conn.Unlock()
		if e != nil {
			if !skip {
				return e
			}
			settle(Result{MessageID: id, Outcome: OutcomeDrop, Err: e.Error()}, true)
			return nil
		}
		// In rolling mode pending owns reply matching. The client's FIFO
		// ticket would retain the wrong article after a reordered reply.
		(<-t.rrTake).ClearReadRequest(nil)
		if cfg.Direct {
			f.offered = 1
		}
		f.stage = awaitTake
		sentAt = pf.s.now()
		f.sent = sentAt.Sub(w.replyBase)
		pending[id] = f
		takes++
		return nil
	}
	start := func(f flight) error {
		var ids [nntp.StreamCheckBatch]*string
		n := 0
		for {
			id := f.out.Article.MessageID
			pending[id] = f
			used += int64(f.out.wireSize())
			if !sendableMessageID(id) {
				settle(unsendableResult(id, &waiting), true)
				break
			}
			if cfg.Direct {
				return sendTake(id)
			}
			ids[n] = &f.out.Article.MessageID
			n++
			if isolated || n == len(ids) || checks+n == cfg.Checks || used >= cfg.Bytes {
				break
			}
			next, ok := w.claimNext(owner.peer, pf.s.now(), cfg.Bytes-used)
			if !ok {
				break
			}
			f = next
		}
		if n == 0 {
			return nil
		}
		sent, e := t.conn.SendCheckBatch(ids[:n], t.rrCheck, t.job, t.demux)
		sentAt = pf.s.now()
		offset := sentAt.Sub(w.replyBase)
		for _, id := range ids[:sent] {
			(<-t.rrCheck).ClearReadRequest(nil)
			f := pending[*id]
			f.offered = 1
			f.sent = offset
			pending[*id] = f
		}
		checks += sent
		if fail, ok := e.(*nntp.CheckFlushError); ok {
			// A standby can take untouched claims immediately. Keep the
			// failed group pending for normal backoff on this connection.
			for _, id := range ids[fail.Attempted():n] {
				f := pending[*id]
				delete(pending, *id)
				pf.deferAll(owner, []Outgoing{f.out}, map[string]int{*id: f.attempts}, e.Error())
			}
		}
		return e
	}
	replies := t.demux.GetCheckResponseChan()
	handle := func(rd *nntp.ResponseData) error {
		code, line, readErr := rd.Code, rd.Line, rd.Err
		nntp.RecycleResponseData(rd)
		if readErr != nil {
			return readErr
		}
		id := strings.TrimLeft(line, " \t")
		if end := strings.IndexAny(id, " \t"); end >= 0 {
			id = id[:end]
		}
		if !strings.HasPrefix(id, "<") && len(pending) == 1 {
			// A legacy reply without an ID is unambiguous only here.
			for id = range pending {
			}
		}
		f, ok := pending[id]
		if !ok || f.offered == 0 || f.stage == awaitBody {
			return denied(code, fmt.Errorf("feed: peer %s sent unexpected reply %d for %q", t.peerName, code, id))
		}
		take := f.stage == awaitTake
		if !take && code == 238 {
			f.stage = awaitBody
			pending[id] = f
			wanted = append(wanted, id)
			return nil
		}
		if take {
			takes--
		} else {
			checks--
		}
		r := Result{MessageID: id, Code: code, Transferred: take}
		switch {
		case take && (code == 239 || code == 235):
		case code == 438 || code == 435 || code == 439 || code == 437:
			// Like batch mode, accept a rejection at CHECK or a late
			// duplicate after TAKETHIS. The actual stage determines bytes.
		case code == 431 || take && code == 436:
			r.Outcome = OutcomeDefer
			r.Err = fmt.Sprintf("stream reply %d", code)
		case !take && laxRefusedByPeer(code, id):
			refused++
		default:
			return denied(code, fmt.Errorf("feed: peer %s answered %d for %s", t.peerName, code, id))
		}
		settle(r, true)
		return nil
	}
	broken := false
	// Join the reader before deferring unresolved IDs. Only the valid
	// prefix before a protocol error is attributable to this connection.
	defer func() {
		if w.retryTimer != nil {
			w.retryTimer.Stop()
		}
		if err == nil {
			return
		}
		t.Close()
		t.demux.WaitFeedReader()
		for len(replies) > 0 {
			rd := <-replies
			if broken {
				nntp.RecycleResponseData(rd)
			} else {
				broken = handle(rd) != nil
			}
		}
	}()
	if e := start(flight{out: first, attempts: attempts}); e != nil {
		return e
	}
	for len(pending) > 0 {
		if pf.stopping() {
			return errStopping
		}
		var wake <-chan struct{}
		var alarm, poll <-chan time.Time
		// Reuse a post-write sample only on the immediately following
		// turn, before any settlement callback or wait can intervene.
		now := sentAt
		sentAt = time.Time{}
		// Handle buffered responses before writing more, including a peer's 400.
		if len(replies) == 0 {
			if count != 0 {
				flush(true)
				now = time.Time{}
			}
			select {
			case <-t.errChan:
				common.SignalErrChan(t.errChan)
				if len(replies) > 0 {
					continue
				}
				return errConnLost
			default:
			}
			if now.IsZero() {
				now = pf.s.now()
			}
			alarm, err = w.watchReplies(pending, now, pf.s.cfg.ReadTimeout)
			if err != nil {
				// Settlement may have taken us past the deadline while
				// the demuxer was queuing the outstanding reply.
				if len(replies) > 0 {
					continue
				}
				return err
			}
			if len(wanted) > 0 && takes < cfg.Takes {
				id := wanted[0]
				wanted = wanted[1:]
				checks--
				if e := sendTake(id); e != nil {
					return e
				}
				continue
			}
			if w.standby == 0 && !isolated && used < cfg.Bytes && ((cfg.Direct && takes < cfg.Takes) || (!cfg.Direct && checks < cfg.Checks)) {
				if f, ok := w.claimNext(owner.peer, now, cfg.Bytes-used); ok {
					if e := start(f); e != nil {
						return e
					}
					continue
				}
				if pf.peer.StandbyFor > 0 && !w.q.hasWork(owner.peer, now, false) {
					if id := pf.standbyTarget(); id != 0 && w.q.hasWork(id, now, true) {
						w.standby = id
						continue
					}
				}
				wake = ready
				poll = w.retryAlarm(now, pf.s.cfg.PollInterval)
			}
		}
		var rd *nntp.ResponseData
		select {
		case <-alarm:
			w.replyCheck = time.Time{}
			continue
		case <-poll:
			continue
		case <-wake:
			continue
		case <-t.errChan:
			common.SignalErrChan(t.errChan)
			if len(replies) > 0 {
				continue
			}
			return errConnLost
		case rd = <-replies:
		}
		if e := handle(rd); e != nil {
			broken = true
			return e
		}
	}
	return nil
}
