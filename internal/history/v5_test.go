//go:build unix

package history

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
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
	cfg.Remote = RemoteConfig{Address: addr, Password: testPass, Fast: fast, RejectDays: 21}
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

// Exit with the second batch durable in the journal and still missing in the tables.
func TestV5ProcessRecovery(t *testing.T) {
	if dir := os.Getenv("PUGLEAF_V5_CRASH_DIR"); dir != "" {
		s, err := OpenHistoryServer(dir, testPass, "child")
		if err != nil {
			t.Fatal(err)
		}
		var syncs int
		s.h.v4.testStop = func(step string) error {
			if step == "journal synced" {
				syncs++
				if syncs == 2 {
					os.Exit(97)
				}
			}
			return nil
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, l.Addr().String())
		t.Fatal(http.Serve(l, s))
	}
	dir := v4TestDir(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV5ProcessRecovery$")
	cmd.Env = append(os.Environ(), "PUGLEAF_V5_CRASH_DIR="+dir)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	address, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	address = strings.TrimSpace(address)
	h := v5Open(t, "http://"+address, false)
	h.AddArticleAt("<confirmed@v5>", 3, 4)
	histTestWaitIdle(t, h)
	if h.GetStats().TotalCommitted != 1 {
		t.Fatal(h.GetStats())
	}
	h.AddArticleAt("<retry@v5>", 3, 5)
	if err = cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 97 {
		t.Fatal("child did not exit after journal sync", err)
	}
	s := v5Serve(t, dir)
	for j, id := range []string{"<confirmed@v5>", "<retry@v5>"} {
		l, found, err := s.h.v4.lookupLocs(V3Key(v4TestSalt[:], id))
		if err != nil || !found || len(l) != 1 || l[0].ArticleNum != int64(4+j) {
			t.Fatal(id, l, err)
		}
	}
	l, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	srv := http.Server{Handler: s}
	go srv.Serve(l)
	defer srv.Shutdown(context.Background())
	histTestWaitIdle(t, h)
	if st := h.GetStats(); st.TotalCommitted != 2 || st.Errors != 0 {
		t.Fatal(st)
	}
	if st := v4TestVerify(t, s.h.v4); st.Slots != 2 {
		t.Fatal(st.Slots)
	}
}

type unavailableTransport struct{}

func (unavailableTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, io.ErrUnexpectedEOF
}

type drainTransport struct{ calls int }

func (d *drainTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	d.calls++
	if d.calls == 2 || d.calls == 4 {
		return nil, io.ErrUnexpectedEOF
	}
	body := `{"Received":1}`
	if strings.HasSuffix(r.URL.Path, "/lookup") {
		body = "\xff\xff"
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestV5DrainKeepsHealthyServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := newRemote(RemoteConfig{Address: "http://127.0.0.1", Password: testPass}, new(atomic.Int64))
		if err != nil {
			t.Fatal(err)
		}
		defer c.cancel()
		d := new(drainTransport)
		c.client.Transport = d
		c.info.Store(&IndexInfo{ID: "test"})
		h := &History{remote: c}
		h.BeginShutdown()
		time.Sleep(55 * time.Second)
		if _, err := c.lookup(c.ctx, []int64{1}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		batch := []v4Op{{kind: opAdd, value: 1}}
		if _, err := c.write(c.ctx, batch, true); err != nil || d.calls != 3 {
			t.Fatalf("no retry after progress: %v, calls=%d", err, d.calls)
		}
		time.Sleep(61 * time.Second)
		h.BeginShutdown() // Close must not restart the wait
		if _, err := c.lookup(c.ctx, []int64{1}); err == nil || d.calls != 4 {
			t.Fatalf("expected one failed lookup: %v, calls=%d", err, d.calls)
		}
		if _, err := c.write(c.ctx, batch, true); err != nil || d.calls != 5 {
			t.Fatalf("late batch lost: %v, calls=%d", err, d.calls)
		}
	})
}

func TestV5DrainDeadline(t *testing.T) {
	histTestEnable(t, true)
	synctest.Test(t, func(t *testing.T) {
		cfg := histTestConfig("unused")
		cfg.Remote = RemoteConfig{Address: "http://127.0.0.1", Password: testPass, Fast: true}
		cfg.BatchSize = 1
		h, err := NewHistory(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		h.remote.client.Transport = unavailableTransport{}
		h.AddArticleAt("<a@v5>", 1, 3)
		h.AddArticleAt("<b@v5>", 1, 4)
		h.AddArticleAt("<c@v5>", 1, 5)
		go h.AddArticleAt("<blocked@v5>", 1, 6)
		h.BeginShutdown()
		time.Sleep(59 * time.Second)
		if h.GetStats().Pending != 4 {
			t.Fatal("stopped early")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if st := h.GetStats(); st.Pending != 0 || st.Errors != 4 || st.TotalCommitted != 0 {
			t.Fatalf("queue did not drain before Close: %+v", st)
		}
		if err := h.Close(); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}

func TestV5RequireCompleteStream(t *testing.T) {
	s := v5Serve(t, v4TestDir(t, 1))
	addr := v5URL(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/entries/") {
			w.Header().Set("Trailer", complete)
			w.WriteHeader(200)
			return
		}
		s.ServeHTTP(w, r)
	}))
	h := v5Open(t, addr, false)
	rd, err := h.RemoteReader(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rd.Locations(0, func(int64, int64, int64) error { return nil }); err == nil {
		t.Fatal("accepted EOF without completion trailer")
	}
}

func TestV5BadReplies(t *testing.T) {
	s := v5Serve(t, v4TestDir(t, 1))
	for name, reply := range map[string]string{"empty": "{}", "truncated": "{", "too many": `{"Received":1,"Failed":2,"Reason":"bad"}`} {
		t.Run(name, func(t *testing.T) {
			addr := v5URL(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/write") {
					io.WriteString(w, reply)
					return
				}
				s.ServeHTTP(w, r)
			}))
			h := v5Open(t, addr, false)
			h.AddArticleAt("<bad@v5>", 4, 1)
			if err := h.Close(); err == nil || h.GetStats().TotalCommitted != 0 {
				t.Fatal("false confirmation", err)
			}
		})
	}
}

func TestV5DropDisconnectedWriter(t *testing.T) {
	s := v5Serve(t, v4TestDir(t, 1))
	var b [recordBytes]byte
	v4Op{kind: opAdd, k: 1, value: 8, num: 22}.encode(b[:])
	r := httptest.NewRequest("POST", "/v5/"+s.id+"/write", bytes.NewReader(b[:]))
	r.RemoteAddr = "127.0.0.1:5"
	r.Header.Set("Authorization", "Bearer "+testPass)
	ctx, cancel := context.WithCancel(r.Context())
	s.writer <- struct{}{}
	done := make(chan struct{})
	go func() { defer close(done); s.ServeHTTP(httptest.NewRecorder(), r.WithContext(ctx)) }()
	cancel()
	<-s.writer
	<-done
	if _, found, err := s.h.v4.lookupLocs(1); found || err != nil {
		t.Fatal(found, err)
	}
}

func TestV5Transport(t *testing.T) {
	s := v5Serve(t, v4TestDir(t, 1))
	t.Run("TLS", func(t *testing.T) {
		ts := httptest.NewTLSServer(s)
		defer ts.Close()
		h := v5Open(t, ts.URL, true)
		roots := x509.NewCertPool()
		roots.AddCert(ts.Certificate())
		h.remote.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
		if known, err := h.Exists("<new@test>"); known || err != nil {
			t.Fatal(known, err)
		}
	})
	t.Run("no redirects", func(t *testing.T) {
		var followed atomic.Bool
		dest := v5URL(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { followed.Store(true) }))
		origin := v5URL(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, dest, 307) }))
		h := v5Open(t, origin, true)
		if _, err := h.Exists("<new@test>"); err == nil || followed.Load() {
			t.Fatal("unexpected redirect", err)
		}
		if h.remote.client.Transport.(*http.Transport).Proxy != nil {
			t.Fatal("environment proxy enabled")
		}
	})
	t.Run("wrong password", func(t *testing.T) {
		histTestEnable(t, true)
		cfg := histTestConfig("unused")
		cfg.Remote = RemoteConfig{Address: v5URL(t, s), Password: "incorrect"}
		h, err := NewHistory(cfg, nil)
		if err == nil {
			h.Close()
			t.Fatal("accepted wrong password")
		}
		if !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "incorrect") {
			t.Fatal("bad authentication error")
		}
	})
	t.Run("changed index", func(t *testing.T) {
		var replaced atomic.Bool
		url := v5URL(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if replaced.Load() {
				r.URL.Path = "/v5/old/lookup"
			}
			s.ServeHTTP(w, r)
		}))
		h := v5Open(t, url, false)
		replaced.Store(true)
		if _, err := h.Exists("<new@test>"); err == nil || !strings.Contains(err.Error(), "409") {
			t.Fatal("index switch was missed", err)
		}
	})
}

func TestV5ReadFault(t *testing.T) {
	dir := v4TestDir(t, 1)
	s := v5Serve(t, dir)
	h := v5Open(t, v5URL(t, s), false)
	const id = "<damaged@test>"
	k, _ := h.KeyOf(id)
	table := s.h.v4.tables[V3File(k)]
	bucket, _ := table.locate(k)
	if _, err := table.f.WriteAt([]byte{1}, s.h.v4.offset(bucket)+100); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	if _, err := h.remoteBatch(ctx, []string{"<other@test>", id}); err == nil || !strings.Contains(err.Error(), "bucket") {
		t.Fatal("storage failure became a miss or transport retry", err)
	}
}
