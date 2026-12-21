package feed

import (
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

func TestTransitIndependentPeerSettlement(t *testing.T) {
	const id = "<shared@test.invalid>"
	limit := TransitLimit{1, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 10)
	a := sndArticle(id, "test.one")
	b := models.NewTransitBody(4096)
	b.AppendWireLine([]byte("payload\r\n"))
	a.BodyText, a.TransitBody = "", b
	if err := q.Offer(a, transitItems(id, 1, 2, 2), qEpoch); err != nil {
		t.Fatal(err)
	}
	first := &transitWorker{q: q}
	rows, _ := first.Claim(1, 1, qEpoch, 0)
	out, _ := first.loadBatch(rows)
	if len(out) != 1 {
		t.Fatal("missing first delivery")
	}
	// Keep the index and first peer busy. Neither is needed to settle
	// the second delivery while the first still holds a reference.
	shard := q.shard(id)
	shard.mu.Lock()
	first.peer.mu.Lock()
	done := make(chan bool, 1)
	go func() {
		other := &transitWorker{q: q}
		rows, _ := other.Claim(2, 2, qEpoch, 0)
		shared, _ := other.loadBatch(rows)
		same := len(shared) == 1 && shared[0].Article == out[0].Article
		other.Done(2, []string{id, id})
		done <- same
	}()
	select {
	case same := <-done:
		if !same {
			t.Error("expected exactly one delivery sharing the article")
		}
	case <-time.After(sndWait):
		t.Error("second peer blocked by unrelated lock")
	}
	first.peer.mu.Unlock()
	shard.mu.Unlock()
	later := qEpoch.Add(2 * time.Minute)
	if q.Check(id, later) != ErrTransitDuplicate || b.RetainedBytes() == 0 {
		t.Fatal("live article lost after history expiry")
	}
	first.Done(1, []string{id})
	if q.Check(id, later) != nil || b.RetainedBytes() != 0 {
		t.Fatal("final delivery retained article")
	}
}

func TestTransitSimultaneousSettlementAndDrop(t *testing.T) {
	const count = 64
	limit := TransitLimit{count, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, count)
	ids := make([]string, count)
	for i := range ids {
		id := fmt.Sprintf("<%d@test.invalid>", i)
		ids[i] = id
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1, 2, 3, 4), qEpoch); err != nil {
			t.Fatal(err)
		}
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for peer := int64(1); peer <= 4; peer++ {
		w := &transitWorker{q: q}
		rows, _ := w.Claim(peer, count, qEpoch, 0)
		if len(rows) != count {
			t.Fatal("short claim")
		}
		wg.Go(func() { <-start; w.Done(peer, ids) })
	}
	wg.Go(func() { <-start; q.DropPeer(4, &sndPeerSource{}) })
	close(start)
	wg.Wait()
	for peer := int64(1); peer <= 4; peer++ {
		if all, p := q.Usage(peer); all != (TransitLimit{}) || p != (TransitLimit{}) {
			t.Fatalf("peer %d: total=%v peer=%v", peer, all, p)
		}
	}
	for i := range q.shards {
		if len(q.shards[i].articles) != 0 {
			t.Fatal("retained deliveries")
		}
	}
}

func TestTransitRetryPriority(t *testing.T) {
	const early, late, free, fresh = "<early@invalid>", "<late@invalid>", "<free@invalid>", "<fresh@invalid>"
	limit := TransitLimit{4, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 10)
	for _, id := range []string{late, early, free, fresh} {
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), qEpoch); err != nil {
			t.Fatal(err)
		}
	}
	w := &transitWorker{q: q}
	w.Claim(1, 3, qEpoch, 0)
	w.Defer(1, late, "wait", qEpoch.Add(2*time.Minute))
	w.Defer(1, early, "wait", qEpoch.Add(time.Minute))
	w.Release(1, free, "lost", qEpoch.Add(3*time.Minute))
	standby := &transitWorker{q: q}
	rows, _ := standby.ClaimAny(1, 4, qEpoch, 0)
	if len(rows) != 2 || rows[0].MessageID != free || rows[1].MessageID != fresh {
		t.Fatalf("standby: %v", rows)
	}
	standby.abandon()
	rows, _ = w.Claim(1, 4, qEpoch.Add(2*time.Minute), 0)
	if len(rows) != 3 || rows[0].MessageID != early || rows[1].MessageID != late || rows[2].MessageID != fresh {
		t.Fatalf("retry: %v", rows)
	}
	w.Done(1, []string{early, fresh})
	rows, _ = w.Claim(1, 4, qEpoch.Add(3*time.Minute), 0)
	if len(rows) != 2 || rows[0].MessageID != late || rows[1].MessageID != free {
		t.Fatalf("remaining: %v", rows)
	}
}

// A rolling sender can have hundreds of unacknowledged deliveries.
// Measure the cost of checking for more work while they are all busy.
func BenchmarkTransitBusyPeer(b *testing.B) {
	for _, n := range []int{1, 500, 4096} {
		b.Run(fmt.Sprintf("inflight%d", n), func(b *testing.B) {
			limit := TransitLimit{n, 1 << 26}
			q := NewTransitMemory(limit, limit, time.Minute, n)
			for i := range n {
				id := fmt.Sprintf("<%d@test.invalid>", i)
				if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), qEpoch); err != nil {
					b.Fatal(err)
				}
			}
			w := &transitWorker{q: q}
			if rows, _ := w.Claim(1, n, qEpoch, 0); len(rows) != n {
				b.Fatal("short claim")
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, ok := w.claimNext(1, qEpoch, 1<<20); ok {
					b.Fatal("reclaimed busy delivery")
				}
			}
		})
	}
}

// A stalled index must not serialize another ID, including its final
// delivery. Hold the lock throughout the other ID's entire lifetime.
func TestTransitIndependentIndexes(t *testing.T) {
	limit := TransitLimit{2, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 10)
	const id = "<other@test.invalid>"
	locked := &q.shards[0]
	if q.shard(id) == locked {
		locked = &q.shards[1]
	}
	locked.mu.Lock()
	defer locked.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), qEpoch); err != nil {
			done <- err
			return
		}
		later := qEpoch.Add(2 * time.Minute)
		if q.Check(id, later) != ErrTransitDuplicate {
			done <- fmt.Errorf("forgot active article")
			return
		}
		w := &transitWorker{q: q}
		w.Claim(1, 1, later, 0)
		w.Done(1, []string{id})
		done <- q.Check(id, later)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(sndWait):
		t.Fatal("unrelated index blocked delivery")
	}
}

func TestTransitSharedIDLimit(t *testing.T) {
	limit := TransitLimit{1, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 1)
	const a = "<one@test.invalid>"
	b := "<two@test.invalid>"
	for q.shard(a) == q.shard(b) {
		b = "x" + b
	}
	q.RememberReject(a, qEpoch)
	if q.Check(b, qEpoch) != ErrTransitFull {
		t.Fatal("shards exceeded shared ID limit")
	}
	if err := q.Offer(sndArticle(b, "test.one"), nil, qEpoch.Add(time.Minute)); err != nil {
		t.Fatal("expired ID in another shard blocked admission", err)
	}
	if q.Check(b, qEpoch.Add(time.Minute)) != ErrTransitDuplicate {
		t.Fatal("lost replacement ID")
	}
}

func TestTransitConcurrentAdmission(t *testing.T) {
	const count = 32
	limit := TransitLimit{count, 1 << 20}
	for _, ids := range []int{count, 4 * count} {
		q := NewTransitMemory(limit, TransitLimit{4 * count, 1 << 20}, time.Minute, ids)
		start := make(chan struct{})
		results := make(chan error, 4*count)
		for i := range 4 * count {
			go func() {
				id := fmt.Sprintf("<%d@test.invalid>", i/2)
				peers := []int64{1, 2, 2}
				if i%2 != 0 {
					peers = []int64{2, 2, 1}
				}
				<-start
				results <- q.Offer(sndArticle(id, "test.one"), transitItems(id, peers...), qEpoch)
			}()
		}
		close(start)
		accepted, duplicates := 0, 0
		for range 4 * count {
			select {
			case err := <-results:
				switch err {
				case nil:
					accepted++
				case ErrTransitDuplicate:
					duplicates++
				case ErrTransitFull:
				default:
					t.Fatal(err)
				}
			case <-time.After(sndWait):
				t.Fatal("opposite peer orders blocked admission")
			}
		}
		if accepted != count || duplicates != count || q.ids.Load() != count {
			t.Fatalf("accepted=%d duplicates=%d history=%d", accepted, duplicates, q.ids.Load())
		}
		for _, peer := range []int64{1, 2} {
			if all, p := q.Usage(peer); all.Articles != count || p != all {
				t.Fatalf("partial fanout to %d: %+v %+v", peer, all, p)
			}
		}
	}
}

// Pause the last reservation after its cheap capacity check. Model a
// concurrent reservation on another shard while accounting is locked.
func TestTransitHistoryLastSlot(t *testing.T) {
	for _, reject := range []bool{false, true} {
		limit := TransitLimit{4, 1 << 20}
		q := NewTransitMemory(limit, limit, time.Minute, 2)
		now := qEpoch.Add(time.Minute)
		old, winner, next := "expired", "live", "next"
		for q.shard(old) == q.shard(next) {
			old += "x"
		}
		for q.shard(winner) == q.shard(next) || q.shard(winner) == q.shard(old) {
			winner += "x"
		}
		q.RememberReject(old, qEpoch)
		q.accounting.Lock()
		done := make(chan error, 1)
		go func() {
			if reject {
				q.RememberReject(next, now)
				done <- nil
				return
			}
			done <- q.Offer(sndArticle(next, "test.one"), transitItems(next, 1, 2), now)
		}()
		s := q.shard(next)
		guard := time.NewTimer(sndWait)
		for s.mu.TryLock() {
			s.mu.Unlock()
			select {
			case <-guard.C:
				q.accounting.Unlock()
				t.Fatal("reservation did not reach accounting")
			default:
				runtime.Gosched()
			}
		}
		guard.Stop()
		other := q.shard(winner)
		other.mu.Lock()
		q.ids.Add(1)
		q.latest = now
		other.remember(q, winner, now)
		other.mu.Unlock()
		q.accounting.Unlock()
		if err := <-done; err != nil || q.Check(next, now) != ErrTransitDuplicate || q.Check(winner, now) != ErrTransitDuplicate {
			t.Fatalf("reject=%v: stale capacity, admission=%v", reject, err)
		}
		if q.ids.Load() != 2 || q.Check("extra", now) != ErrTransitFull {
			t.Fatal("live history limit lost")
		}
		for _, peer := range []int64{1, 2} {
			total, p := q.Usage(peer)
			if total != p || (!reject && p.Articles != 1) || (reject && p.Articles != 0) {
				t.Fatalf("charge %v %v", total, p)
			}
		}
	}
}
