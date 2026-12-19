package feed

import (
	"fmt"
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
	q.mu.Lock()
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
	q.mu.Unlock()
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
	wg.Go(func() { <-start; q.DropPeer(4) })
	close(start)
	wg.Wait()
	for peer := int64(1); peer <= 4; peer++ {
		if all, p := q.Usage(peer); all != (TransitLimit{}) || p != (TransitLimit{}) {
			t.Fatalf("peer %d: total=%v peer=%v", peer, all, p)
		}
	}
	if len(q.articles) != 0 {
		t.Fatal("retained deliveries")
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
