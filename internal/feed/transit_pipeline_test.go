package feed

import (
	"bufio"
	"bytes"
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/peerstats"
	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

func rollingSender(t *testing.T, server *fakeserver.Server, window TransitPipeline, ids ...string) (*Sender, *TransitMemory) {
	t.Helper()
	return rollingSenderWithStats(t, server, window, nil, ids...)
}

func rollingSenderWithStats(t *testing.T, server *fakeserver.Server, window TransitPipeline, stats peerstats.Collector, ids ...string) (*Sender, *TransitMemory) {
	t.Helper()
	limit := TransitLimit{32, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 100)
	f := newSndFixture(t, func(c *Config) {
		c.Queue, c.Articles, c.Dial, c.Pipeline = q, q, nil, window
		c.Stats = stats
		c.ReloadInterval = time.Hour
	})
	f.peers.set(sndRowFor(server, nil))
	for _, id := range ids {
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), f.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.s.Start(); err != nil {
		t.Fatal(err)
	}
	return f.s, q
}

// Some peers reject an ID before asking for the body, or notice a duplicate
// only after receiving it. Each answer settles just that ID on the same socket.
func TestTransitRollingLegacyRefusals(t *testing.T) {
	const a, b, c = "<a@test.invalid>", "<b@test.invalid>", "<c@test.invalid>"
	for _, direct := range []bool{false, true} {
		cmd, replies := "CHECK", []string{"437 " + a, "439 " + b, "238 " + c}
		if direct {
			cmd, replies = "TAKETHIS", []string{"435 " + a, "438 " + b, "239 " + c}
		}
		t.Run(cmd, func(t *testing.T) {
			srv := fakeserver.New(t, fakeserver.Options{Handler: func(conn *fakeserver.Conn) {
				read := func(want string, body bool) bool {
					if line, err := conn.ReadLine(); err != nil || line != want {
						t.Errorf("want %q got %q (%v)", want, line, err)
						return false
					}
					if body {
						if _, err := conn.ReadDotBlock(); err != nil {
							t.Error(err)
							return false
						}
					}
					return true
				}
				if !read("MODE STREAM", false) {
					return
				}
				if err := conn.WriteLines("203 streaming"); err != nil {
					t.Error(err)
					return
				}
				for _, id := range []string{a, b, c} {
					if !read(cmd+" "+id, direct) {
						return
					}
				}
				if err := conn.WriteLines(replies...); err != nil {
					t.Error(err)
					return
				}
				if !direct && read("TAKETHIS "+c, true) {
					if err := conn.WriteLines("239 " + c); err != nil {
						t.Error(err)
					}
				}
			}})
			col := newSpsCollector()
			s, q := rollingSenderWithStats(t, srv, TransitPipeline{Checks: 3, Takes: 3, Bytes: 1 << 20, Direct: direct}, col, a, b, c)
			testkit.WaitFor(t, sndWait, "three outcomes", func() bool {
				got, _ := col.total(peerstats.Out)
				return got.Offered == 3
			})
			s.Stop()
			got, _ := col.total(peerstats.Out)
			u, _ := q.Usage(1)
			size := statsArticleBytes(Outgoing{Article: sndArticle(c, "test.one")})
			if u.Articles != 0 || got.Accepted != 1 || got.AccBytes != size || len(col.connected()) != 1 {
				t.Fatalf("remaining %+v, counters %+v", u, got)
			}
			if direct && (got.Refused != 2 || got.RejBytes != 2*size) || !direct && (got.Rejected != 2 || got.RejBytes != 0) {
				t.Fatalf("refusal counters %+v", got)
			}
		})
	}
}

// Withhold CHECK 2 until body 1, and the reply to body 1 until CHECK 3.
// Neither a fixed batch nor a synchronous sender can complete this exchange.
func TestTransitRollingOverlap(t *testing.T) {
	const a, b, c = "<a@test.invalid>", "<b@test.invalid>", "<c@test.invalid>"
	srv := fakeserver.New(t, fakeserver.Options{Handler: func(conn *fakeserver.Conn) {
		for _, step := range [][2]string{
			{"MODE STREAM", "203 streaming"},
			{"CHECK " + a, ""},
			{"CHECK " + b, "238 " + a},
			{"TAKETHIS " + a, "238 " + b},
			{"CHECK " + c, "239 " + a},
			{"TAKETHIS " + b, "438 " + c},
		} {
			line, err := conn.ReadLine()
			if err != nil || line != step[0] {
				t.Errorf("want %q got %q (%v)", step[0], line, err)
				return
			}
			if line == "TAKETHIS "+a || line == "TAKETHIS "+b {
				if _, err = conn.ReadDotBlock(); err != nil {
					t.Error(err)
					return
				}
			}
			if step[1] != "" {
				if err = conn.WriteLines(step[1]); err != nil {
					t.Error(err)
					return
				}
			}
		}
		if err := conn.WriteLines("239 " + b); err != nil {
			t.Error(err)
		}
	}})
	s, q := rollingSender(t, srv, TransitPipeline{Checks: 2, Takes: 1, Bytes: 1 << 20}, a, b, c)
	testkit.WaitFor(t, sndWait, "three settled deliveries", func() bool { u, _ := q.Usage(1); return u.Articles == 0 })
	s.Stop()
	stats, _ := q.ReadStats()
	if v := stats[1]; v.Accepted != 2 || v.Refused != 1 || v.Offered != 3 {
		t.Fatalf("stats %+v", v)
	}
}

func TestTransitRollingDirectDisconnect(t *testing.T) {
	const a, b, c = "<a@test.invalid>", "<b@test.invalid>", "<c@test.invalid>"
	srv := fakeserver.New(t, fakeserver.Options{Handler: func(conn *fakeserver.Conn) {
		if l, e := conn.ReadLine(); e != nil || l != "MODE STREAM" {
			t.Errorf("mode %q %v", l, e)
			return
		}
		if err := conn.WriteLines("203 streaming"); err != nil {
			t.Error(err)
			return
		}
		for _, id := range []string{a, b, c} {
			if l, e := conn.ReadLine(); e != nil || l != "TAKETHIS "+id {
				t.Errorf("unexpected %q %v", l, e)
				return
			}
			if _, err := conn.ReadDotBlock(); err != nil {
				t.Error(err)
				return
			}
			if id == b {
				if err := conn.WriteLines("239 " + a); err != nil {
					t.Error(err)
					return
				}
			}
		}
		// The third transfer refilled the slot freed by the first reply.
	}})
	s, q := rollingSender(t, srv, TransitPipeline{Checks: 2, Takes: 2, Direct: true, Bytes: 1 << 20}, a, b, c)
	testkit.WaitFor(t, sndWait, "disconnect releases both unanswered deliveries", func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		p := q.peers[1]
		if p != nil {
			p.mu.Lock()
			defer p.mu.Unlock()
		}
		if p == nil || len(p.pending) != 2 {
			return false
		}
		for _, id := range []string{b, c} {
			if p.pending[id] == nil {
				return false
			}
			row := p.pending[id]
			if row.owner != nil || row.item.Attempts != 1 {
				return false
			}
		}
		return true
	})
	s.Stop()
	if srv.Count("CHECK") != 0 {
		t.Fatal("direct sent CHECK")
	}
}

func TestTransitRollingBudget(t *testing.T) {
	const a, b = "<a@test.invalid>", "<b@test.invalid>"
	limit := TransitLimit{2, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 10)
	for _, id := range []string{a, b} {
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), qEpoch); err != nil {
			t.Fatal(err)
		}
	}
	w := &transitWorker{q: q}
	items, _ := w.Claim(1, 1, qEpoch, 0)
	out, _ := w.loadBatch(items)
	size := int64(out[0].wireSize())
	if _, ok := w.claimNext(1, qEpoch, size-1); ok {
		t.Fatal("over budget")
	}
	if f, ok := w.claimNext(1, qEpoch, size); !ok || f.out.Article.MessageID != b {
		t.Fatal("exact fit missed")
	}
	if err := w.Done(1, []string{a, b}); err != nil {
		t.Fatal(err)
	}
	if u, _ := q.Usage(1); u.Articles != 0 {
		t.Fatal("refill lost the first claim")
	}
}

func TestTransitRollingOutcomes(t *testing.T) {
	const a, b, c, d = "<a@test.invalid>", "<b@test.invalid>", "<c@test.invalid>", "<d@test.invalid>"
	srv := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
		Have: map[string]bool{a: true}, Defer431Once: map[string]bool{b: true}, Reject: map[string]bool{c: true},
	})})
	s, q := rollingSender(t, srv, TransitPipeline{Checks: 2, Takes: 1, Bytes: 1 << 20}, a, b, c, d)
	testkit.WaitFor(t, sndWait, "only 431 left", func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		p := q.peers[1]
		if p != nil {
			p.mu.Lock()
			defer p.mu.Unlock()
		}
		return p != nil && len(p.pending) == 1 && p.pending[b] != nil && p.pending[b].item.Attempts == 1
	})
	s.Stop()
	stats, _ := q.ReadStats()
	if v := stats[1]; v.Accepted != 1 || v.Refused != 1 || v.Rejected != 1 || v.Deferred != 1 || v.Offered != 4 {
		t.Fatalf("stats %+v", v)
	}
}

func TestTransitRollingStop(t *testing.T) {
	const id = "<stop@test.invalid>"
	waiting := make(chan struct{})
	srv := fakeserver.New(t, fakeserver.Options{Handler: func(conn *fakeserver.Conn) {
		if l, e := conn.ReadLine(); e != nil || l != "MODE STREAM" {
			t.Errorf("mode %q %v", l, e)
			return
		}
		if err := conn.WriteLines("203 streaming"); err != nil {
			t.Error(err)
			return
		}
		if l, e := conn.ReadLine(); e != nil || l != "CHECK "+id {
			t.Errorf("unexpected %q %v", l, e)
			return
		}
		close(waiting)
		_, _ = conn.ReadLine()
	}})
	s, q := rollingSender(t, srv, TransitPipeline{Checks: 1, Takes: 1, Bytes: 1}, id)
	select {
	case <-waiting:
	case <-time.After(sndWait):
		t.Fatal("no CHECK")
	}
	s.Stop()
	w := &transitWorker{q: q}
	if got, _ := w.Claim(1, 1, s.now().Add(time.Hour), 0); len(got) != 1 || got[0].MessageID != id {
		t.Fatalf("unanswered article lost or stranded: %v", got)
	}
}

func TestTransitRollingLimits(t *testing.T) {
	for _, n := range []int{65536, 131072} {
		if err := (TransitPipeline{Takes: n, Checks: n, Bytes: 1 << 30}).Validate(); err != nil {
			t.Errorf("window %d: %v", n, err)
		}
	}
	for _, p := range []TransitPipeline{{Direct: true}, {Takes: 1, Checks: 1}, {Takes: MaxTransitWindow + 1, Checks: 1, Bytes: 1}, {Takes: 1, Checks: MaxTransitWindow + 1, Bytes: 1}, {Takes: -1, Checks: 1, Bytes: 1}} {
		if p.Validate() == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}

func TestTransitSendBuffer(t *testing.T) {
	for _, p := range []TransitPipeline{{SendBufferBytes: -1}, {SendBufferBytes: 1}} {
		if p.Validate() == nil {
			t.Fatalf("accepted invalid buffer settings %+v", p)
		}
	}
	p := TransitPipeline{Checks: 1, Takes: 1, Bytes: 1, SendBufferBytes: 128 << 10}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestTransitRollingDepth(t *testing.T) {
	q := &TransitMemory{total: TransitLimit{100000, 1 << 30}, perPeer: TransitLimit{65536, 1 << 30}}
	p := TransitPipeline{Checks: 131072, Takes: 500, Bytes: 1 << 30}
	if n := p.depth(q); n != 65536 {
		t.Fatalf("peer limit: %d", n)
	}
	p.Bytes = 1024
	if n := p.depth(q); n != 2 {
		t.Fatalf("byte bound: %d", n)
	}
	p.Bytes, p.Direct = 1<<30, true
	if n := p.depth(q); n != 500 {
		t.Fatalf("direct: %d", n)
	}
}

// Withhold A until B's body has been acknowledged. The 239 for B
// occupies a CHECK position on the wire and the 438 for A a TAKETHIS
// position. Neither can be matched by position or by command type.
func TestTransitRollingReorderedReplies(t *testing.T) {
	const a, b = "<a@test.invalid>", "<b@test.invalid>"
	srv := fakeserver.New(t, fakeserver.Options{Handler: func(conn *fakeserver.Conn) {
		for _, step := range [][2]string{
			{"MODE STREAM", "203 streaming"},
			{"CHECK " + a, ""},
			{"CHECK " + b, "238 " + b},
			{"TAKETHIS " + b, "239 " + b},
		} {
			line, err := conn.ReadLine()
			if err != nil || line != step[0] {
				t.Errorf("want %q got %q (%v)", step[0], line, err)
				return
			}
			if line == "TAKETHIS "+b {
				if _, err := conn.ReadDotBlock(); err != nil {
					t.Error(err)
					return
				}
			}
			if step[1] != "" {
				if err = conn.WriteLines(step[1]); err != nil {
					t.Error(err)
					return
				}
			}
		}
		if err := conn.WriteLines("438 " + a); err != nil {
			t.Error(err)
		}
	}})
	s, q := rollingSender(t, srv, TransitPipeline{Checks: 65536, Takes: 1, Bytes: 1 << 20}, a, b)
	testkit.WaitFor(t, sndWait, "reordered replies settled", func() bool { u, _ := q.Usage(1); return u.Articles == 0 })
	s.Stop()
	stats, _ := q.ReadStats()
	if v := stats[1]; v.Accepted != 1 || v.Refused != 1 || v.Offered != 2 || v.Deferred != 0 {
		t.Fatalf("stats %+v", v)
	}
}

// A burst can end in a disconnect while completed replies are still in
// the demuxer's channel. Keep the acknowledged prefix, retry only the rest.
func TestTransitRollingCheckDisconnect(t *testing.T) {
	ids := []string{"<a@invalid>", "<b@invalid>", "<c@invalid>", "<d@invalid>"}
	srv := fakeserver.New(t, fakeserver.Options{Handler: func(conn *fakeserver.Conn) {
		if l, e := conn.ReadLine(); e != nil || l != "MODE STREAM" {
			t.Errorf("mode %q %v", l, e)
			return
		}
		if err := conn.WriteLines("203 streaming"); err != nil {
			t.Error(err)
			return
		}
		for _, id := range ids {
			if l, e := conn.ReadLine(); e != nil || l != "CHECK "+id {
				t.Errorf("got %q %v", l, e)
				return
			}
		}
		if err := conn.WriteLines("438 "+ids[0], "438 "+ids[1], "431 "+ids[2]); err != nil {
			t.Error(err)
		}
	}})
	s, q := rollingSender(t, srv, TransitPipeline{Checks: 4, Takes: 1, Bytes: 1 << 20}, ids...)
	testkit.WaitFor(t, sndWait, "retry only deferred and unanswered IDs", func() bool {
		q.mu.RLock()
		defer q.mu.RUnlock()
		p := q.peers[1]
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.pending) != 2 {
			return false
		}
		for _, id := range ids[2:] {
			if row := p.pending[id]; row == nil || row.owner != nil || row.item.Attempts != 1 {
				return false
			}
		}
		return true
	})
	s.Stop()
	stats, _ := q.ReadStats()
	if v := stats[1]; v.Refused != 2 || v.Deferred != 2 || v.Offered != 4 {
		t.Fatalf("stats %+v", v)
	}
}

// Settling b advances the clock past a's deadline. A reply for a that
// arrived during settlement must keep this connection usable for c.
func TestTransitRollingMissingReply(t *testing.T) {
	testRollingReplyExpiry(t, false)
}

func TestTransitRollingReplyDuringSettlement(t *testing.T) {
	testRollingReplyExpiry(t, true)
}

func testRollingReplyExpiry(t *testing.T, buffered bool) {
	t.Helper()
	const a, b, c = "<a@test.invalid>", "<b@test.invalid>", "<c@test.invalid>"
	for _, direct := range []bool{false, true} {
		cmd, reply := "CHECK ", "438 "
		if direct {
			cmd, reply = "TAKETHIS ", "239 "
		}
		t.Run(cmd[:len(cmd)-1], func(t *testing.T) {
			limit := TransitLimit{32, 1 << 20}
			q := NewTransitMemory(limit, limit, time.Minute, 100)
			settling, resume := make(chan struct{}), make(chan struct{})
			delivered, exchanged := make(chan struct{}), make(chan struct{})
			var stream *streamTransport
			f := newSndFixture(t, func(cfg *Config) {
				cfg.Queue, cfg.Articles, cfg.Dial = q, q, nil
				cfg.Pipeline = TransitPipeline{Checks: 2, Takes: 2, Direct: direct, Bytes: 1 << 20}
				cfg.ReloadInterval, cfg.BackoffBase, cfg.BackoffMax = time.Hour, time.Hour, time.Hour
				cfg.ReadTimeout = time.Minute
				clock := cfg.Clock.(*sndClock)
				cfg.Delivered = func(ids []string) {
					if buffered && len(ids) == 1 {
						switch ids[0] {
						case a:
							close(delivered)
							return
						case c:
							close(exchanged)
							return
						}
					}
					if len(ids) != 1 || ids[0] != b {
						t.Errorf("unexpected settlement %v", ids)
					}
					if buffered {
						close(settling)
						<-resume
					}
					clock.Advance(time.Minute)
				}
			})
			dial := f.s.cfg.Dial
			f.s.cfg.Dial = func(p *models.Peer) (Transport, error) {
				tr, err := dial(p)
				if err == nil {
					stream = tr.(*streamTransport)
				}
				return tr, err
			}
			closed := make(chan struct{})
			srv := fakeserver.New(t, fakeserver.Options{Handler: func(conn *fakeserver.Conn) {
				defer close(closed)
				if l, e := conn.ReadLine(); e != nil || l != "MODE STREAM" {
					t.Errorf("mode %q %v", l, e)
					return
				}
				if err := conn.WriteLines("203 streaming"); err != nil {
					t.Error(err)
					return
				}
				for _, id := range []string{a, b} {
					if l, e := conn.ReadLine(); e != nil || l != cmd+id {
						t.Errorf("expected %s%s got %q %v", cmd, id, l, e)
						return
					}
					if direct {
						if _, err := conn.ReadDotBlock(); err != nil {
							t.Error(err)
							return
						}
					}
				}
				if err := conn.WriteLines(reply + b); err != nil {
					t.Error(err)
					return
				}
				if buffered {
					select {
					case <-settling:
					case <-time.After(sndWait):
						t.Error("waiting for settlement")
						return
					}
					if err := conn.WriteLines(reply + a); err != nil {
						t.Error(err)
						return
					}
					// Teardown can still settle a buffered reply. Only another
					// exchange on this same socket rules out a spurious timeout.
					if l, err := conn.ReadLine(); err != nil || l != cmd+c {
						t.Errorf("expected %s%s on original connection, got %q %v", cmd, c, l, err)
						return
					}
					if direct {
						if _, err := conn.ReadDotBlock(); err != nil {
							t.Error(err)
							return
						}
					}
					if err := conn.WriteLines(reply + c); err != nil {
						t.Error(err)
					}
					conn.ReadLine() // keep the socket open until Stop
					return
				}
				if l, err := conn.ReadLine(); err == nil {
					t.Errorf("refilled after unanswered %s expired: %q", a, l)
				}
			}})
			f.peers.set(sndRowFor(srv, nil))
			for _, id := range []string{a, b, c} {
				if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), f.clock.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.s.Start(); err != nil {
				t.Fatal(err)
			}
			defer f.s.Stop()
			if buffered {
				func() {
					defer close(resume)
					select {
					case <-settling:
					case <-time.After(sndWait):
						t.Fatal("waiting for settlement")
					}
					testkit.WaitFor(t, sndWait, "reply buffered during settlement", func() bool {
						return len(stream.demux.GetCheckResponseChan())+len(stream.demux.GetTakeThisResponseChan()) > 0
					})
				}()
				select {
				case <-exchanged:
					select {
					case <-delivered:
					default:
						t.Fatal("third reply settled before buffered reply")
					}
				case <-closed:
					t.Fatal("timed out despite buffered reply")
				case <-time.After(sndWait):
					t.Fatal("waiting for exchange following buffered reply")
				}
				return
			}
			select {
			case <-closed:
			case <-time.After(sndWait):
				t.Fatal("waiting for sender to close the connection")
			}
			// Closing the socket interrupts the reader. Wait for sender cleanup
			// independently, before Stop can release any unfinished claims.
			p := q.peers[1]
			testkit.WaitFor(t, sndWait, "retry after reader exit", func() bool {
				p.mu.Lock()
				defer p.mu.Unlock()
				return p.pending[a] != nil && p.pending[a].owner == nil
			})
			standby := &transitWorker{q: q}
			defer standby.abandon()
			items, err := standby.ClaimAny(1, 3, f.clock.Now().Add(2*time.Hour), 0)
			if err != nil || len(items) != 2 {
				t.Fatalf("standby got %v, %v", items, err)
			}
			want := map[string]int{a: 1, c: 0}
			for _, item := range items {
				if n, ok := want[item.MessageID]; !ok || n != item.Attempts {
					t.Errorf("unexpected retry %+v", item)
				}
				delete(want, item.MessageID)
			}
		})
	}
}

func TestTransitRollingReplyTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := transitWorker{replyBase: time.Now()}
		pending := map[string]flight{"a": {stage: awaitCheck}}
		if ch, err := w.watchReplies(pending, time.Now(), -1); ch != nil || err != nil {
			t.Fatal("disabled timeout armed")
		}
		ch, err := w.watchReplies(pending, time.Now(), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		<-ch
		pending["a"] = flight{stage: awaitBody}
		pending["b"] = flight{stage: awaitTake, sent: time.Since(w.replyBase)}
		ch, err = w.watchReplies(pending, time.Now(), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		<-ch
		if _, err := w.watchReplies(pending, time.Now(), time.Minute); err == nil {
			t.Fatal("missing TAKETHIS reply did not time out")
		}
	})
}

type failSecondTake struct {
	writer *bufio.Writer
	stream *streamTransport
}

func (w failSecondTake) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte("TAKETHIS <b@test.invalid>")) {
		// The reader has already published A's reply as the writer loses B.
		w.stream.demux.GetTakeThisResponseChan() <- nntp.GetResponseData(0, 239, "<a@test.invalid>", nil)
		return 0, io.ErrClosedPipe
	}
	n, err := w.writer.Write(p)
	if err == nil {
		err = w.writer.Flush()
	}
	return n, err
}

func TestTransitRollingWriteFailure(t *testing.T) {
	const a, b = "<a@test.invalid>", "<b@test.invalid>"
	srv := fakeserver.New(t, fakeserver.Options{Handler: func(c *fakeserver.Conn) {
		if l, e := c.ReadLine(); e != nil || l != "MODE STREAM" {
			t.Errorf("mode %q %v", l, e)
			return
		}
		if e := c.WriteLines("203 streaming"); e != nil {
			t.Error(e)
			return
		}
		for {
			if _, e := c.ReadLine(); e != nil {
				return
			}
		}
	}})
	tr := sndDialReal(t, srv, nil).(*streamTransport)
	tr.conn.TextConn.W = bufio.NewWriter(failSecondTake{tr.conn.TextConn.W, tr})
	limit := TransitLimit{32, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 100)
	f := newSndFixture(t, func(cfg *Config) {
		cfg.Queue, cfg.Articles = q, q
		cfg.Dial = func(*models.Peer) (Transport, error) { return tr, nil }
		cfg.Pipeline = TransitPipeline{Checks: 2, Takes: 2, Direct: true, Bytes: 1 << 20}
		cfg.BackoffBase, cfg.BackoffMax = time.Hour, time.Hour
	})
	f.peers.set(sndRowFor(srv, nil))
	for _, id := range []string{a, b} {
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), f.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.s.Start(); err != nil {
		t.Fatal(err)
	}
	defer f.s.Stop()
	p := q.peers[1]
	testkit.WaitFor(t, sndWait, "retry B", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.pending[b] != nil && p.pending[b].item.Attempts == 1
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending[a] != nil {
		t.Fatal("retried acknowledged article")
	}
	if tr.demux.GetCheckResponseChan() != tr.demux.GetTakeThisResponseChan() {
		t.Fatal("mixed replies can overtake one another")
	}
}

// Advance just after the writer samples the send time. Its first claim
// still sees the old clock. No further article or response wakes it.
type advanceOnSend struct {
	*sndClock
	calls atomic.Int32
}

func (c *advanceOnSend) Now() time.Time {
	now := c.sndClock.Now()
	if c.calls.Add(-1) == 0 {
		c.Advance(time.Second)
	}
	return now
}

func TestTransitRollingDueRetry(t *testing.T) {
	const a, b = "<a@test.invalid>", "<b@test.invalid>"
	limit := TransitLimit{32, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 100)
	f := newSndFixture(t, func(cfg *Config) {
		cfg.Queue, cfg.Articles, cfg.Dial = q, q, nil
		cfg.Pipeline = TransitPipeline{Checks: 2, Takes: 2, Direct: true, Bytes: 1 << 20}
		cfg.ReloadInterval = time.Hour
	})
	clock := &advanceOnSend{sndClock: f.clock}
	f.s.cfg.Clock = clock
	dial := f.s.cfg.Dial
	f.s.cfg.Dial = func(p *models.Peer) (Transport, error) {
		tr, err := dial(p)
		clock.calls.Store(2) // statsConnected and sendTake
		return tr, err
	}
	seen := make(chan struct{})
	srv := fakeserver.New(t, fakeserver.Options{Handler: func(c *fakeserver.Conn) {
		if l, e := c.ReadLine(); e != nil || l != "MODE STREAM" {
			t.Errorf("mode %q %v", l, e)
			return
		}
		if e := c.WriteLines("203 streaming"); e != nil {
			t.Error(e)
			return
		}
		for _, id := range []string{a, b} {
			if l, e := c.ReadLine(); e != nil || l != "TAKETHIS "+id {
				t.Errorf("expected %s, got %q %v", id, l, e)
				return
			}
			if _, e := c.ReadDotBlock(); e != nil {
				t.Error(e)
				return
			}
		}
		close(seen)
		if err := c.WriteLines("239 "+b, "239 "+a); err != nil {
			t.Error(err)
		}
	}})
	f.peers.set(sndRowFor(srv, nil))
	now := f.clock.Now()
	for _, id := range []string{b, a} {
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), now); err != nil {
			t.Fatal(err)
		}
	}
	other := &transitWorker{q: q}
	if items, err := other.Claim(1, 1, now, 0); err != nil || len(items) != 1 || items[0].MessageID != b {
		t.Fatal(items, err)
	}
	if err := other.Defer(1, b, "431", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Start(); err != nil {
		t.Fatal(err)
	}
	defer f.s.Stop()
	select {
	case <-seen:
	case <-time.After(sndWait):
		t.Fatal("due retry stuck behind first reply")
	}
	testkit.WaitFor(t, sndWait, "both settled", func() bool { n, _ := q.Depth(1); return n == 0 })
}

func TestTransitRollingStandbyTurn(t *testing.T) {
	const a, b, c, primary = "<a@test.invalid>", "<b@test.invalid>", "<c@test.invalid>", "<primary@test.invalid>"
	limit := TransitLimit{32, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 100)
	f := newSndFixture(t, func(cfg *Config) {
		cfg.Queue, cfg.Articles, cfg.Dial = q, q, nil
		cfg.Pipeline = TransitPipeline{Checks: 2, Takes: 2, Direct: true, Bytes: 1 << 20}
	})
	now := f.clock.Now()
	offer := func(id string, peer int64) {
		t.Helper()
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, peer), now); err != nil {
			t.Fatal(err)
		}
	}
	offer(primary, 2)
	other := &transitWorker{q: q}
	if rows, e := other.Claim(2, 1, now, 0); e != nil || len(rows) != 1 {
		t.Fatal(rows, e)
	}
	if err := other.Release(2, primary, "down", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	offer(a, 1)
	offer(b, 1)
	resume := make(chan struct{})
	srv := fakeserver.New(t, fakeserver.Options{Handler: func(conn *fakeserver.Conn) {
		read := func(want string) bool {
			if l, e := conn.ReadLine(); e != nil || l != want {
				t.Errorf("want %q got %q %v", want, l, e)
				return false
			}
			return true
		}
		if !read("MODE STREAM") {
			return
		}
		conn.WriteLines("203 streaming")
		for _, id := range []string{a, b} {
			if !read("TAKETHIS " + id) {
				return
			}
			if _, err := conn.ReadDotBlock(); err != nil {
				t.Error(err)
				return
			}
		}
		conn.WriteLines("239 " + a)
		<-resume
		conn.WriteLines("239 " + b)
		if !read("CHECK " + primary) {
			return
		}
		conn.WriteLines("438 " + primary)
		if !read("TAKETHIS " + c) {
			return
		}
		if _, err := conn.ReadDotBlock(); err != nil {
			t.Error(err)
			return
		}
		conn.WriteLines("239 " + c)
	}})
	down := newPeerFeed(f.s, sndPeer(2, "primary"))
	defer down.cancelSetup()
	down.setDown(true)
	worker := newPeerFeed(f.s, sndRowFor(srv, func(p *models.Peer) { p.StandbyFor = 2 }))
	f.s.peers[1], f.s.peers[2] = worker, down
	worker.start()
	defer f.s.Stop()
	func() {
		defer close(resume)
		testkit.WaitFor(t, sndWait, "standby opportunity with B outstanding", func() bool {
			worker.mu.Lock()
			defer worker.mu.Unlock()
			return worker.standbyOn
		})
		offer(c, 1)
	}()
	testkit.WaitFor(t, sndWait, "both queues drained", func() bool {
		total, _ := q.Usage(1)
		return total.Articles == 0
	})
}
