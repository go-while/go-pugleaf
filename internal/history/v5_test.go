//go:build unix

package history

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const testPass = "test-only"

func v5Serve(t *testing.T, dir string) *HistoryServer {
	t.Helper()
	srv, err := OpenHistoryServer(dir, testPass, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
	})
	return srv
}
func v5URL(t *testing.T, handler http.Handler) string {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts.URL
}
func v5Open(t *testing.T, addr string, fast bool) *History {
	t.Helper()
	histTestEnable(t, true)
	dir := filepath.Join(t.TempDir(), "absent")
	cfg := histTestConfig(dir)
	cfg.Remote = RemoteConfig{Address: addr, Password: testPass, Fast: fast, RejectDays: func() int { return 21 }}
	h, err := NewHistory(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("created local index")
	}
	t.Cleanup(func() { h.remote.cancel(); h.Close() })
	return h
}
func TestV5Rules(t *testing.T) {
	dir := v4TestDir(t, 2)
	srv := v5Serve(t, dir)
	if dup, err := OpenHistoryServer(dir, testPass, "test"); err == nil {
		dup.Close()
		t.Fatal("two owners")
	}
	addr := v5URL(t, srv)
	checkHistoryRules(t, func() *History { return v5Open(t, addr, false) })
	if srv.days.Load() != 21 {
		t.Fatal("retention not sent")
	}
}
func TestV5LostReply(t *testing.T) {
	dir := v4TestDir(t, 1)
	srv := v5Serve(t, dir)
	var writes atomic.Int32
	addr := v5URL(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/write") && writes.Add(1) == 1 {
			srv.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		srv.ServeHTTP(w, r)
	}))
	h := v5Open(t, addr, false)
	h.AddArticleAt("<a@test>", 9, 42)
	histTestWaitIdle(t, h)
	if writes.Load() != 2 || h.GetStats().TotalCommitted != 1 {
		t.Fatal(writes.Load(), h.GetStats())
	}
	if err := h.RemoveRemote([]Removal{{"<a@test>", 9, 41}}); err != nil {
		t.Fatal(err)
	}
	l, err := h.LookupLocations("<a@test>")
	if err != nil || len(l) != 1 || l[0].ArticleNum != 42 {
		t.Fatal(l, err)
	}
	if err := h.RemoveRemote([]Removal{{"<a@test>", 9, 42}}); err != nil {
		t.Fatal(err)
	}
	if found, err := h.Exists("<a@test>"); found || err != nil {
		t.Fatal(found, err)
	}
}
func TestV5Unavailable(t *testing.T) {
	var calls atomic.Int32
	waiting := make(chan struct{}, 1)
	addr := v5URL(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			close(waiting)
		}
		w.WriteHeader(503)
	}))
	h := v5Open(t, addr, true)
	for range 4 {
		if _, err := h.Exists("<id@test>"); err == nil {
			t.Fatal("false miss")
		}
	}
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	h.AddArticleAt("<id@test>", 2, 7)
	<-waiting
	h.BeginShutdown()
	h.remote.cancel()
	if err := h.Close(); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if s := h.GetStats(); s.Pending != 0 || s.TotalCommitted != 0 || s.Errors != 5 {
		t.Fatal(s)
	}
}
func TestV5Protocol(t *testing.T) {
	srv := v5Serve(t, v4TestDir(t, 1))
	for _, tc := range []struct {
		path         string
		size, status int
	}{
		{"other/write", 24, 409}, {srv.id + "/lookup", 1, 400}, {srv.id + "/write", 24, 400}, {srv.id + "/lookup", 8 * (maxRecords + 1), 400},
	} {
		r := httptest.NewRequest("POST", "/v5/"+tc.path, bytes.NewReader(make([]byte, tc.size)))
		r.RemoteAddr = "127.0.0.1:42"
		r.Header.Set("Authorization", "Bearer "+testPass)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s: %d", tc.path, w.Code)
		}
	}
	for _, peer := range []string{"127.0.0.1:42", "[::1]:42", "10.0.0.1:5", "172.16.0.1:5", "192.168.9.4:5", "100.127.1.1:5", "[fc00::1]:5"} {
		if !privatePeer(peer) {
			t.Fatal(peer)
		}
	}
	for _, peer := range []string{"192.0.2.1:42", "100.128.0.1:5", "[::ffff:192.0.2.1]:5", "bad"} {
		if privatePeer(peer) {
			t.Fatal(peer)
		}
	}
	r := httptest.NewRequest("POST", "/v5/"+srv.id+"/write", nil)
	r.Body = unreadBody{}
	for peer, want := range map[string]int{"192.0.2.2:1": 403, "127.0.0.1:1": 401} {
		r.RemoteAddr = peer
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatal(w.Code)
		}
	}
}

type unreadBody struct{ io.ReadCloser }

func (unreadBody) Read([]byte) (int, error) { panic("body read before authentication") }
func TestV5Batch(t *testing.T) {
	srv := v5Serve(t, v4TestDir(t, 1))
	var calls atomic.Int32
	var bad atomic.Bool
	addr := v5URL(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/lookup") {
			calls.Add(1)
			if bad.Load() {
				w.Write([]byte{1, 0})
				return
			}
		}
		srv.ServeHTTP(w, r)
	}))
	h := v5Open(t, addr, true)
	ids := make([]string, 10001)
	for j := range ids {
		ids[j] = fmt.Sprintf("<%d@test>", j)
	}
	if _, err := h.LookupLocationsBatch(ids); err != nil || calls.Load() != 2 {
		t.Fatal(calls.Load(), err)
	}
	bad.Store(true)
	if _, err := h.LookupLocationsBatch(ids[:1]); err == nil {
		t.Fatal("truncated reply accepted")
	}
}
