package history

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func cacheTestID(i int) string {
	return fmt.Sprintf("<cache-test-%d@example.invalid>", i)
}

// cacheTestSetState sets Response and CachedEntryExpires of a cached item
func cacheTestSetState(c *MsgIdItemCache, id string, response int, expires time.Time) *MessageIdItem {
	item := c.GetORCreate(id)
	item.Mux.Lock()
	item.Response = response
	item.CachedEntryExpires = expires
	item.Mux.Unlock()
	return item
}

func cacheTestHas(c *MsgIdItemCache, id string) bool {
	s := c.shard(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.m[id]
	return ok
}

func cacheTestItems(c *MsgIdItemCache) int {
	_, items, _ := c.Stats()
	return items
}

func TestCacheGetORCreateConcurrentUnique(t *testing.T) {
	const workers = 8
	numIDs := 200000
	if testing.Short() {
		numIDs = 20000
	}
	ids := make([]string, numIDs)
	for i := range ids {
		ids[i] = cacheTestID(i)
	}

	c := newMsgIdItemCache()
	results := make([][]*MessageIdItem, workers)
	start := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		results[w] = make([]*MessageIdItem, numIDs)
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			// alternate direction so goroutines collide on inserts
			for j := 0; j < numIDs; j++ {
				i := j
				if w%2 == 1 {
					i = numIDs - 1 - j
				}
				results[w][i] = c.GetORCreate(ids[i])
			}
		}(w)
	}
	wg.Wait()
	t.Logf("%d goroutines x %d IDs took %v", workers, numIDs, time.Since(start))

	dupes := 0
	for i := 0; i < numIDs; i++ {
		first := results[0][i]
		if first == nil {
			t.Fatalf("GetORCreate returned nil for %s", ids[i])
		}
		if first.MessageId != ids[i] {
			t.Fatalf("item MessageId=%q want %q", first.MessageId, ids[i])
		}
		for w := 1; w < workers; w++ {
			if results[w][i] != first {
				dupes++
				break
			}
		}
	}
	if dupes > 0 {
		t.Fatalf("%d IDs got more than one distinct *MessageIdItem", dupes)
	}
	if got := cacheTestItems(c); got != numIDs {
		t.Fatalf("item count=%d want %d", got, numIDs)
	}
}

func TestCacheCleanExpiredEntries(t *testing.T) {
	c := newMsgIdItemCache()
	past := time.Now().Add(-time.Second)
	future := time.Now().Add(time.Hour)

	evictIDs := map[string]int{
		"<dupes-expired@t>": CaseDupes,
		"<error-expired@t>": CaseError,
		"<unset-expired@t>": 0,
		"<pass-expired@t>":  CasePass,
		"<retry-expired@t>": CaseRetry,
	}
	keepIDs := map[string]int{
		"<dupes-fresh@t>": CaseDupes,
		"<error-fresh@t>": CaseError,
		"<unset-fresh@t>": 0,
		"<lock-fresh@t>":  CaseLock,
		"<write-fresh@t>": CaseWrite,
	}
	for id, resp := range evictIDs {
		cacheTestSetState(c, id, resp, past)
	}
	for id, resp := range keepIDs {
		cacheTestSetState(c, id, resp, future)
	}
	// expired, but still within StuckEntryMaxAge
	cacheTestSetState(c, "<lock-expired@t>", CaseLock, past)
	cacheTestSetState(c, "<write-expired@t>", CaseWrite, past)

	if n := c.CleanExpiredEntries(); n != len(evictIDs) {
		t.Fatalf("CleanExpiredEntries evicted %d want %d", n, len(evictIDs))
	}
	for id := range evictIDs {
		if cacheTestHas(c, id) {
			t.Errorf("%s should have been evicted", id)
		}
	}
	for id := range keepIDs {
		if !cacheTestHas(c, id) {
			t.Errorf("%s should have been kept", id)
		}
	}
	for _, id := range []string{"<lock-expired@t>", "<write-expired@t>"} {
		if !cacheTestHas(c, id) {
			t.Errorf("%s should be kept while within StuckEntryMaxAge", id)
		}
	}

	// age the in-progress items beyond StuckEntryMaxAge
	old := StuckEntryMaxAge
	StuckEntryMaxAge = time.Minute
	t.Cleanup(func() { StuckEntryMaxAge = old })
	longAgo := time.Now().Add(-2 * time.Minute)
	cacheTestSetState(c, "<lock-expired@t>", CaseLock, longAgo)
	cacheTestSetState(c, "<write-expired@t>", CaseWrite, longAgo)

	if n := c.CleanExpiredEntries(); n != 2 {
		t.Fatalf("CleanExpiredEntries evicted %d stuck entries want 2", n)
	}
	for _, id := range []string{"<lock-expired@t>", "<write-expired@t>"} {
		if cacheTestHas(c, id) {
			t.Errorf("stuck %s should have been evicted", id)
		}
	}
	if got := cacheTestItems(c); got != len(keepIDs) {
		t.Fatalf("item count=%d want %d", got, len(keepIDs))
	}
}

// cacheTestWaitSweepBlockedRLock waits until a goroutine in CleanExpiredEntries is blocked in RWMutex.RLock
func cacheTestWaitSweepBlockedRLock(t *testing.T) {
	t.Helper()
	buf := make([]byte, 1<<20)
	deadline := time.Now().Add(testWait)
	for {
		n := runtime.Stack(buf, true)
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(g, "[sync.RWMutex.RLock") && strings.Contains(g, "(*MsgIdItemCache).CleanExpiredEntries") {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("CleanExpiredEntries never blocked on the item lock")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestCacheSweepKeepsClaimAfterCheck: an item claimed after the sweep found it expired,
// but before the sweep deletes it, must stay cached (one item per message-id while claimed).
func TestCacheSweepKeepsClaimAfterCheck(t *testing.T) {
	c := newMsgIdItemCache()
	id := "<claim-race@t>"
	item := cacheTestSetState(c, id, CaseDupes, time.Now().Add(-time.Second))
	s := c.shard(id)

	// hold the item so the sweep stops after its snapshot, before it reads the item state
	item.Mux.Lock()
	done := make(chan int, 1)
	go func() { done <- c.CleanExpiredEntries() }()
	cacheTestWaitSweepBlockedRLock(t)

	// keep the sweep out of its delete step, let it read the expired state, then claim
	s.mu.Lock()
	item.Mux.Unlock()
	item.Mux.Lock() // the waiting sweep reader goes first
	item.Response = CaseLock
	item.CachedEntryExpires = time.Now().Add(TmpCacheTTL)
	item.Mux.Unlock()
	s.mu.Unlock()

	select {
	case n := <-done:
		if n != 0 {
			t.Errorf("CleanExpiredEntries evicted %d want 0", n)
		}
	case <-time.After(testWait):
		t.Fatal("CleanExpiredEntries did not return")
	}
	if !cacheTestHas(c, id) {
		t.Fatal("claimed item was evicted")
	}
	if c.GetORCreate(id) != item {
		t.Fatal("GetORCreate returned a new item while the old one is claimed")
	}
}

func TestCacheZeroExpiresGetsTTL(t *testing.T) {
	c := newMsgIdItemCache()
	item := cacheTestSetState(c, "<zero@t>", CaseDupes, time.Time{})
	if n := c.CleanExpiredEntries(); n != 0 {
		t.Fatalf("evicted %d want 0", n)
	}
	item.Mux.RLock()
	expires := item.CachedEntryExpires
	item.Mux.RUnlock()
	if expires.IsZero() || !expires.After(time.Now()) {
		t.Fatalf("CachedEntryExpires=%v, want a time in the future", expires)
	}
	if !cacheTestHas(c, "<zero@t>") {
		t.Fatal("item with zero expiry should be kept")
	}
}

func TestCacheEvictedItemUntouched(t *testing.T) {
	c := newMsgIdItemCache()
	id := "<untouched@t>"
	past := time.Now().Add(-time.Second)
	item := cacheTestSetState(c, id, CaseDupes, past)

	if n := c.CleanExpiredEntries(); n != 1 {
		t.Fatalf("evicted %d want 1", n)
	}
	item.Mux.RLock()
	defer item.Mux.RUnlock()
	if item.MessageId != id || item.Response != CaseDupes || !item.CachedEntryExpires.Equal(past) {
		t.Fatalf("evicted item was modified: MessageId=%q Response=%x Expires=%v",
			item.MessageId, item.Response, item.CachedEntryExpires)
	}

	// Delete must not modify the item either
	item2 := c.GetORCreate("<delete@t>")
	item2.Response = CaseLock
	if !c.Delete("<delete@t>") {
		t.Fatal("Delete returned false for existing item")
	}
	if c.Delete("<delete@t>") {
		t.Fatal("Delete returned true for missing item")
	}
	if item2.MessageId != "<delete@t>" || item2.Response != CaseLock {
		t.Fatal("Delete modified the item")
	}
}

func TestCacheGetORCreateAfterEviction(t *testing.T) {
	c := newMsgIdItemCache()
	id := "<recreate@t>"
	old := cacheTestSetState(c, id, CaseDupes, time.Now().Add(-time.Second))
	if n := c.CleanExpiredEntries(); n != 1 {
		t.Fatalf("evicted %d want 1", n)
	}
	fresh := c.GetORCreate(id)
	if fresh == old {
		t.Fatal("GetORCreate after eviction returned the evicted item")
	}
	if fresh.MessageId != id || fresh.Response != 0 {
		t.Fatalf("fresh item MessageId=%q Response=%x", fresh.MessageId, fresh.Response)
	}
	if !fresh.CachedEntryExpires.After(time.Now()) {
		t.Fatalf("fresh item CachedEntryExpires=%v not in the future", fresh.CachedEntryExpires)
	}
	if c.GetORCreate(id) != fresh {
		t.Fatal("second GetORCreate returned a different item")
	}
}

func TestCacheStats(t *testing.T) {
	c := newMsgIdItemCache()
	total, occupied, items, maxChain, load := c.DetailedStats()
	if total != 256 || occupied != 0 || items != 0 || maxChain != 0 || load != 0 {
		t.Fatalf("empty cache stats: %d %d %d %d %v", total, occupied, items, maxChain, load)
	}

	const n = 1000
	for i := 0; i < n; i++ {
		c.GetORCreate(cacheTestID(i))
	}
	c.GetORCreate(cacheTestID(0)) // existing, must not count twice

	wantOccupied, wantMax := 0, 0
	for i := range c.shards {
		l := len(c.shards[i].m)
		if l > 0 {
			wantOccupied++
		}
		if l > wantMax {
			wantMax = l
		}
	}
	total, occupied, items, maxChain, load = c.DetailedStats()
	if total != 256 || occupied != wantOccupied || items != n || maxChain != wantMax {
		t.Fatalf("DetailedStats=(%d,%d,%d,%d) want (256,%d,%d,%d)", total, occupied, items, maxChain, wantOccupied, n, wantMax)
	}
	if load != float64(n)/256 {
		t.Fatalf("loadFactor=%v want %v", load, float64(n)/256)
	}
	b, it, mc := c.Stats()
	if b != total || it != items || mc != maxChain {
		t.Fatalf("Stats=(%d,%d,%d) mismatch DetailedStats", b, it, mc)
	}

	c.Clear()
	if _, occupied, items, _, _ = c.DetailedStats(); occupied != 0 || items != 0 {
		t.Fatalf("after Clear occupied=%d items=%d", occupied, items)
	}
}

// TestCacheLockLiveSkipsEvicted: LockLive got the entry from GetORCreate and waits for its
// Mux while the sweep evicts it; it must not return that detached entry but the live one, so
// two claims of one message-id always meet on the same item.
func TestCacheLockLiveSkipsEvicted(t *testing.T) {
	c := newMsgIdItemCache()
	id := "<lock-live@t>"
	old := c.GetORCreate(id)
	s := c.shard(id)

	old.Mux.Lock() // LockLive will block on this after GetORCreate handed out old
	got := make(chan *MessageIdItem, 1)
	go func() {
		item := c.LockLive(id)
		item.Mux.Unlock()
		got <- item
	}()
	cacheTestWaitBlocked(t, "[sync.", "(*MsgIdItemCache).LockLive") // RWMutex.Lock waits as [sync.Mutex.Lock]

	// what the sweep does to an expired entry: drop it and mark it, under both locks
	s.mu.Lock()
	delete(s.m, id)
	old.evicted = true
	s.mu.Unlock()
	old.Mux.Unlock()

	var item *MessageIdItem
	select {
	case item = <-got:
	case <-time.After(testWait):
		t.Fatal("LockLive did not return")
	}
	if item == old {
		t.Fatal("LockLive returned the evicted item: a claim on it is invisible to other peers")
	}
	if c.GetORCreate(id) != item {
		t.Fatal("the item LockLive returned is not the cached one")
	}
}

// TestCacheSweepMarksEvicted: the sweep marks what it drops, so a holder of the old pointer
// can tell.
func TestCacheSweepMarksEvicted(t *testing.T) {
	c := newMsgIdItemCache()
	old := cacheTestSetState(c, "<marked@t>", CaseDupes, time.Now().Add(-time.Second))
	if n := c.CleanExpiredEntries(); n != 1 {
		t.Fatalf("CleanExpiredEntries = %d, want 1", n)
	}
	old.Mux.RLock()
	defer old.Mux.RUnlock()
	if !old.evicted {
		t.Fatal("the sweep did not mark the evicted item")
	}
}

// cacheTestWaitBlocked waits until a goroutine whose stack holds fn is blocked in state
func cacheTestWaitBlocked(t *testing.T, state, fn string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	deadline := time.Now().Add(testWait)
	for {
		n := runtime.Stack(buf, true)
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(g, state) && strings.Contains(g, fn) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no goroutine in %s blocked in %s", fn, state)
		}
		time.Sleep(time.Millisecond)
	}
}
