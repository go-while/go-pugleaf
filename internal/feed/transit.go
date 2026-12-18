package feed

import (
	"container/list"
	"errors"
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
	size    int64
}

type transitDelivery struct {
	item     Item
	next     time.Time
	released bool
}

type transitPeer struct {
	order   list.List
	pending map[string]*list.Element
	usage   TransitLimit
}

type transitID struct {
	id    string
	until time.Time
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
	draining             bool
	wake                 map[int64]chan struct{}
}

func NewTransitMemory(total, perPeer TransitLimit, window time.Duration, maxIDs int) *TransitMemory {
	return &TransitMemory{wake: make(map[int64]chan struct{}), total: total, perPeer: perPeer, window: window, maxIDs: maxIDs,
		articles: make(map[string]*transitArticle), peers: make(map[int64]*transitPeer),
		stats: make(map[int64]Stats), seen: make(map[string]struct{})}
}

func (q *TransitMemory) expire(now time.Time) {
	for len(q.expiry) > 0 {
		block := q.expiry[0]
		if now.Before(block[0].until) {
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
	until := now.Add(q.window)
	// Connections can take their timestamps in a different order than
	// they acquire the lock. Keep the FIFO sorted across concurrent offers.
	var tail []transitID
	if n := len(q.expiry); n > 0 {
		tail = q.expiry[n-1]
		if last := tail[len(tail)-1].until; until.Before(last) {
			until = last
		}
	}
	// Grow in blocks so an append never copies millions of live IDs
	// while every sender and intake connection waits for the lock.
	if len(tail) == cap(tail) {
		tail = make([]transitID, 0, min(512, q.maxIDs))
		q.expiry = append(q.expiry, tail)
	}
	q.seen[id] = struct{}{}
	q.expiry[len(q.expiry)-1] = append(tail, transitID{id, until})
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
// retains immutable strings and a read-only wire buffer, so the caller may recycle the input.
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
		Bytes: a.Bytes, Lines: a.Lines, ImportedAt: now,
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

func (q *TransitMemory) Claim(peer int64, max int, now time.Time, lease time.Duration) ([]Item, error) {
	return q.claim(peer, max, now, lease, false), nil
}

func (q *TransitMemory) ClaimAny(peer int64, max int, now time.Time, lease time.Duration) ([]Item, error) {
	return q.claim(peer, max, now, lease, true), nil
}

func (q *TransitMemory) claim(peer int64, max int, now time.Time, lease time.Duration, standby bool) []Item {
	q.mu.Lock()
	defer q.mu.Unlock()
	p := q.peers[peer]
	if p == nil || max <= 0 {
		return nil
	}
	var items []Item
	for el := p.order.Front(); el != nil && len(items) < max; el = el.Next() {
		row := el.Value.(*transitDelivery)
		if now.Before(row.next) && !(standby && row.released) {
			continue
		}
		row.next = now.Add(lease)
		row.released = false
		items = append(items, row.item)
	}
	return items
}

// The sender only reads these snapshots. A batch in flight keeps its
// references alive even if another worker settles the final delivery.
func (q *TransitMemory) GetArticlesByIDs(_ *string, ids []*string) ([]*models.Article, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]*models.Article, 0, len(ids))
	for _, id := range ids {
		if a := q.articles[*id]; a != nil {
			out = append(out, &a.article)
		}
	}
	return out, nil
}

// loadBatch preserves claim order without grouping by database or constructing
// a second index of concatenated group names and IDs for each receiving peer.
func (q *TransitMemory) loadBatch(items []Item) (out []Outgoing, gone []string) {
	out = make([]Outgoing, 0, len(items))
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, it := range items {
		if a := q.articles[it.MessageID]; a != nil {
			out = append(out, Outgoing{Article: &a.article, Newsgroup: it.Newsgroup})
		} else {
			gone = append(gone, it.MessageID)
		}
	}
	return out, gone
}

func (q *TransitMemory) settle(p *transitPeer, id string) {
	el := p.pending[id]
	if el == nil {
		return
	}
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
	}
}

func (q *TransitMemory) Done(peer int64, ids []string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if p := q.peers[peer]; p != nil {
		for _, id := range ids {
			q.settle(p, id)
		}
		if len(p.pending) == 0 {
			delete(q.peers, peer)
		}
	}
	return nil
}

func (q *TransitMemory) DropPeer(peer int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if p := q.peers[peer]; p != nil {
		for id := range p.pending {
			q.settle(p, id)
		}
		delete(q.peers, peer)
	}
	delete(q.stats, peer)
	delete(q.wake, peer)
	return nil
}

func (q *TransitMemory) Defer(peer int64, id, reason string, next time.Time) error {
	return q.retry(peer, id, reason, next, false)
}

func (q *TransitMemory) Release(peer int64, id, reason string, next time.Time) error {
	return q.retry(peer, id, reason, next, true)
}

func (q *TransitMemory) retry(peer int64, id, reason string, next time.Time, released bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if p := q.peers[peer]; p != nil {
		if el := p.pending[id]; el != nil {
			row := el.Value.(*transitDelivery)
			row.item.Attempts++
			row.item.LastError = queueTrimError(reason)
			row.next, row.released = next, released
		}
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
