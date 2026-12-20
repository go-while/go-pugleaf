package feed

import (
	"container/list"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

var (
	ErrTransitFull      = errors.New("transit memory limit reached")
	ErrTransitDuplicate = errors.New("transit message-id already known")
)

// TransitLimit counts retained articles and header + body bytes. The total
// counts a crosspost once, each peer counts its own outstanding deliveries.
type TransitLimit struct {
	Articles int
	Bytes    int64
}

func (u TransitLimit) fits(limit TransitLimit, size int64) bool {
	return u.Articles < limit.Articles && size <= limit.Bytes-u.Bytes
}

type transitArticle struct {
	article models.Article
	refs    int
	escaped bool // a reader may outlive the delivery, so do not recycle its buffer
	size    int64
}

type transitDelivery struct {
	item     Item
	owner    *transitWorker
	next     time.Time
	released bool
}

type transitPeer struct {
	order   list.List
	pending map[string]*list.Element
	usage   TransitLimit
}

type transitID struct {
	id string
	at time.Duration // monotonic offset from the queue's first live ID
}

// TransitMemory is both the sender's queue and its article source. All state
// changes, including publishing the ID and every delivery, share one lock.
// No storage or network calls run under it.
type TransitMemory struct {
	mu                   sync.Mutex
	total, perPeer, used TransitLimit
	articles             map[string]*transitArticle
	peers                map[int64]*transitPeer
	stats                map[int64]Stats
	window               time.Duration
	maxIDs               int
	seen                 map[string]struct{}
	expiry               [][]transitID
	origin               time.Time
	draining             bool
	wake                 map[int64]chan struct{}
}

func NewTransitMemory(total, perPeer TransitLimit, window time.Duration, maxIDs int) *TransitMemory {
	return &TransitMemory{wake: make(map[int64]chan struct{}), total: total, perPeer: perPeer, window: window, maxIDs: maxIDs,
		articles: make(map[string]*transitArticle), peers: make(map[int64]*transitPeer),
		stats: make(map[int64]Stats), seen: make(map[string]struct{})}
}

func (q *TransitMemory) expire(now time.Time) {
	if len(q.expiry) == 0 {
		return
	}
	elapsed := now.Sub(q.origin)
	if elapsed < q.window {
		return
	}
	cutoff := elapsed - q.window
	for len(q.expiry) > 0 {
		block := q.expiry[0]
		if block[0].at > cutoff {
			return
		}
		delete(q.seen, block[0].id)
		block[0] = transitID{}
		if len(block) == 1 {
			q.expiry[0] = nil
			q.expiry = q.expiry[1:]
		} else {
			q.expiry[0] = block[1:]
		}
	}
}

func (q *TransitMemory) remember(id string, now time.Time) {
	// One time.Time per queue rather than one per entry. Sub retains
	// the monotonic clock when available, even across wall clock changes.
	if len(q.expiry) == 0 {
		q.origin = now
	}
	at := now.Sub(q.origin)
	// Connections can take their timestamps in a different order than
	// they acquire the lock. Keep the FIFO sorted across concurrent offers.
	var tail []transitID
	if n := len(q.expiry); n > 0 {
		tail = q.expiry[n-1]
		at = max(at, tail[len(tail)-1].at)
	}
	// Grow in blocks so an append never copies millions of live IDs
	// while every sender and intake connection waits for the lock.
	if len(tail) == cap(tail) {
		tail = make([]transitID, 0, min(512, q.maxIDs))
		q.expiry = append(q.expiry, tail)
	}
	// A trimmed ID can share storage with an entire rejected header.
	id = strings.Clone(id)
	q.seen[id] = struct{}{}
	q.expiry[len(q.expiry)-1] = append(tail, transitID{id, at})
}

// Check includes queued IDs even after the deduplication window expires.
func (q *TransitMemory) Check(id string, now time.Time) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expire(now)
	if _, seen := q.seen[id]; q.articles[id] != nil || seen {
		return ErrTransitDuplicate
	}
	if q.draining || len(q.seen) >= q.maxIDs || !q.used.fits(q.total, 1) {
		return ErrTransitFull
	}
	return nil
}

func (q *TransitMemory) RememberReject(id string, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expire(now)
	if _, seen := q.seen[id]; len(q.seen) < q.maxIDs && q.articles[id] == nil && !seen {
		q.remember(id, now)
	}
}

// Offer takes a validated article and the rows from Enqueuer.Select. It
// retains immutable strings and takes ownership of the wire buffer on
// success. The caller must not read or reuse that buffer after admission.
// Empty selection still records the ID. A failure publishes nothing.
func (q *TransitMemory) Offer(a *models.Article, items []Item, now time.Time) error {
	id := a.MessageID
	size := int64(len(a.HeadersJSON)) + int64(len(a.BodyText)) + int64(a.TransitBody.RetainedBytes())
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expire(now)
	if _, seen := q.seen[id]; q.articles[id] != nil || seen {
		return ErrTransitDuplicate
	}
	if q.draining || len(q.seen) >= q.maxIDs || len(items) > 0 && !q.used.fits(q.total, size) {
		return ErrTransitFull
	}
	for _, it := range items {
		var usage TransitLimit
		if p := q.peers[it.PeerID]; p != nil {
			usage = p.usage
		}
		if !usage.fits(q.perPeer, size) {
			return ErrTransitFull
		}
	}
	q.remember(id, now)
	if len(items) == 0 {
		return nil
	}
	stored := &transitArticle{size: size, article: models.Article{
		MessageID: id, HeadersJSON: a.HeadersJSON, BodyText: a.BodyText, TransitBody: a.TransitBody, Path: a.Path,
		Bytes: a.Bytes, Lines: a.Lines, ImportedAt: now, DateSent: a.DateSent, DateString: a.DateString,
	}}
	q.articles[id] = stored
	q.used.Articles++
	q.used.Bytes += size
	for _, it := range items {
		p := q.peers[it.PeerID]
		if p == nil {
			p = &transitPeer{pending: make(map[string]*list.Element)}
			q.peers[it.PeerID] = p
		}
		if p.pending[id] != nil {
			continue
		}
		p.pending[id] = p.order.PushBack(&transitDelivery{item: it})
		p.usage.Articles++
		p.usage.Bytes += size
		stored.refs++
		if ch := q.wake[it.PeerID]; ch != nil {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	return nil
}

func (q *TransitMemory) Usage(peer int64) (TransitLimit, TransitLimit) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if p := q.peers[peer]; p != nil {
		return q.used, p.usage
	}
	return q.used, TransitLimit{}
}

func (q *TransitMemory) Drain() {
	q.mu.Lock()
	q.draining = true
	q.mu.Unlock()
}

// A worker processes one batch synchronously. A slow socket must never
// let a second connection reclaim a live batch, even on a standby feed.
// The claim is released on settlement, retry or worker exit. A process
// restart discards the entire in-memory queue, so no lease timer is needed.
type transitWorker struct {
	q       *TransitMemory
	held    []Item
	recycle []*models.TransitBody
}

func (w *transitWorker) Claim(peer int64, max int, now time.Time, _ time.Duration) ([]Item, error) {
	return w.claim(peer, max, now, false), nil
}
func (w *transitWorker) ClaimAny(peer int64, max int, now time.Time, _ time.Duration) ([]Item, error) {
	return w.claim(peer, max, now, true), nil
}

// owned is called with q.mu held. Dropping and re-adding a peer can
// replace a row while an old standby still has a response in flight.
func (w *transitWorker) owned(peer int64, id string) *transitDelivery {
	if p := w.q.peers[peer]; p != nil {
		if el := p.pending[id]; el != nil {
			row := el.Value.(*transitDelivery)
			if row.owner == w {
				return row
			}
		}
	}
	return nil
}

func (w *transitWorker) abandon() {
	w.q.mu.Lock()
	defer w.q.mu.Unlock()
	w.releaseHeld()
}

func (w *transitWorker) releaseHeld() {
	for _, it := range w.held {
		if row := w.owned(it.PeerID, it.MessageID); row != nil {
			row.owner = nil
		}
	}
	clear(w.held)
	w.held = w.held[:0]
}

func (w *transitWorker) claim(peer int64, max int, now time.Time, standby bool) []Item {
	q := w.q
	q.mu.Lock()
	defer q.mu.Unlock()
	w.releaseHeld()
	p := q.peers[peer]
	if p == nil || max <= 0 {
		return nil
	}
	for el := p.order.Front(); el != nil && len(w.held) < max; el = el.Next() {
		row := el.Value.(*transitDelivery)
		if row.owner != nil || now.Before(row.next) && !(standby && row.released) {
			continue
		}
		row.owner = w
		// Preserve standby eligibility if the worker exits before settlement.
		w.held = append(w.held, row.item)
	}
	return w.held
}

// The sender only reads these snapshots. A batch in flight keeps its
// references alive even if another worker settles the final delivery.
func (q *TransitMemory) GetArticlesByIDs(_ *string, ids []*string) ([]*models.Article, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]*models.Article, 0, len(ids))
	for _, id := range ids {
		if a := q.articles[*id]; a != nil {
			a.escaped = true
			out = append(out, &a.article)
		}
	}
	return out, nil
}

// loadBatch preserves claim order without grouping by database or constructing
// a second index of concatenated group names and IDs for each receiving peer.
func (w *transitWorker) loadBatch(items []Item) (out []Outgoing, gone []string) {
	q := w.q
	out = make([]Outgoing, 0, len(items))
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, it := range items {
		if a := q.articles[it.MessageID]; a != nil && w.owned(it.PeerID, it.MessageID) != nil {
			out = append(out, Outgoing{Article: &a.article, Newsgroup: it.Newsgroup})
		} else {
			gone = append(gone, it.MessageID)
		}
	}
	return out, gone
}

// settle runs under q.mu for a known pending delivery.
func (q *TransitMemory) settle(p *transitPeer, id string) *models.TransitBody {
	el := p.pending[id]
	p.order.Remove(el)
	delete(p.pending, id)
	a := q.articles[id]
	p.usage.Articles--
	p.usage.Bytes -= a.size
	a.refs--
	if a.refs == 0 {
		delete(q.articles, id)
		q.used.Articles--
		q.used.Bytes -= a.size
		if !a.escaped {
			return a.article.TransitBody
		}
	}
	return nil
}

func (w *transitWorker) Done(peer int64, ids []string) error {
	q := w.q
	q.mu.Lock()
	if p := q.peers[peer]; p != nil {
		for _, id := range ids {
			if w.owned(peer, id) != nil {
				if b := q.settle(p, id); b != nil {
					w.recycle = append(w.recycle, b)
				}
			}
		}
		if len(p.pending) == 0 {
			delete(q.peers, peer)
		}
	}
	q.mu.Unlock()
	for _, b := range w.recycle {
		b.Recycle()
	}
	clear(w.recycle)
	w.recycle = w.recycle[:0]
	return nil
}

// Called with q.mu held. Offers append and settlement only removes, so
// any surviving admission since the snapshot must change the tail.
func (q *TransitMemory) pendingTail(peer int64) *list.Element {
	if p := q.peers[peer]; p != nil {
		return p.order.Back()
	}
	return nil
}

func (q *TransitMemory) DropPeer(peer int64, peers PeerSource) error {
	q.mu.Lock()
	tail := q.pendingTail(peer)
	q.mu.Unlock()
	if err := confirmPeerDrop(peers, peer); err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pendingTail(peer) != tail {
		// The next reload can retry if the peer is still off.
		return errPeerRetained
	}
	if p := q.peers[peer]; p != nil {
		for id, el := range p.pending {
			// A standby can still be sending this peer's row. Even if another
			// peer settles last, its sender must not recycle a buffer in use.
			if el.Value.(*transitDelivery).owner != nil {
				q.articles[id].escaped = true
			}
			q.settle(p, id)
		}
		delete(q.peers, peer)
	}
	delete(q.stats, peer)
	delete(q.wake, peer)
	return nil
}

func (w *transitWorker) Defer(peer int64, id, reason string, next time.Time) error {
	return w.retry(peer, id, reason, next, false)
}

func (w *transitWorker) Release(peer int64, id, reason string, next time.Time) error {
	return w.retry(peer, id, reason, next, true)
}

func (w *transitWorker) retry(peer int64, id, reason string, next time.Time, released bool) error {
	w.q.mu.Lock()
	defer w.q.mu.Unlock()
	if row := w.owned(peer, id); row != nil {
		row.item.Attempts++
		row.item.LastError = queueTrimError(reason)
		row.next, row.released, row.owner = next, released, nil
	}
	return nil
}

func (q *TransitMemory) Depth(peer int64) (int64, error) {
	_, u := q.Usage(peer)
	return int64(u.Articles), nil
}

func (q *TransitMemory) WriteStats(s Stats) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.stats[s.PeerID] = s
	return nil
}

func (q *TransitMemory) ReadStats() (map[int64]Stats, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make(map[int64]Stats, len(q.stats))
	for id, s := range q.stats {
		s.QueueDepth = 0
		out[id] = s
	}
	for id, p := range q.peers {
		s := out[id]
		s.PeerID = id
		s.QueueDepth = int64(len(p.pending))
		out[id] = s
	}
	return out, nil
}

func (q *TransitMemory) Prune(now time.Time) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.expire(now)
	return nil
}

// ready is obtained before Claim so an arrival between Claim and sleep
// cannot be missed. One outstanding wakeup is enough for a batch.
func (q *TransitMemory) ready(peer int64) <-chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.wake[peer] == nil {
		q.wake[peer] = make(chan struct{}, 1)
	}
	return q.wake[peer]
}
