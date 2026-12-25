package feed

// Tests of the standby feed (plan peer-fallback-feed): while a primary's feed cannot connect,
// the peer with standby_for = primary sends the primary's queue and finishes the rows on the
// primary's id; when the primary connects again the standby stops.

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
	testkit "github.com/go-while/nntp-testkit"
)

// sbDialer wraps the fixture's dialer: the primary's connects fail while down is set, and every
// connection is remembered with the peer it was opened to.
type sbDialer struct {
	inner     Dialer
	down      atomic.Bool
	onlyFirst bool         // the primary's first connect works, every later one is refused
	dials     atomic.Int32 // the primary's connects
	mu        sync.Mutex
	conns     map[int64][]*sndTransport

	// refuseWait, if set, runs before a refused connect of the primary returns (it must not
	// fail the test: it runs on a worker goroutine).
	refuseWait func()
}

func (d *sbDialer) dial(p *models.Peer) (Transport, error) {
	if p.ID == 1 {
		n := d.dials.Add(1)
		if d.down.Load() || (d.onlyFirst && n > 1) {
			if d.refuseWait != nil {
				d.refuseWait()
			}
			return nil, errors.New("connection refused")
		}
	}
	t, err := d.inner(p)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.conns[p.ID] = append(d.conns[p.ID], t.(*sndTransport))
	d.mu.Unlock()
	return t, nil
}

// sent returns how often each message-id was sent over the connections to peer id.
func (d *sbDialer) sent(id int64) map[string]int {
	d.mu.Lock()
	conns := append([]*sndTransport(nil), d.conns[id]...)
	d.mu.Unlock()
	out := make(map[string]int)
	for _, t := range conns {
		for _, b := range t.batches() {
			for _, mid := range b {
				out[mid]++
			}
		}
	}
	return out
}

func sbFeed(s *Sender, id int64) *peerFeed {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peers[id]
}

func sbDown(s *Sender) bool {
	pf := sbFeed(s, 1)
	pf.mu.Lock()
	defer pf.mu.Unlock()
	return !pf.downSince.IsZero()
}

// sbSettle waits until the standby (peer 2, one connection) has started two own claims after
// the call: every ClaimAny it began while the primary was still down has finished by then.
func sbSettle(t *testing.T, f *sndFixture) {
	t.Helper()
	c := f.q.claimsOf(2)
	testkit.WaitFor(t, sndWait, "two more claims of the standby", func() bool { return f.q.claimsOf(2) >= c+2 })
}

// TestSenderStandbySendsPrimaryQueue: primary down -> the standby sends the backlog and the
// rows are done on the primary's id, each sent once; primary back -> the standby stops and
// new rows go to the primary.
func TestSenderStandbySendsPrimaryQueue(t *testing.T) {
	sb := &sbDialer{conns: make(map[int64][]*sndTransport)}
	f := newSndFixture(t, func(c *Config) {
		c.BackoffBase = time.Millisecond // the retry wait of the primary's worker, not an assertion
		c.BackoffMax = time.Millisecond
		sb.inner = c.Dial
		c.Dial = sb.dial
	})
	const group = "feed.test"
	var backlog []Item
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("<backlog%d@test.invalid>", i)
		f.arts.add(group, sndArticle(id, group))
		backlog = append(backlog, Item{PeerID: 1, MessageID: id, Newsgroup: group})
	}
	if err := f.q.Enqueue(backlog); err != nil {
		t.Fatal(err)
	}
	sb.down.Store(true)
	standby := sndPeer(2, "standby")
	standby.StandbyFor = 1
	f.peers.set(sndPeer(1, "primary"), standby)
	if err := f.s.Start(); err != nil {
		t.Fatal(err)
	}

	// Phase 1: the primary cannot connect, the standby sends its backlog.
	testkit.WaitFor(t, sndWait, "the backlog done on the primary's id", func() bool {
		n, _ := f.q.Depth(1)
		return n == 0 && len(sb.sent(2)) == len(backlog)
	})
	if got := sb.sent(1); len(got) != 0 {
		t.Fatalf("the primary sent %v while it could not connect", got)
	}
	for _, it := range backlog {
		if n := sb.sent(2)[it.MessageID]; n != 1 {
			t.Errorf("%s sent %d times by the standby, want 1", it.MessageID, n)
		}
	}

	// Phase 2: the primary connects again. It dials only for a batch of its own, so queue
	// rows until one of its connects worked (the standby may still take some meanwhile), and
	// wait until the standby has seen that it is back.
	sb.down.Store(false)
	next := 0
	testkit.WaitFor(t, sndWait, "the primary back", func() bool {
		if !sbDown(f.s) {
			return true
		}
		if n, _ := f.q.Depth(1); n == 0 {
			id := fmt.Sprintf("<probe%d@test.invalid>", next)
			next++
			f.arts.add(group, sndArticle(id, group))
			if err := f.q.Enqueue([]Item{{PeerID: 1, MessageID: id, Newsgroup: group}}); err != nil {
				t.Fatal(err)
			}
		}
		return false
	})
	sbSettle(t, f)
	standbyBefore := sb.sent(2)
	var fresh []Item
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("<fresh%d@test.invalid>", i)
		f.arts.add(group, sndArticle(id, group))
		fresh = append(fresh, Item{PeerID: 1, MessageID: id, Newsgroup: group})
	}
	if err := f.q.Enqueue(fresh); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, sndWait, "the fresh rows sent by the primary", func() bool {
		n, _ := f.q.Depth(1)
		got := sb.sent(1)
		for _, it := range fresh {
			if got[it.MessageID] == 0 {
				return false
			}
		}
		return n == 0
	})
	standbyAfter := sb.sent(2)
	for _, it := range fresh {
		if standbyAfter[it.MessageID] != 0 {
			t.Errorf("%s sent by the standby after the primary was back", it.MessageID)
		}
	}
	if len(standbyAfter) != len(standbyBefore) {
		t.Errorf("the standby sent %d ids after the primary was back, before %d", len(standbyAfter), len(standbyBefore))
	}
	// No row went out twice, over either path.
	prim := sb.sent(1)
	for id, n := range standbyAfter {
		if n+prim[id] != 1 {
			t.Errorf("%s sent %d times by the standby and %d by the primary, want once", id, n, prim[id])
		}
	}
	for id, n := range prim {
		if n+standbyAfter[id] != 1 {
			t.Errorf("%s sent %d times by the primary and %d by the standby, want once", id, n, standbyAfter[id])
		}
	}
}

// TestSenderStandbyStopsWhileOneConnectionWorks: with two primary connections, one refused
// and one working, a send on the working one clears "down" (it never dials again), so the
// standby takes none of the primary's new rows.
func TestSenderStandbyStopsWhileOneConnectionWorks(t *testing.T) {
	sb := &sbDialer{conns: make(map[int64][]*sndTransport), onlyFirst: true}
	f := newSndFixture(t, func(c *Config) {
		c.Batch = 1               // each primary worker claims its own row
		c.BackoffBase = time.Hour // the refused worker sleeps until Stop
		sb.inner = c.Dial
		c.Dial = sb.dial
	})
	// The first send (the working connection's) waits until the other worker's refused
	// connect has set "down", so the send that follows must clear it.
	// It runs on a worker goroutine, so it only waits (bounded by the hang guard) and never
	// fails the test itself.
	var gated, passed atomic.Bool
	f.dial.newT = func() *sndTransport {
		return &sndTransport{reply: func(_ int, arts []Outgoing) ([]Result, int, error) {
			if gated.CompareAndSwap(false, true) {
				limit := time.Now().Add(sndWait)
				for !sbDown(f.s) && time.Now().Before(limit) {
					time.Sleep(time.Millisecond)
				}
				passed.Store(sbDown(f.s))
			}
			return sndAcceptAll(arts), len(arts), nil
		}}
	}
	// A connect that works clears "down" as well. The refused connect returns only after the
	// working connection's first send began, so its "down" comes after that clear and only the
	// send can clear it (a refusal between the working connect and its clear left the gated
	// send waiting for a "down" that never came).
	sb.refuseWait = func() {
		limit := time.Now().Add(sndWait)
		for !gated.Load() && time.Now().Before(limit) {
			time.Sleep(time.Millisecond)
		}
	}
	const group = "feed.test"
	add := func(ids ...string) {
		for _, id := range ids {
			f.arts.add(group, sndArticle(id, group))
			if err := f.q.Enqueue([]Item{{PeerID: 1, MessageID: id, Newsgroup: group}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("<r0@test.invalid>", "<r1@test.invalid>")
	primary := sndPeer(1, "primary")
	primary.MaxConns = 2
	standby := sndPeer(2, "standby")
	standby.StandbyFor = 1
	f.peers.set(primary, standby)
	if err := f.s.Start(); err != nil {
		t.Fatal(err)
	}
	testkit.WaitFor(t, sndWait, "a send on the working connection after the refused one", func() bool {
		return passed.Load() && !sbDown(f.s)
	})
	sbSettle(t, f)
	before := len(sb.sent(2))
	fresh := []string{"<f0@test.invalid>", "<f1@test.invalid>", "<f2@test.invalid>"}
	add(fresh...)
	testkit.WaitFor(t, sndWait, "the fresh rows sent by the primary", func() bool {
		got := sb.sent(1)
		for _, id := range fresh {
			if got[id] == 0 {
				return false
			}
		}
		return true
	})
	if after := sb.sent(2); len(after) != before {
		t.Errorf("the standby sent %v while the primary had a working connection", after)
	}
}
