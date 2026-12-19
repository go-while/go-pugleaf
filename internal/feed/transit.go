package feed

import (
	"container/heap"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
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
	refs    atomic.Int64
	escaped bool // a reader may outlive the delivery, so do not recycle its buffer
	size    int64
}

type transitDelivery struct {
	item     Item
	article  *transitArticle
	link     *transitDelivery // only linked while ready
	owner    *transitWorker
	next     time.Time
	released bool
}

// Only unowned rows are queued. Normal traffic is a FIFO with no
// extra list allocations. A standby can take released rows before their
// deadline, but must respect backoff on an explicit peer deferral.
type transitPeer struct {
	mu                 sync.Mutex
	id                 int64
	pending            map[string]*transitDelivery
	first, last        *transitDelivery
	deferred, released transitRetries
	usage              TransitLimit
}

type transitRetries []*transitDelivery

func (h transitRetries) Len() int           { return len(h) }
func (h transitRetries) Less(i, j int) bool { return h[i].next.Before(h[j].next) }
func (h transitRetries) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *transitRetries) Push(x any)        { *h = append(*h, x.(*transitDelivery)) }
func (h *transitRetries) Pop() any {
	i := len(*h) - 1
	row := (*h)[i]
	(*h)[i] = nil
	*h = (*h)[:i]
	return row
}

func (p *transitPeer) enqueue(row *transitDelivery) {
	if p.last == nil {
		p.first = row
	} else {
		p.last.link = row
	}
	p.last = row
}

func (p *transitPeer) requeue(row *transitDelivery) {
	row.owner = nil
	switch {
	case row.released:
		heap.Push(&p.released, row)
	case !row.next.IsZero():
		heap.Push(&p.deferred, row)
	default:
		row.link = p.first
		p.first = row
		if p.last == nil {
			p.last = row
		}
	}
}

// take checks the byte limit before changing ownership. Due retries take
// priority over fresh arrivals so continuous traffic cannot starve them.
func (p *transitPeer) take(w *transitWorker, now time.Time, standby bool, space int64) *transitDelivery {
	var h *transitRetries
	if len(p.deferred) > 0 && !now.Before(p.deferred[0].next) {
		h = &p.deferred
	}
	if len(p.released) > 0 && (standby || !now.Before(p.released[0].next)) && (h == nil || p.released[0].next.Before((*h)[0].next)) {
		h = &p.released
	}
	row := p.first
	if h != nil {
		row = (*h)[0]
	}
	if row == nil || space >= 0 && int64(row.outgoing().wireSize()) > space {
		return nil
	}
	if h != nil {
		heap.Pop(h)
	} else {
		p.first = row.link
		row.link = nil
		if p.first == nil {
			p.last = nil
		}
	}
	row.owner = w
	return row
}

func (row *transitDelivery) outgoing() Outgoing {
	return Outgoing{Article: &row.article.article, Newsgroup: row.item.Newsgroup}
}

type transitID struct {
	id string
	at time.Duration // monotonic offset from the queue's first live ID
}

// TransitMemory.mu protects admission, ID history and total usage. Only
// admission locks multiple peers, always under mu. A worker never takes
// mu while holding a peer lock. Registry writes take both mu and peersMu,
// so workers can look up a peer under peersMu alone.
type TransitMemory struct {
	mu                   sync.Mutex
	total, perPeer, used TransitLimit
	articles             map[string]*transitArticle
	peersMu              sync.RWMutex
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
	// Admission is serialized, so peer locks need no sorting. Collapse
	// duplicate destinations before locking to avoid taking a lock twice.
	var local [4]*transitPeer
	peers := local[:0]
	var selected map[int64]bool
	if len(items) > 1 {
		selected = make(map[int64]bool, len(items))
	}
	defer func() {
		for _, p := range peers {
			if p != nil {
				p.mu.Unlock()
			}
		}
	}()
	var refs int64
	for _, it := range items {
		if selected != nil {
			if selected[it.PeerID] {
				peers = append(peers, nil)
				continue
			}
			selected[it.PeerID] = true
		}
		p := q.peers[it.PeerID]
		if p == nil {
			p = &transitPeer{id: it.PeerID, pending: make(map[string]*transitDelivery)}
		}
		p.mu.Lock()
		peers = append(peers, p)
		if !p.usage.fits(q.perPeer, size) {
			return ErrTransitFull
		}
		refs++
	}
	q.remember(id, now)
	if len(items) == 0 {
		return nil
	}
	stored := &transitArticle{size: size, article: models.Article{
		MessageID: id, HeadersJSON: a.HeadersJSON, BodyText: a.BodyText, TransitBody: a.TransitBody, Path: a.Path,
		Bytes: a.Bytes, Lines: a.Lines, ImportedAt: now, DateSent: a.DateSent, DateString: a.DateString,
	}}
	stored.refs.Store(refs)
	q.articles[id] = stored
	q.used.Articles++
	q.used.Bytes += size
	for i, it := range items {
		p := peers[i]
		if p == nil {
			continue
		}
		if q.peers[p.id] == nil {
			q.peersMu.Lock()
			q.peers[p.id] = p
			q.peersMu.Unlock()
		}
		row := &transitDelivery{item: it, article: stored}
		p.pending[id] = row
		p.enqueue(row)
		p.usage.Articles++
		p.usage.Bytes += size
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
		p.mu.Lock()
		defer p.mu.Unlock()
		return q.used, p.usage
	}
	return q.used, TransitLimit{}
}

func (q *TransitMemory) Drain() {
	q.mu.Lock()
	q.draining = true
	q.mu.Unlock()
}

// A worker borrows rows from one peer at a time. A slow socket must never
// let a second connection reclaim a live row, even on a standby feed.
// The claim is released on settlement, retry or worker exit. A process
// restart discards the entire in-memory queue, so no lease timer is needed.
type transitWorker struct {
	q     *TransitMemory
	peer  *transitPeer
	held  []Item
	final []*transitArticle
}

func (w *transitWorker) Claim(peer int64, max int, now time.Time, _ time.Duration) ([]Item, error) {
	return w.claim(peer, max, now, false), nil
}
func (w *transitWorker) ClaimAny(peer int64, max int, now time.Time, _ time.Duration) ([]Item, error) {
	return w.claim(peer, max, now, true), nil
}

// The peer pointer identifies a single generation. A late reply from a
// standby must never settle rows added after the primary was dropped.
func (w *transitWorker) owned(peer int64, id string) *transitDelivery {
	if w.peer.id == peer {
		if row := w.peer.pending[id]; row != nil && row.owner == w {
			return row
		}
	}
	return nil
}

func (w *transitWorker) abandon() {
	if p := w.peer; p != nil && len(w.held) > 0 {
		p.mu.Lock()
		w.releaseHeld()
		p.mu.Unlock()
	}
}

func (w *transitWorker) releaseHeld() {
	for i := len(w.held) - 1; i >= 0; i-- {
		it := w.held[i]
		if row := w.owned(it.PeerID, it.MessageID); row != nil {
			w.peer.requeue(row)
		}
	}
	clear(w.held)
	w.held = w.held[:0]
}

func (w *transitWorker) claim(peer int64, max int, now time.Time, standby bool) []Item {
	w.q.peersMu.RLock()
	p := w.q.peers[peer]
	w.q.peersMu.RUnlock()
	if p != w.peer {
		w.abandon()
		w.peer = p
	}
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w.releaseHeld()
	for len(w.held) < max {
		row := p.take(w, now, standby, -1)
		if row == nil {
			break
		}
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
	out = make([]Outgoing, 0, len(items))
	if w.peer != nil {
		w.peer.mu.Lock()
		defer w.peer.mu.Unlock()
	}
	for _, it := range items {
		if w.peer != nil {
			if row := w.owned(it.PeerID, it.MessageID); row != nil {
				out = append(out, row.outgoing())
				continue
			}
		}
		gone = append(gone, it.MessageID)
	}
	return out, gone
}

// forget runs under q.mu after the final delivery relinquished the body.
// Until then the ID stays pinned even if its history window has expired.
func (q *TransitMemory) forget(a *transitArticle) {
	delete(q.articles, a.article.MessageID)
	q.used.Articles--
	q.used.Bytes -= a.size
}

func (w *transitWorker) Done(peer int64, ids []string) error {
	p := w.peer
	if p == nil {
		return nil
	}
	p.mu.Lock()
	for _, id := range ids {
		if row := w.owned(peer, id); row != nil {
			delete(p.pending, id)
			p.usage.Articles--
			p.usage.Bytes -= row.article.size
			if row.article.refs.Add(-1) == 0 {
				w.final = append(w.final, row.article)
			}
		}
	}
	p.mu.Unlock()
	if len(w.final) > 0 {
		w.q.mu.Lock()
		for _, a := range w.final {
			w.q.forget(a)
		}
		w.q.mu.Unlock()
		// After removal no new snapshots can escape. Never clear a buffer
		// borrowed by an external reader or an in-flight dropped peer.
		for _, a := range w.final {
			if !a.escaped && a.article.TransitBody != nil {
				a.article.TransitBody.Recycle()
			}
		}
		clear(w.final)
		w.final = w.final[:0]
	}
	return nil
}

func (q *TransitMemory) DropPeer(peer int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if p := q.peers[peer]; p != nil {
		p.mu.Lock()
		for _, row := range p.pending {
			if row.owner != nil {
				row.article.escaped = true
			}
			if row.article.refs.Add(-1) == 0 {
				q.forget(row.article)
			}
		}
		p.pending = nil
		p.first, p.last = nil, nil
		p.deferred, p.released = nil, nil
		q.peersMu.Lock()
		delete(q.peers, peer)
		q.peersMu.Unlock()
		p.mu.Unlock()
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
	if w.peer == nil {
		return nil
	}
	w.peer.mu.Lock()
	defer w.peer.mu.Unlock()
	if row := w.owned(peer, id); row != nil {
		row.item.Attempts++
		row.item.LastError = queueTrimError(reason)
		row.next, row.released = next, released
		w.peer.requeue(row)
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
		p.mu.Lock()
		s.QueueDepth = int64(len(p.pending))
		p.mu.Unlock()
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
