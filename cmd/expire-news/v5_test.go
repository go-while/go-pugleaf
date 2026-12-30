package main

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/history/historytest"
)

func TestV5ExpiryRetriesNextRun(t *testing.T) {
	g := toolsTestGroupDB(t)
	if _, err := deleteArticles(g, []int64{1, 2}, 7, new(replySpan)); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	_, cfg := historytest.Server(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/write") && calls.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	due := time.Now().Add(historyRetentionAfterExpiry)
	h := historytest.Client(t, cfg)
	if err := trimDueHistory(g, h, due, nil); err == nil || calls.Load() != 1 {
		t.Fatal("expected one failed attempt", err, calls.Load())
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	next := historytest.Client(t, cfg)
	if err := trimDueHistory(g, next, due, nil); err != nil || calls.Load() != 2 || next.GetStats().TotalCommitted != 2 {
		t.Fatal(err, calls.Load(), next.GetStats())
	}
	if err := trimDueHistory(g, next, due, nil); err != nil || calls.Load() != 2 {
		t.Fatal(err, calls.Load())
	}
}
