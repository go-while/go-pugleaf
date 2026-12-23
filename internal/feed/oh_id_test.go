package feed

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestOhioIDExpiry(t *testing.T) {
	if !inlineIDs {
		t.Skip("needs j")
	}
	lim := TransitLimit{10, 4096}
	q := NewTransitMemory(lim, lim, time.Minute, 100000)
	now := time.Now()
	ids := []string{"x", "x\x00", strings.Repeat("x", 63), strings.Repeat("x", 64)}
	for i := 0; i < 80000; i++ {
		ids = append(ids, fmt.Sprintf("<%08d@%s>", i, strings.Repeat("a", i%100)))
	}
	for _, id := range ids {
		q.RememberReject(id, now)
	}
	for _, id := range ids {
		if q.Check(id, now) != ErrTransitDuplicate {
			t.Fatalf("missing %q", id)
		}
	}
	q.Prune(now.Add(time.Minute))
	if q.ids.Load() != 0 {
		t.Fatal(q.ids.Load())
	}
	for i := range q.shards {
		s := &q.shards[i]
		if len(s.short)+len(s.seen)+len(s.long)+len(s.expiry) != 0 {
			t.Fatal(i)
		}
	}
}
