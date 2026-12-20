package feed

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

// Resume each cleanup path after the independent selector has already
// observed the re-enabled peer and admitted an article. No timer or live
// worker is needed to reproduce the stale decision.
func TestSenderRechecksQueueRemoval(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, path := range []string{"orphan", "transition"} {
			t.Run(backend+"/"+path, func(t *testing.T) {
				var q SenderQueue
				if backend == "memory" {
					limit := TransitLimit{2, 1 << 20}
					q = NewTransitMemory(limit, limit, time.Minute, 10)
				} else {
					q, _ = qOpen(t)
				}
				f := newSndFixture(t, func(c *Config) { c.Queue = q })
				peer := sndPeer(7, "returning")
				f.peers.set(peer)
				a := sndArticle("<new@invalid>", "test.one")
				items := transitItems(a.MessageID, peer.ID)
				var err error
				if m, ok := q.(*TransitMemory); ok {
					err = m.Offer(a, items, qEpoch)
				} else {
					err = q.(*SQLiteQueue).Enqueue(items)
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := q.WriteStats(Stats{PeerID: peer.ID, Offered: 3}); err != nil {
					t.Fatal(err)
				}
				check := func() {
					t.Helper()
					stats, err := q.ReadStats()
					if err != nil || stats[peer.ID].QueueDepth != 1 || stats[peer.ID].Offered != 3 {
						t.Fatalf("lost queued article or counters: %v, %v", stats, err)
					}
				}
				if path == "orphan" {
					f.s.dropOrphans(nil) // old snapshot omitted this peer
				} else {
					f.s.transition(newPeerFeed(f.s, peer), nil, true)
				}
				check()

				peer.Enabled = false // inbound off, outbound still configured
				f.s.dropOrphans(nil)
				check()
				peer.OutEnabled = false
				f.peers.err = errors.New("peer list unavailable")
				f.s.dropOrphans(nil)
				check()
				f.peers.err = nil
				f.s.dropOrphans(nil)
				stats, err := q.ReadStats()
				if _, exists := stats[peer.ID]; err != nil || exists {
					t.Fatalf("disabled outgoing feed retained: %v, %v", stats, err)
				}
			})
		}
	}
}

type sndReenableDuringLookup struct {
	*sndPeerSource
	admit func()
}

func (p sndReenableDuringLookup) GetPeerByID(id int64) (*models.Peer, error) {
	// The catalog read already saw a removed peer, but the selector
	// reloads the restored destination before the read returns.
	p.admit()
	return nil, sql.ErrNoRows
}

func TestSenderAdmissionDuringRemoval(t *testing.T) {
	limit := TransitLimit{2, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 10)
	offer := func(id string) {
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 7), qEpoch); err != nil {
			t.Fatal(err)
		}
	}
	offer("<old@invalid>")
	source := sndReenableDuringLookup{&sndPeerSource{}, func() {
		if !q.mu.TryLock() {
			t.Fatal("reading peer database while holding the RAM queue lock")
		}
		q.mu.Unlock()
		offer("<new@invalid>")
	}}
	f := newSndFixture(t, func(c *Config) { c.Queue, c.Peers = q, source })
	f.s.dropOrphans(nil)
	w := &transitWorker{q: q}
	items, err := w.Claim(7, 2, qEpoch, time.Minute)
	if err != nil || len(items) != 2 || items[1].MessageID != "<new@invalid>" {
		t.Fatalf("lost concurrent admission: %v, %v", items, err)
	}
}
