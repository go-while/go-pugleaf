package feed

import (
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

func TestTransitForwardISODate(t *testing.T) {
	a := sndArticle("<iso@test.invalid>", "test.one")
	a.DateSent = time.Date(2026, 12, 18, 1, 2, 3, 0, time.UTC)
	iso := a.DateSent.Format(time.RFC3339)
	a.HeadersJSON = strings.Replace(a.HeadersJSON, a.DateString, iso, 1)
	a.DateString = iso
	limit := TransitLimit{10, 4096}
	q := NewTransitMemory(limit, limit, time.Minute, 10)
	if err := q.Offer(a, transitItems(a.MessageID, 1, 2), qEpoch); err != nil {
		t.Fatal(err)
	}
	w := &transitWorker{q: q}
	items, _ := w.Claim(1, 1, qEpoch, time.Minute)
	out, _ := w.loadBatch(items)
	if len(out) != 1 {
		t.Fatal("missing delivery")
	}
	h, err := common.RelayHeaders(out[0].Article, "local.invalid")
	if err != nil || common.HeaderValue(h, "Date") != a.DateSent.Format(time.RFC1123Z) {
		t.Fatalf("relayed ISO date: %q, %v", h, err)
	}
}

func TestTransitDateFallbackReadOnly(t *testing.T) {
	a := sndArticle("<fallback@test.invalid>", "test.one")
	a.HeadersJSON = strings.Replace(a.HeadersJSON, a.DateString, "invalid", 1) + "\nDate-Received: " + a.DateString
	a.DateString = ""
	a.DateSent = time.Time{}
	if _, err := common.RelayHeaders(a, "local.invalid"); err != nil {
		t.Fatal(err)
	}
	if a.DateString != "" || !a.DateSent.IsZero() {
		t.Fatal("relay mutated the shared date")
	}
}

func TestTransitSlowClaim(t *testing.T) {
	limit := TransitLimit{10, 4096}
	q := NewTransitMemory(limit, limit, time.Minute, 10)
	id := "<slow@test.invalid>"
	if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), qEpoch); err != nil {
		t.Fatal(err)
	}
	w, other := &transitWorker{q: q}, &transitWorker{q: q}
	items, _ := w.Claim(1, 1, qEpoch, time.Minute)
	if len(items) != 1 {
		t.Fatal("missing claim")
	}
	later := qEpoch.Add(time.Hour)
	if got, _ := other.ClaimAny(1, 1, later, time.Minute); len(got) != 0 {
		t.Fatal("standby took live delivery")
	}
	if got, _ := other.Claim(1, 1, later, time.Minute); len(got) != 0 {
		t.Fatal("second worker took live delivery")
	}
	if err := q.DropPeer(1, &sndPeerSource{}); err != nil {
		t.Fatal(err)
	}
	if err := q.Offer(sndArticle(id, "test.one"), transitItems(id, 1), later); err != nil {
		t.Fatal(err)
	}
	if got, _ := other.Claim(1, 1, later, time.Minute); len(got) != 1 {
		t.Fatal("replacement not claimed")
	}
	if stale, _ := w.loadBatch(items); len(stale) > 0 {
		t.Fatal("loaded newer admission")
	}
	w.Defer(1, id, "stale", later.Add(time.Hour))
	w.Done(1, []string{id})
	w.abandon()
	other.abandon()
	if got, _ := w.Claim(1, 1, later, time.Minute); len(got) != 1 || got[0].Attempts != 0 {
		t.Fatal("stale worker changed new delivery or exit lost claim")
	}
	w.Release(1, id, "offline", later.Add(time.Hour))
	other.ClaimAny(1, 1, later, time.Minute)
	other.abandon()
	if got, _ := w.ClaimAny(1, 1, later, time.Minute); len(got) != 1 {
		t.Fatal("cancelled standby lost release")
	}

}

func TestTransitCompactID(t *testing.T) {
	limit := TransitLimit{10, 4096}
	q := NewTransitMemory(limit, limit, time.Minute, 10)
	id := strings.TrimSpace(strings.Repeat(" ", 1<<20) + "<short@test.invalid>")
	q.RememberReject(id, qEpoch)
	for key := range q.shard(id).seen {
		if unsafe.StringData(key) == unsafe.StringData(id) {
			t.Fatal("short ID still pins the header")
		}
	}
	if q.Check(id, qEpoch) != ErrTransitDuplicate {
		t.Fatal("lost ID")
	}
}

func TestTransitModerationRequiresPolicy(t *testing.T) {
	store := &enqStore{peers: []*models.Peer{enqPeer(1, "a", "a", "*", "Nm"), enqPeer(2, "b", "b", "*", "Nu")}}
	selector := NewTransitSelector(store)
	snap := enqSnap("<moderation@test.invalid>", []string{"test.one"})
	if items, ready := selector.SelectTransit(snap); ready || len(items) != 0 {
		t.Fatal("missing intake status acknowledged")
	}
	group := &database.IntakeGroup{Name: "test.one", Status: "m", Active: true}
	if items, ready := selector.SelectTransit(snap, group); !ready || len(items) != 1 || items[0].PeerID != 1 {
		t.Fatalf("moderated: %v %v", items, ready)
	}
	group.Status = "y"
	if items, ready := selector.SelectTransit(snap, group); !ready || len(items) != 1 || items[0].PeerID != 2 {
		t.Fatalf("unmoderated: %v %v", items, ready)
	}
	if _, groups := store.counts(); groups != 0 {
		t.Fatal("re-read group status")
	}
}
