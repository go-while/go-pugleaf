package feed

import (
	"cmp"
	"container/heap"
	"errors"
	"hash/maphash"
	"os"
	"slices"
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
	admitted           uint64 // publication generation, including rows already claimed or deferred
	pending            map[string]*transitDelivery
	wake               chan struct{}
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

func (p *transitPeer) notify() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *transitPeer) requeue(row *transitDelivery) {
	row.owner = nil
	defer p.notify()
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
	// Only a rolling extension passes a byte budget. Leave a lax-only
	// ID unclaimed until it can start a window of its own.
	if space >= 0 && isolateTransitID(row.item.MessageID) {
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

// Benchmark only. The history service is authoritative for CHECK,
// reservations and expiry. Keep active articles and all queue budgets.
var externalOnly = os.Getenv("HIST_SOCKET") != "" && strings.Contains(os.Getenv("OH_OPT"), "y")

var inlineIDs = strings.Contains(os.Getenv("OH_OPT"), "j")

// Store short identifiers verbatim, including length. Long and empty
// identifiers stay in the string map, addressed by the stable FIFO slot.
type idKey [64]byte

func compactKey(id string) (k idKey, ok bool) {
	if !inlineIDs || len(id) == 0 || len(id) >= len(k) {
		return k, false
	}
	k[0] = byte(len(id))
	copy(k[1:], id)
	return k, true
}

type transitID struct {
	key idKey
	at  time.Duration // monotonic offset from the shard's first live ID
}

// A Message-ID and its active article always live under the same lock.
// Each shard owns its expiry FIFO. Capacity is shared across all shards.
type transitShard struct {
	mu       sync.Mutex
	articles map[string]*transitArticle
	seen     map[string]struct{}
	short    map[idKey]struct{}
	long     map[*transitID]string
	expiry   [][]transitID
	origin   time.Time
}

// Offers share the registry lock and take one shard, then destination locks
// in peer ID order. DropPeer has exclusive registry access. Workers release
// the peer lock before final removal. Accounting never takes another lock.
type TransitMemory struct {
	seed      maphash.Seed
	shards    [64]transitShard
	window    time.Duration
	maxIDs    int64
	ids       atomic.Int64
	nextPrune atomic.Pointer[time.Time]

	mu       sync.RWMutex
	peers    map[int64]*transitPeer
	stats    map[int64]Stats
	wake     map[int64]chan struct{}
	draining atomic.Bool

	accounting           sync.Mutex
	total, perPeer, used TransitLimit
	latest               time.Time
	full                 atomic.Bool
}

func NewTransitMemory(total, perPeer TransitLimit, window time.Duration, maxIDs int) *TransitMemory {
	q := &TransitMemory{wake: make(map[int64]chan struct{}), total: total, perPeer: perPeer, window: window, maxIDs: int64(maxIDs),
		seed: maphash.MakeSeed(), peers: make(map[int64]*transitPeer), stats: make(map[int64]Stats)}
	for i := range q.shards {
		s := &q.shards[i]
		s.articles = make(map[string]*transitArticle)
		s.seen = make(map[string]struct{})
		s.short = make(map[idKey]struct{})
		s.long = make(map[*transitID]string)
	}
	return q
}

func (q *TransitMemory) shard(id string) *transitShard {
	return &q.shards[maphash.String(q.seed, id)%uint64(len(q.shards))]
}

// Only a full history needs to reclaim space from other shards before
// admitting a new ID. Cache the earliest expiry to avoid a scan per CHECK
// while an overloaded relay is refusing traffic.
func (q *TransitMemory) reclaim(now time.Time) bool {
	if q.ids.Load() < q.maxIDs {
		return true
	}
	if at := q.nextPrune.Load(); at == nil || !now.Before(*at) {
		q.Prune(now)
	}
	return q.ids.Load() < q.maxIDs
}

func (s *transitShard) expire(q *TransitMemory, now time.Time) {
	if len(s.expiry) == 0 {
		return
	}
	elapsed := now.Sub(s.origin)
	if elapsed < q.window {
		return
	}
	cutoff := elapsed - q.window
	before := len(s.seen) + len(s.short)
	for len(s.expiry) > 0 {
		block := s.expiry[0]
		if block[0].at > cutoff {
			break
		}
		if block[0].key[0] != 0 {
			delete(s.short, block[0].key)
		} else {
			delete(s.seen, s.long[&block[0]])
			delete(s.long, &block[0])
		}
		block[0] = transitID{}
		if len(block) == 1 {
			s.expiry[0] = nil
			s.expiry = s.expiry[1:]
		} else {
			s.expiry[0] = block[1:]
		}
	}
	if removed := before - len(s.seen) - len(s.short); removed != 0 {
		q.ids.Add(-int64(removed))
	}
}

func (s *transitShard) remember(q *TransitMemory, id string, now time.Time) {
	// One time.Time per shard rather than one per entry. Sub retains
	// the monotonic clock when available, even across wall clock changes.
	if len(s.expiry) == 0 {
		s.origin = now
	}
	at := now.Sub(s.origin)
	// Connections can take their timestamps in a different order than
	// they acquire the lock. Keep the FIFO sorted across concurrent offers.
	var tail []transitID
	if n := len(s.expiry); n > 0 {
		tail = s.expiry[n-1]
		at = max(at, tail[len(tail)-1].at)
	}
	// Grow in blocks so an append never copies millions of live IDs
	// while other connections wait for this shard.
	if len(tail) == cap(tail) {
		tail = make([]transitID, 0, min(512, int(q.maxIDs)))
		s.expiry = append(s.expiry, tail)
	}
	key, ok := compactKey(id)
	tail = append(tail, transitID{key, at})
	s.expiry[len(s.expiry)-1] = tail
	if ok {
		s.short[key] = struct{}{}
	} else {
		id = strings.Clone(id)
		s.long[&tail[len(tail)-1]] = id
		s.seen[id] = struct{}{}
	}
}

func (s *transitShard) known(id string) bool {
	if key, ok := compactKey(id); ok {
		_, present := s.short[key]
		return present || s.articles[id] != nil
	}
	_, seen := s.seen[id]
	return seen || s.articles[id] != nil
}

// Keep exact shared limits without partitioning spare capacity. The high
// water mark preserves the window for callers arriving out of timestamp order.
func (q *TransitMemory) reserve(now time.Time, payload bool, size int64) (time.Time, error) {
	q.accounting.Lock()
	defer q.accounting.Unlock()
	if payload && !q.used.fits(q.total, size) {
		return now, ErrTransitFull
	}
	if q.ids.Load() >= q.maxIDs {
		return now, errHistoryFull
	}
	if payload {
		q.used.Articles++
		q.used.Bytes += size
		q.full.Store(!q.used.fits(q.total, 1))
	}
	if externalOnly && payload {
		return now, nil
	}
	if q.ids.Add(1) == 1 || now.After(q.latest) {
		q.latest = now
	}
	return q.latest, nil
}

var errHistoryFull = errors.New("transit history full")

// Check includes queued IDs even after the deduplication window expires.
func (q *TransitMemory) Check(id string, now time.Time) error {
	s := q.shard(id)
	s.mu.Lock()
	s.expire(q, now)
	known := s.known(id)
	s.mu.Unlock()
	if known {
		return ErrTransitDuplicate
	}
	if q.draining.Load() || q.full.Load() || (q.ids.Load() >= q.maxIDs && !q.reclaim(now)) {
		return ErrTransitFull
	}
	return nil
}

func (q *TransitMemory) RememberReject(id string, now time.Time) {
	if !q.tryRemember(id, now) && q.reclaim(now) {
		q.tryRemember(id, now)
	}
}

func (q *TransitMemory) tryRemember(id string, now time.Time) bool {
	q.mu.RLock()
	defer q.mu.RUnlock()
	s := q.shard(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(q, now)
	if !s.known(id) {
		at, err := q.reserve(now, false, 0)
		if err != nil {
			return false
		}
		s.remember(q, id, at)
	}
	return true
}

// Only the first admission to a new destination needs a registry write.
// Recheck the map under the write lock in case another offer won the race.
func (q *TransitMemory) lockPeers(items []Item) bool {
	q.mu.RLock()
	for _, it := range items {
		if q.peers[it.PeerID] == nil {
			q.mu.RUnlock()
			q.mu.Lock()
			return true
		}
	}
	return false
}

// Offer takes a validated article and the rows from Enqueuer.Select. It
// retains immutable strings and takes ownership of the wire chunks on
// success. The caller must not read or reuse them after admission.
// Empty selection still records the ID. A failure publishes nothing.
func (q *TransitMemory) Offer(a *models.Article, items []Item, now time.Time) error {
	// Only the reservation knows whether another shard took the final slot.
	// Prune outside all admission locks, then revalidate once from scratch.
	err := q.tryOffer(a, items, now)
	if err == errHistoryFull && q.reclaim(now) {
		err = q.tryOffer(a, items, now)
	}
	if err == errHistoryFull {
		return ErrTransitFull
	}
	return err
}

func (q *TransitMemory) tryOffer(a *models.Article, items []Item, now time.Time) error {
	id := a.MessageID
	size := int64(len(a.HeadersJSON)) + int64(len(a.BodyText)) + int64(a.TransitBody.RetainedBytes())
	byPeer := func(a, b Item) int { return cmp.Compare(a.PeerID, b.PeerID) }
	if len(items) > 1 && !slices.IsSortedFunc(items, byPeer) {
		items = slices.Clone(items)
		slices.SortStableFunc(items, byPeer)
	}
	if q.lockPeers(items) {
		defer q.mu.Unlock()
	} else {
		defer q.mu.RUnlock()
	}
	s := q.shard(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(q, now)
	if s.articles[id] != nil || (os.Getenv("HIST_SOCKET") == "" && s.known(id)) {
		return ErrTransitDuplicate
	}
	if q.draining.Load() {
		return ErrTransitFull
	}
	var local [4]*transitPeer
	peers := local[:0]
	defer func() {
		for _, p := range peers {
			if p != nil {
				p.mu.Unlock()
			}
		}
	}()
	var refs int64
	for i, it := range items {
		if i > 0 && items[i-1].PeerID == it.PeerID {
			peers = append(peers, nil)
			continue
		}
		p := q.peers[it.PeerID]
		if p == nil {
			p = &transitPeer{id: it.PeerID, wake: q.wake[it.PeerID], pending: make(map[string]*transitDelivery)}
		}
		p.mu.Lock()
		peers = append(peers, p)
		if !p.usage.fits(q.perPeer, size) {
			return ErrTransitFull
		}
		refs++
	}
	at, err := q.reserve(now, len(items) != 0, size)
	if err != nil {
		return err
	}
	if !externalOnly || len(items) == 0 {
		s.remember(q, id, at)
	}
	if len(items) == 0 {
		a.TransitBody.Recycle()
		return nil
	}
	stored := &transitArticle{size: size, article: models.Article{
		MessageID: id, HeadersJSON: a.HeadersJSON, BodyText: a.BodyText, TransitBody: a.TransitBody, Path: a.Path,
		Bytes: a.Bytes, Lines: a.Lines, ImportedAt: now, DateSent: a.DateSent, DateString: a.DateString,
	}}
	stored.refs.Store(refs)
	s.articles[id] = stored
	for i, it := range items {
		p := peers[i]
		if p == nil {
			continue
		}
		if q.peers[p.id] == nil {
			q.peers[p.id] = p
		}
		row := &transitDelivery{item: it, article: stored}
		p.admitted++
		p.pending[id] = row
		p.enqueue(row)
		p.usage.Articles++
		p.usage.Bytes += size
		p.notify()
	}
	return nil
}

func (q *TransitMemory) Usage(peer int64) (TransitLimit, TransitLimit) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	var usage TransitLimit
	if p := q.peers[peer]; p != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		usage = p.usage
	}
	q.accounting.Lock()
	defer q.accounting.Unlock()
	return q.used, usage
}

func (q *TransitMemory) Drain() {
	q.mu.Lock()
	q.draining.Store(true)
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

	// Only the rolling writer uses these, across successive windows.
	replyBase  time.Time
	standby    int64 // one turn for a primary observed while our own queue was empty
	replyTimer *time.Timer
	retryTimer *time.Timer
	replyCheck time.Time
}

// An advisory check only. ClaimAny takes ownership after the prior
// window is settled and revalidates the current queue under lock.
func (q *TransitMemory) hasWork(peer int64, now time.Time, standby bool) bool {
	q.mu.RLock()
	p := q.peers[peer]
	q.mu.RUnlock()
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.first != nil || len(p.deferred) > 0 && !now.Before(p.deferred[0].next) ||
		len(p.released) > 0 && (standby || !now.Before(p.released[0].next))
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
	w.q.mu.RLock()
	p := w.q.peers[peer]
	w.q.mu.RUnlock()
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
	out := make([]*models.Article, 0, len(ids))
	for _, id := range ids {
		s := q.shard(*id)
		s.mu.Lock()
		if a := s.articles[*id]; a != nil {
			a.escaped = true
			out = append(out, &a.article)
		}
		s.mu.Unlock()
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

// The last reference keeps an expired ID pinned until removal under
// its shard lock. No other lookup can borrow the buffer after deletion.
func (q *TransitMemory) forget(a *transitArticle) {
	id := a.article.MessageID
	s := q.shard(id)
	s.mu.Lock()
	delete(s.articles, id)
	q.accounting.Lock()
	q.used.Articles--
	q.used.Bytes -= a.size
	q.full.Store(!q.used.fits(q.total, 1))
	q.accounting.Unlock()
	s.mu.Unlock()
	// Also covers the last unclaimed delivery removed by DropPeer.
	// Claimed removals and snapshots can still have readers.
	if !a.escaped {
		a.article.TransitBody.Recycle()
	}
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
		for _, a := range w.final {
			w.q.forget(a)
		}
		clear(w.final)
		w.final = w.final[:0]
	}
	return nil
}

func (q *TransitMemory) DropPeer(peer int64, peers PeerSource) error {
	// Exclusive registry access excludes publication, including to existing
	// peers. The ready list alone cannot witness a new claim and deferral.
	q.mu.Lock()
	p := q.peers[peer]
	var generation uint64
	if p != nil {
		generation = p.admitted
	}
	q.mu.Unlock()
	if err := confirmPeerDrop(peers, peer); err != nil {
		return err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if p != q.peers[peer] || (p != nil && p.admitted != generation) {
		return errPeerRetained
	}
	if p != nil {
		p.mu.Lock()
		for _, row := range p.pending {
			if row.owner != nil {
				s := q.shard(row.article.article.MessageID)
				s.mu.Lock()
				row.article.escaped = true
				s.mu.Unlock()
			}
			if row.article.refs.Add(-1) == 0 {
				q.forget(row.article)
			}
		}
		p.pending = nil
		p.first, p.last = nil, nil
		p.deferred, p.released = nil, nil
		delete(q.peers, peer)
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
	var earliest time.Time
	for i := range q.shards {
		s := &q.shards[i]
		s.mu.Lock()
		s.expire(q, now)
		if len(s.expiry) > 0 {
			at := s.origin.Add(s.expiry[0][0].at).Add(q.window)
			if earliest.IsZero() || at.Before(earliest) {
				earliest = at
			}
		}
		s.mu.Unlock()
	}
	if q.ids.Load() >= q.maxIDs {
		q.nextPrune.Store(&earliest)
	} else {
		q.nextPrune.Store(nil)
	}
	return nil
}

// ready is obtained before Claim so an arrival between Claim and sleep
// cannot be missed. One outstanding wakeup is enough for a batch.
func (q *TransitMemory) ready(peer int64) <-chan struct{} {
	q.mu.RLock()
	ch := q.wake[peer]
	q.mu.RUnlock()
	if ch != nil {
		return ch
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.wake[peer] == nil {
		q.wake[peer] = make(chan struct{}, 1)
		if p := q.peers[peer]; p != nil {
			p.mu.Lock()
			p.wake = q.wake[peer]
			p.mu.Unlock()
		}
	}
	return q.wake[peer]
}
