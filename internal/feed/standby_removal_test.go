package feed

import (
	"testing"
	"time"
)

// A standby selected the primary before reload stopped its feed. Both
// the old and new rows are pending but neither is in the ready FIFO
// when the catalog lookup returns.
func TestSenderStandbyDefersDuringRemoval(t *testing.T) {
	limit := TransitLimit{2, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Hour, 10)
	const peer = 7
	deferOffer := func(id string, due time.Time) {
		t.Helper()
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, peer), qEpoch); err != nil {
			t.Fatal(err)
		}
		w := &transitWorker{q: q}
		rows, err := w.ClaimAny(peer, 1, qEpoch, time.Minute)
		if err != nil || len(rows) != 1 || rows[0].MessageID != id {
			t.Fatalf("standby claim %s: %v, %v", id, rows, err)
		}
		if err := w.Defer(peer, id, "431", due); err != nil {
			t.Fatal(err)
		}
	}
	deferOffer("<old@invalid>", qEpoch.Add(2*time.Minute))
	source := sndReenableDuringLookup{&sndPeerSource{}, func() {
		if !q.mu.TryLock() {
			t.Fatal("lookup under registry lock")
		}
		q.mu.Unlock()
		deferOffer("<new@invalid>", qEpoch.Add(time.Minute))
	}}
	f := newSndFixture(t, func(c *Config) { c.Queue, c.Peers = q, source })
	f.s.dropOrphans(nil)
	if depth, err := q.Depth(peer); err != nil || depth != 2 {
		t.Fatalf("lost pending rows: depth=%d, err=%v", depth, err)
	}
	reader := &transitWorker{q: q}
	if early, err := reader.ClaimAny(peer, 2, qEpoch, time.Minute); err != nil || len(early) != 0 {
		t.Fatalf("ignored explicit deferral: %v, %v", early, err)
	}
	rows, err := reader.Claim(peer, 2, qEpoch.Add(time.Minute), time.Minute)
	if err != nil || len(rows) != 1 || rows[0].MessageID != "<new@invalid>" {
		t.Fatalf("lost deferred admission: %v, %v", rows, err)
	}
}
