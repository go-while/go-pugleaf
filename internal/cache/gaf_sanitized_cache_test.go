package cache

import (
	"fmt"
	"html/template"
	"strings"
	"testing"
	"time"
)

// TestGafSanCacheByteLimit: the sanitized cache also evicts by bytes, on insert and on a
// growing update (gemini-audit M-01, 2026-12-11).
func TestGafSanCacheByteLimit(t *testing.T) {
	sc := NewSanitizedCache(100, time.Hour)
	t.Cleanup(sc.Stop)
	sc.maxBytes = 1000

	check := func(what string) {
		t.Helper()
		sc.mutex.RLock()
		var sum int64
		for _, a := range sc.cache {
			sum += a.Size
		}
		sc.mutex.RUnlock()
		if got := sc.GetCachedSize(); got > sc.maxBytes || got != sum {
			t.Fatalf("%s: cachedSize=%d (sum of entries %d), want <= %d and equal", what, got, sum, sc.maxBytes)
		}
	}
	for i := 0; i < 50; i++ {
		sc.SetArticle(fmt.Sprintf("<gaf-san-%d@test.invalid>", i), map[string]template.HTML{"body": template.HTML(strings.Repeat("b", 100))})
	}
	check("inserts")
	if n := adfSanCacheLen(sc); n == 0 || n > 10 {
		t.Fatalf("len=%d, want 1..10 entries of 100 bytes", n)
	}
	sc.SetField("<gaf-san-49@test.invalid>", "subject", template.HTML(strings.Repeat("s", 900)))
	check("growing update")
	sc.BatchSetArticles(map[string]map[string]template.HTML{"<gaf-san-batch@test.invalid>": {"body": template.HTML(strings.Repeat("b", 600))}})
	check("batch")
}
