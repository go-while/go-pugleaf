package processor

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history/historytest"
)

func TestV5FetchListing(t *testing.T) {
	old := ReuseCrossposts
	ReuseCrossposts = true
	defer func() { ReuseCrossposts = old }()
	var calls atomic.Int32
	_, cfg := historytest.Server(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/lookup") && calls.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	h := historytest.Client(t, cfg)
	const high = 24
	e := dlFakeSetup(t, dlFakeNewGroup(), &dlFake{high: high}, nil)
	e.proc.History = h
	if err := e.run(1, high); err != nil {
		t.Fatal(err)
	}
	e.wantProgress(high)
	e.wantStoredRange(1, high)
	if calls.Load() != 2 {
		t.Fatalf("%d lookups, want one listing and its retry", calls.Load())
	}
}
