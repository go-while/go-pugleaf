package feed

import (
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

func transitItems(id string, peers ...int64) []Item {
	var items []Item
	for _, peer := range peers {
		items = append(items, Item{PeerID: peer, MessageID: id, Newsgroup: "test.one"})
	}
	return items
}

func TestTransitFanout(t *testing.T) {
	a := sndArticle("<one@invalid>", "test.one,test.two")
	id, body := a.MessageID, a.BodyText
	size := int64(len(a.HeadersJSON) + len(body))
	q := NewTransitMemory(TransitLimit{1, size}, TransitLimit{1, size}, time.Minute, 100)
	w := &transitWorker{q: q}
	f := newSndFixture(t, func(c *Config) { c.Queue, c.Articles = q, q })
	now := f.clock.Now()
	if err := q.Offer(sndArticle("<none@invalid>", "test.one"), nil, now); err != nil {
		t.Fatal(err)
	}
	enq, _ := enqNew(t, nil, &enqStore{peers: []*models.Peer{
		enqPeer(1, "a", "a", "test.one", ""),
		enqPeer(2, "b", "b", "test.two", ""),
		enqPeer(3, "up", "up.invalid", "*", ""),
	}}, EnqueuerConfig{})
	items := enq.Select(Snapshot{MessageID: id, Path: a.Path, Newsgroup: "test.one", Newsgroups: []string{"test.one", "test.two"}})
	if err := q.Offer(a, items, now); err != nil {
		t.Fatal(err)
	}
	if err := q.Offer(a, items, now); !errors.Is(err, ErrTransitDuplicate) {
		t.Fatalf("duplicate: %v", err)
	}
	a.BodyText, a.HeadersJSON, a.MessageID = "", "", "" // intake may recycle the article
	if all, peer := q.Usage(3); all != (TransitLimit{1, size}) || peer != (TransitLimit{}) {
		t.Fatalf("global=%+v excluded=%+v", all, peer)
	}
	for _, peer := range []int64{1, 2} {
		got, err := w.Claim(peer, 1, now, time.Minute)
		if err != nil || len(got) != 1 || got[0].MessageID != id {
			t.Fatalf("peer %d: %v %v", peer, got, err)
		}
		pf := newPeerFeed(f.s, sndPeer(peer, "peer"))
		out, gone, deferred := pf.load(got, nil, w)
		if len(out) != 1 || len(gone)+len(deferred) != 0 || out[0].Article.BodyText != body || out[0].Article.HeadersJSON == "" {
			t.Fatalf("load: %v %v %v", out, gone, deferred)
		}
		pf.finish(batchOwner{peer, w}, []string{id, id}, nil, nil)
	}
	if all, _ := q.Usage(1); all != (TransitLimit{}) {
		t.Fatalf("last delivery retained %+v", all)
	}
}

func TestTransitAdmission(t *testing.T) {
	a, b := sndArticle("<a@invalid>", "test.one"), sndArticle("<b@invalid>", "test.one")
	size := int64(len(a.HeadersJSON) + len(a.BodyText))
	one, two := TransitLimit{1, size}, TransitLimit{2, 2 * size}
	for _, tc := range []struct {
		name        string
		total, peer TransitLimit
	}{
		{"total count", TransitLimit{1, 2 * size}, two},
		{"total bytes", TransitLimit{2, 2*size - 1}, two},
		{"peer count", two, TransitLimit{1, 2 * size}},
		{"peer bytes", two, TransitLimit{2, 2*size - 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := NewTransitMemory(tc.total, tc.peer, time.Minute, 100)
			if err := q.Offer(a, transitItems(a.MessageID, 1), qEpoch); err != nil {
				t.Fatal(err)
			}
			if err := q.Offer(b, transitItems(b.MessageID, 2, 1), qEpoch); !errors.Is(err, ErrTransitFull) {
				t.Fatalf("overflow: %v", err)
			}
			if all, p := q.Usage(2); all != one || p != (TransitLimit{}) {
				t.Fatalf("partial fanout: %+v %+v", all, p)
			}
			if err := q.DropPeer(1, &sndPeerSource{}); err != nil {
				t.Fatal(err)
			}
			if err := q.Offer(b, transitItems(b.MessageID, 2, 1), qEpoch); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTransitStandbyAndLease(t *testing.T) {
	limit := TransitLimit{2, 4096}
	q := NewTransitMemory(limit, limit, time.Minute, 100)
	w := &transitWorker{q: q}
	for _, id := range []string{"<b@invalid>", "<a@invalid>"} {
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), qEpoch); err != nil {
			t.Fatal(err)
		}
	}
	next := qEpoch.Add(time.Hour)
	got, err := w.Claim(1, 2, qEpoch, time.Minute)
	if err != nil || len(got) != 2 || got[0].MessageID != "<b@invalid>" {
		t.Fatalf("claim order: %v %v", got, err)
	}
	if err := w.Defer(1, got[0].MessageID, "busy", next); err != nil {
		t.Fatal(err)
	}
	if err := w.Release(1, got[1].MessageID, "down", next); err != nil {
		t.Fatal(err)
	}
	if rows, err := w.Claim(1, 2, qEpoch, time.Minute); err != nil || len(rows) != 0 {
		t.Fatalf("primary beat backoff: %v %v", rows, err)
	}
	var wg sync.WaitGroup
	results := make(chan Item, 8)
	for range 4 {
		wg.Go(func() {
			rows, err := (&transitWorker{q: q}).ClaimAny(1, 2, qEpoch, time.Minute)
			if err != nil {
				t.Error(err)
			}
			for _, row := range rows {
				results <- row
			}
		})
	}
	wg.Wait()
	if len(results) != 1 {
		t.Fatalf("standby claims: %d", len(results))
	}
	if row := <-results; row.MessageID != "<a@invalid>" || row.Attempts != 1 || row.LastError != "down" {
		t.Fatalf("standby: %+v", row)
	}
	if rows, err := w.Claim(1, 2, next, time.Minute); err != nil || len(rows) != 1 || rows[0].MessageID != "<b@invalid>" {
		t.Fatalf("backoff ended but standby still owns its claim: %v %v", rows, err)
	}
}

func TestTransitIDWindow(t *testing.T) {
	limit := TransitLimit{10, 4096}
	q := NewTransitMemory(limit, limit, time.Minute, 2)
	w := &transitWorker{q: q}
	a := sndArticle("<pending@invalid>", "test.one")
	b := sndArticle("<unwanted@invalid>", "test.one")
	if err := q.Offer(a, transitItems(a.MessageID, 1), qEpoch); err != nil {
		t.Fatal(err)
	}
	if err := q.Offer(b, nil, qEpoch); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(q.Check(b.MessageID, qEpoch), ErrTransitDuplicate) || !errors.Is(q.Check("new", qEpoch), ErrTransitFull) {
		t.Fatal("ID capacity or deduplication")
	}
	later := qEpoch.Add(time.Minute)
	if err := q.Check(b.MessageID, later); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(q.Check(a.MessageID, later), ErrTransitDuplicate) {
		t.Fatal("forgot pending article")
	}
	w.Claim(1, 1, later, time.Minute)
	if err := w.Done(1, []string{a.MessageID}); err != nil {
		t.Fatal(err)
	}
	if err := q.Check(a.MessageID, later); err != nil {
		t.Fatal(err)
	}
	q.RememberReject(b.MessageID, later)
	if !errors.Is(q.Check(b.MessageID, later), ErrTransitDuplicate) {
		t.Fatal("forgot rejection")
	}
	q.Drain()
	if !errors.Is(q.Offer(a, nil, later), ErrTransitFull) {
		t.Fatal("accepted after drain")
	}
}

func TestTransitPeerListReadiness(t *testing.T) {
	active := &enqStore{peers: []*models.Peer{enqPeer(1, "one", "one.invalid", "*", "")}}
	selector := NewTransitSelector(active)
	if reads, _ := active.counts(); reads != 1 {
		t.Fatal("listener could start with a cold peer list")
	}
	if items, ready := selector.SelectTransit(enqSnap("<first@invalid>", []string{"test.one"})); !ready || len(items) != 1 {
		t.Fatal("first offer missed the outgoing peer")
	}
	store := &enqStore{peerErr: errors.New("busy")}
	e, now := enqNew(t, nil, store, EnqueuerConfig{})
	snap := enqSnap("<fresh@invalid>", []string{"test.one"})
	if _, ready := e.SelectTransit(snap); ready {
		t.Fatal("failed initial peer read counted as empty")
	}
	store.peerErr = nil
	*now = now.Add(peerListErrorTTL)
	if items, ready := e.SelectTransit(snap); !ready || len(items) != 0 {
		t.Fatalf("successful empty list: %v %v", items, ready)
	}
}

func TestTransitIDBlocks(t *testing.T) {
	limit := TransitLimit{1, 4096}
	q := NewTransitMemory(limit, limit, time.Minute, 1025)
	for i := range 1025 {
		q.RememberReject(strconv.Itoa(i), qEpoch.Add(time.Duration(i)*time.Second))
	}
	if err := q.Prune(qEpoch.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Exercise three expiry blocks in a single shard, even with a random seed.
	var ids []string
	for i := 0; len(ids) < 1025; i++ {
		id := strconv.Itoa(i)
		if q.shard(id) != &q.shards[0] {
			continue
		}
		q.RememberReject(id, qEpoch.Add(time.Hour+time.Duration(len(ids))*time.Millisecond))
		ids = append(ids, id)
	}
	at := qEpoch.Add(time.Hour + time.Minute + 511*time.Millisecond)
	if q.Check(ids[511], at) != nil || q.Check(ids[512], at) != ErrTransitDuplicate {
		t.Fatal("expiry across blocks")
	}
	q.RememberReject("again", at)
	if q.Check("again", at) != ErrTransitDuplicate {
		t.Fatal("append after expiry")
	}
	if err := q.Prune(at.Add(time.Minute)); err != nil || q.ids.Load() != 0 {
		t.Fatal("failed to drain ID window")
	}
	for i := range q.shards {
		s := &q.shards[i]
		if len(s.seen) != 0 || len(s.expiry) != 0 {
			t.Fatal("retained history")
		}
	}
}

func BenchmarkTransitLoadBatch(b *testing.B) {
	const count = 128
	limit := TransitLimit{count, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, count)
	w := &transitWorker{q: q}
	for i := range count {
		id := "<" + strconv.Itoa(i) + "@invalid>"
		if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), qEpoch); err != nil {
			b.Fatal(err)
		}
	}
	items, err := w.Claim(1, count, qEpoch, time.Minute)
	if err != nil || len(items) != count {
		b.Fatal("claim failed")
	}
	// Hide the concrete source to measure the normal database grouping
	// path against exactly the same in-memory articles.
	type grouped struct{ ArticleSource }
	for name, source := range map[string]ArticleSource{"grouped": grouped{q}, "direct": q} {
		b.Run(name, func(b *testing.B) {
			pf := newPeerFeed(&Sender{cfg: Config{Articles: source}}, sndPeer(1, "peer"))
			b.ReportAllocs()
			for b.Loop() {
				var queue deliveryQueue
				if source == q {
					queue = w
				}
				out, gone, deferred := pf.load(items, nil, queue)
				if len(out) != count || len(gone)+len(deferred) != 0 || out[count-1].Article.MessageID != items[count-1].MessageID {
					b.Fatal("batch mismatch")
				}
			}
		})
	}
}

func TestTransitBodyAdmissionOwnership(t *testing.T) {
	limit := TransitLimit{1, 1 << 20}
	q := NewTransitMemory(limit, limit, time.Minute, 10)
	makeArticle := func(id string) *models.Article {
		a := sndArticle(id, "test.one")
		a.BodyText, a.TransitBody = "", models.NewTransitBody(4096)
		a.TransitBody.AppendWireLine([]byte("body\r\n"))
		return a
	}
	a, b := makeArticle("<a@invalid>"), makeArticle("<b@invalid>")
	if err := q.Offer(a, transitItems(a.MessageID, 1), qEpoch); err != nil {
		t.Fatal(err)
	}
	if err := q.Offer(b, transitItems(b.MessageID, 1), qEpoch); err != ErrTransitFull || b.TransitBody.Size() != 6 {
		t.Fatalf("failed admission must leave caller in control: %v", err)
	}
	if err := q.DropPeer(1, &sndPeerSource{}); err != nil || a.TransitBody.RetainedBytes() != 0 {
		t.Fatalf("last unclaimed delivery did not recycle: %v", err)
	}
	if err := q.Offer(b, nil, qEpoch); err != nil || b.TransitBody.RetainedBytes() != 0 || q.Check(b.MessageID, qEpoch) != ErrTransitDuplicate {
		t.Fatalf("empty fanout should recycle and remember the ID: %v", err)
	}
}

func TestTransitBodyLifetime(t *testing.T) {
	for _, tc := range []string{"settle", "drop", "snapshot", "retry"} {
		t.Run(tc, func(t *testing.T) {
			limit := TransitLimit{10, 1 << 20}
			q := NewTransitMemory(limit, limit, time.Minute, 10)
			a := sndArticle("<body@test.invalid>", "test.one")
			b := models.NewTransitBody(4096)
			line := strings.Repeat("x", 126) + "\r\n"
			for range 32 {
				b.AppendWireLine([]byte(line))
			}
			a.TransitBody = b
			a.BodyText = ""
			id := a.MessageID
			if err := q.Offer(a, transitItems(id, 1, 2), qEpoch); err != nil {
				t.Fatal(err)
			}
			w1, w2 := &transitWorker{q: q}, &transitWorker{q: q}
			one, _ := w1.Claim(1, 1, qEpoch, time.Minute)
			two, _ := w2.ClaimAny(2, 1, qEpoch, time.Minute)
			if len(one) != 1 || len(two) != 1 {
				t.Fatal("missing claim")
			}
			out, _ := w2.loadBatch(two)
			if len(out) != 1 || out[0].Article.TransitBody != b {
				t.Fatal("expected shared body")
			}
			check := func(body *models.TransitBody) {
				var got strings.Builder
				if _, err := body.WriteTo(&got); err != nil || got.String() != strings.Repeat(line, 32) {
					t.Fatal("body changed while borrowed")
				}
			}
			switch tc {
			case "drop":
				if err := q.DropPeer(2, &sndPeerSource{}); err != nil {
					t.Fatal(err)
				}
			case "snapshot":
				arts, err := q.GetArticlesByIDs(nil, []*string{&id})
				if err != nil || len(arts) != 1 {
					t.Fatal("missing snapshot")
				}
				out[0].Article = arts[0]
			case "retry":
				if err := w2.Defer(2, id, "busy", qEpoch); err != nil {
					t.Fatal(err)
				}
			}
			w1.Done(1, []string{id})
			check(out[0].Article.TransitBody)
			if tc == "retry" {
				rows, _ := w2.Claim(2, 1, qEpoch, time.Minute)
				if len(rows) != 1 || rows[0].Attempts != 1 {
					t.Fatal("missing retry")
				}
				retried, _ := w2.loadBatch(rows)
				check(retried[0].Article.TransitBody)
			}
			w2.Done(2, []string{id})
			if total, _ := q.Usage(1); total != (TransitLimit{}) {
				t.Fatalf("still charged: %+v", total)
			}
			if tc == "drop" || tc == "snapshot" {
				check(out[0].Article.TransitBody)
			} else if b.RetainedBytes() != 0 {
				t.Fatal("settled body not released")
			}
		})
	}
}

func TestTransitIDOrdering(t *testing.T) {
	limit := TransitLimit{4, 4096}
	q := NewTransitMemory(limit, limit, time.Minute, 4)
	q.RememberReject("first", qEpoch)
	q.RememberReject("later", qEpoch.Add(2*time.Second))
	q.RememberReject("delayed", qEpoch.Add(time.Second))
	at := qEpoch.Add(time.Minute + time.Second)
	if q.Check("first", at) != nil || q.Check("delayed", at) != ErrTransitDuplicate {
		t.Fatal("out-of-order arrivals shortened the window")
	}
	if q.Check("later", at.Add(time.Second)) != nil || q.Check("delayed", at.Add(time.Second)) != nil {
		t.Fatal("IDs did not expire together")
	}
}
