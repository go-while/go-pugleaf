package feed

import (
	"testing"
	"testing/synctest"
	"time"
)

// Hold a final 239 until the watcher and counter writer have seen stop.
// No actual network, polling or elapsed-time assertion is involved.
func TestSenderFinalCounters(t *testing.T) {
	for _, path := range []string{"stop", "reload", "standby"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newSndFixture(t, nil)
				const id, group = "<last@test.invalid>", "test.one"
				f.arts.add(group, sndArticle(id, group))
				if err := f.q.Enqueue([]Item{{PeerID: 1, MessageID: id, Newsgroup: group}}); err != nil {
					t.Fatal(err)
				}
				release := make(chan struct{})
				f.dial.newT = func() *sndTransport {
					return &sndTransport{reply: func(_ int, arts []Outgoing) ([]Result, int, error) {
						<-release
						return sndAcceptAll(arts), len(arts), nil
					}}
				}

				primary, other := sndPeer(1, "primary"), sndPeer(2, "other")
				primary.MaxConns = 2
				sender := primary.ID
				if path == "standby" {
					other.StandbyFor = primary.ID
					sender = other.ID
					if err := f.q.Release(primary.ID, id, "down", f.clock.Now().Add(time.Hour)); err != nil {
						t.Fatal(err)
					}
				}
				f.s.mu.Lock()
				f.s.startPeerLocked(primary, nil)
				pf := f.s.peers[primary.ID]
				if path == "standby" {
					pf.mu.Lock()
					pf.downSince = f.clock.Now()
					pf.mu.Unlock()
				}
				f.s.startPeerLocked(other, nil)
				f.s.mu.Unlock()
				synctest.Wait()

				if path == "reload" {
					go pf.stop() // the other feed must be able to keep running
				} else {
					go f.s.Stop()
				}
				synctest.Wait()
				close(release)
				synctest.Wait()
				st, ok := f.q.storedStats(sender)
				if !ok || st.Offered != 1 || st.Accepted != 1 {
					t.Errorf("missing final acceptance for peer %d: %+v", sender, st)
				}
				st, ok = f.q.storedStats(primary.ID)
				if !ok || st.QueueDepth != 0 || len(f.q.doneIDs()) != 1 {
					t.Errorf("stale final primary depth: %+v, done %v", st, f.q.doneIDs())
				}
			})
		})
	}
}
