package feed

import (
	"fmt"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// TransitPipeline controls one rolling MODE STREAM connection. Zero Takes
// retains the batch sender. Checks includes wanted articles awaiting a slot.
type TransitPipeline struct {
	Checks, Takes int
	Bytes         int64
	Direct        bool
}

func (p TransitPipeline) Validate() error {
	if p.Takes == 0 && !p.Direct {
		return nil
	}
	if p.Takes < 1 || p.Takes > 4096 || p.Checks < 1 || p.Checks > 4096 || p.Bytes < 1 {
		return fmt.Errorf("rolling transit needs CHECK and TAKETHIS windows in 1..4096 and a positive byte budget")
	}
	return nil
}

func (p TransitPipeline) depth() int {
	if p.Takes == 0 || p.Direct {
		return p.Takes
	}
	return max(p.Checks, p.Takes)
}

type flight struct {
	out      Outgoing
	attempts int
	offered  int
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

// sendWindow is the only writer. The existing demuxer reads concurrently.
// The first article is already claimed and may exceed the byte budget alone.
// Every other reservation covers both phases, even while waiting for a 238.
func (pf *peerFeed) sendWindow(t *streamTransport, owner batchOwner, first Outgoing, attempts int, cs *connStats, ready <-chan struct{}) (err error) {
	cfg := pf.s.cfg.Pipeline
	// A custom dialer may have supplied smaller request channels. This
	// goroutine consumes them too, so it must never block pushing into one.
	cfg.Checks = min(cfg.Checks, cap(t.rrCheck))
	cfg.Takes = min(cfg.Takes, cap(t.rrTake))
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
		offered += f.offered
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
		if cfg.Direct {
			f.offered = 1
			pending[id] = f
		}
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
			if n == len(ids) || checks+n == cfg.Checks || used >= cfg.Bytes {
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
		for _, id := range ids[:sent] {
			f := pending[*id]
			f.offered = 1
			pending[*id] = f
		}
		checks += sent
		return e
	}
	if e := start(flight{out: first, attempts: attempts}); e != nil {
		return e
	}
	checkReplies, takeReplies := t.demux.GetCheckResponseChan(), t.demux.GetTakeThisResponseChan()
	for len(pending) > 0 {
		if pf.stopping() {
			return errStopping
		}
		var wake <-chan struct{}
		// Handle buffered responses before writing more, including a peer's 400.
		if len(checkReplies) == 0 && len(takeReplies) == 0 {
			flush(true)
			select {
			case <-t.errChan:
				common.SignalErrChan(t.errChan)
				if len(checkReplies)+len(takeReplies) > 0 {
					continue
				}
				return errConnLost
			default:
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
			if used < cfg.Bytes && ((cfg.Direct && takes < cfg.Takes) || (!cfg.Direct && checks < cfg.Checks)) {
				if f, ok := w.claimNext(owner.peer, pf.s.now(), cfg.Bytes-used); ok {
					if e := start(f); e != nil {
						return e
					}
					continue
				}
				wake = ready
			}
		}
		var rd *nntp.ResponseData
		var rr *nntp.ReadRequest
		var take bool
		select {
		case <-wake:
			continue
		case <-t.errChan:
			common.SignalErrChan(t.errChan)
			if len(checkReplies)+len(takeReplies) > 0 {
				continue
			}
			return errConnLost
		case rd = <-checkReplies:
			rr = <-t.rrCheck
		case rd = <-takeReplies:
			rr = <-t.rrTake
			take = true
			takes--
		}
		expected := *rr.MsgID
		id, code, _, e := t.pairResult(rr, rd)
		if e != nil {
			return e
		}
		if id != expected {
			return fmt.Errorf("feed: peer %s answered for %s, expected %s", t.peerName, id, expected)
		}
		if !take && code == 238 {
			wanted = append(wanted, id)
			continue
		}
		if !take {
			checks--
		}
		r := Result{MessageID: id, Code: code, Transferred: take}
		switch {
		case code == 438 || code == 435 || code == 439 || code == 437:
		case take && (code == 239 || code == 235):
		case code == 431 || take && code == 436:
			r.Outcome = OutcomeDefer
			r.Err = fmt.Sprintf("stream reply %d", code)
		case !take && laxRefusedByPeer(code, id):
			refused++
		default:
			return denied(code, fmt.Errorf("feed: peer %s answered %d for %s", t.peerName, code, id))
		}
		settle(r, true)
	}
	return nil
}
