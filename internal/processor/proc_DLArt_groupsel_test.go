package processor

// One GROUP for the start-by-date search (plan fetcher-fewer-group): FindStartArticleByDate
// reads many XOVER windows of one group, one Pool.XOver each. A connection now remembers its
// selected group, and a sequential caller gets the same idle connection back, so the search
// sends one GROUP; before, every window sent its own GROUP. The fake is dsFake of the date-search tests
// (127.0.0.1:0, never another host); no wall-clock assertion (testWait is a hang guard only).

import (
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

func TestDateSearchOneGroup(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    *dsFake
	}{
		{"plain", &dsFake{high: 2000}},
		// holes and unreadable Dates make the search read wide and left windows as well
		{"holes", &dsFake{high: 400, holes: dsRange(150, 260), badDate: map[int64]bool{120: true, 300: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := fakeserver.New(t, fakeserver.Options{Deadline: testWait, Handler: tc.f.handle})
			pool := nntp.NewPool(&nntp.BackendConfig{
				Host:               srv.Host(),
				Port:               srv.Port(),
				MaxConns:           3, // several connections: the search must stay on one
				ConnectTimeout:     30 * time.Second,
				AuthFailureBackoff: -1,
				IdleExpire:         -1, // never expires: no Cleanup pass closes a connection mid-test
				Provider:           &config.Provider{Name: "date-search-groupsel", Host: srv.Host(), Port: srv.Port()},
			})
			t.Cleanup(func() { _ = pool.ClosePool() })
			proc := &Processor{Pool: pool}
			gi := &nntp.GroupInfo{Name: dsGroup, Count: tc.f.last() - int64(len(tc.f.holes)), First: 1, Last: tc.f.last()}

			done := make(chan error, 1)
			go func() {
				_, err := proc.FindStartArticleByDate(dsGroup, dsDay(tc.f.last()*2/3), gi)
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("FindStartArticleByDate: %v", err)
				}
			case <-time.After(testWait):
				t.Fatalf("FindStartArticleByDate still running after %v", testWait)
			}
			xovers := srv.Count("XOVER")
			if xovers < 3 {
				t.Fatalf("%d XOVER windows, want several (the test needs a multi-window search)", xovers)
			}
			// one GROUP, plus one after each empty (423) window: a 423 forgets the selection
			// (stray lines after it may still be on the way, nntp keepsGroup)
			if got, want := srv.Count("GROUP"), 1+int(tc.f.n423.Load()); got > want || got < 1 {
				t.Errorf("GROUP sent %d times for %d XOVER windows (%d of them 423), want 1 to %d", got, xovers, tc.f.n423.Load(), want)
			}
			if tc.f.n423.Load() == 0 && srv.Count("GROUP") != 1 {
				t.Errorf("GROUP sent %d times for %d XOVER windows without a 423, want 1", srv.Count("GROUP"), xovers)
			}
			if got := srv.Accepted(); got != 1 {
				t.Errorf("server accepted %d connections, want 1 (the windows run one after another on the idle connection)", got)
			}
			if st := pool.Stats(); st.IdleConnections != st.ActiveConnections {
				t.Errorf("pool stats %+v after the search: a connection was not returned", st)
			}
			t.Logf("%d XOVER windows (%d of them 423), %d GROUP", xovers, tc.f.n423.Load(), srv.Count("GROUP"))
		})
	}
}

// A broken server sends a stray block after a 423 window of the date search: Put closes that
// connection, the next window runs on a fresh connection (one GROUP there; the remembered
// selection does not outlive the connection) and the search ends at the same start as against
// a clean server.
func TestDateSearchStrayAfter423(t *testing.T) {
	newFake := func() *dsFake { return &dsFake{high: 400, holes: dsRange(100, 300)} }
	target := dsDay(350)
	want, err := dsFind(t, newFake(), target)
	if err != nil {
		t.Fatalf("clean search: %v", err)
	}

	f := newFake()
	f.stray423.Store(1)
	srv := fakeserver.New(t, fakeserver.Options{Deadline: testWait, Handler: f.handle})
	pool := nntp.NewPool(&nntp.BackendConfig{
		Host:               srv.Host(),
		Port:               srv.Port(),
		MaxConns:           2,
		ConnectTimeout:     30 * time.Second,
		AuthFailureBackoff: -1,
		IdleExpire:         -1, // never expires: no Cleanup pass closes a connection mid-test
		Provider:           &config.Provider{Name: "date-search-stray", Host: srv.Host(), Port: srv.Port()},
	})
	t.Cleanup(func() { _ = pool.ClosePool() })
	proc := &Processor{Pool: pool}
	gi := &nntp.GroupInfo{Name: dsGroup, Count: f.last() - int64(len(f.holes)), First: 1, Last: f.last()}
	done := make(chan struct{})
	var got int64
	go func() {
		defer close(done)
		got, err = proc.FindStartArticleByDate(dsGroup, target, gi)
	}()
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatalf("FindStartArticleByDate still running after %v", testWait)
	}
	if err != nil {
		t.Fatalf("FindStartArticleByDate with a stray block after a 423: %v", err)
	}
	if f.stray423.Load() >= 0 {
		t.Fatal("no 423 window was served: the test needs one")
	}
	if got != want {
		t.Errorf("start %d, want %d (as against the clean server)", got, want)
	}
	if n := srv.Accepted(); n != 2 {
		t.Errorf("server accepted %d connections, want 2 (the stray connection closed, one fresh)", n)
	}
	// one per connection, plus one after each further 423 window on the same connection
	if n, most := srv.Count("GROUP"), 2+int(f.n423.Load()); n < 2 || n > most {
		t.Errorf("GROUP sent %d times, want 2 to %d (one per connection, one after each 423)", n, most)
	}
}

// A broken provider answers a continuation re-ask of the XHDR stream with a 423 and then a
// stray "221 <x>" line and a "." (round-1 finding R1). The stream keeps its connection across
// windows; with the remembered selection the next window would send XHDR without a GROUP and
// read the stray lines as an empty success, so the range would look complete and the progress
// would pass articles 1221-2000 that were never listed. The stream now refuses to go on on a
// connection with unread reply data: the run fails and writes no progress past the articles
// it listed.
func TestDLArtFakeStrayAfter423Continuation(t *testing.T) {
	group := dlFakeNewGroup()
	st := fakeserver.NewStore()
	st.AddGenerated(group, "articles 1-220 and 1221-2000", fakeserver.Generator{
		Low:  1,
		High: 2000,
		Article: func(g string, n int64) (fakeserver.Article, bool) {
			if n >= 221 && n <= 1220 {
				return fakeserver.Article{}, false
			}
			return dlFakeArticle(g, n)
		},
	})
	f := &dlFake{st: st, high: 2000, xhdrReply: map[string][]string{
		"message-id 221-1220": {"423 no articles in that range", "221 <x@stray.invalid>", "."},
	}}
	e := dlFakeSetup(t, group, f, nil)
	err := e.run(1, 2000)
	if err == nil {
		t.Fatal("DownloadArticles succeeded: the window after the stray lines was taken as empty")
	}
	if p := e.progress(); p >= 1221 {
		t.Errorf("progress %d after the failed listing, want below 1221 (1221-2000 were never listed)", p)
	}
	for _, l := range e.srv.Lines() {
		if strings.HasPrefix(l, "XHDR message-id 1221-") {
			t.Errorf("XHDR %q sent on the connection with the stray lines", l)
		}
	}
	t.Logf("DownloadArticles: %v; progress %d", err, e.progress())
}

// Round-2 finding A: the stray lines after the 423 of a continuation re-ask arrive in a second
// segment, after the client already sent its next command (the fake writes them only when it
// reads that command), so no buffer check can see them. The 423 forgets the remembered
// selection, the next window sends GROUP first, and the stray "221 <x>" read as the GROUP
// reply fails its 211 check: the run fails and no progress passes the unlisted articles.
// Before, the next window's XHDR took the stray lines as an empty success.
func TestDLArtFakeStrayAfter423SecondSegment(t *testing.T) {
	group := dlFakeNewGroup()
	st := fakeserver.NewStore()
	st.AddGenerated(group, "articles 1-220 and 1221-2000", fakeserver.Generator{
		Low:  1,
		High: 2000,
		Article: func(g string, n int64) (fakeserver.Article, bool) {
			if n >= 221 && n <= 1220 {
				return fakeserver.Article{}, false
			}
			return dlFakeArticle(g, n)
		},
	})
	f := &dlFake{st: st, high: 2000,
		xhdrReply: map[string][]string{"message-id 221-1220": {"423 no articles in that range"}},
		xhdrLate:  map[string][]string{"message-id 221-1220": {"221 <x@stray.invalid>", "."}},
	}
	e := dlFakeSetup(t, group, f, nil)
	err := e.run(1, 2000)
	if err == nil {
		t.Fatal("DownloadArticles succeeded: the window after the late stray lines was taken as empty")
	}
	if p := e.progress(); p >= 1221 {
		t.Errorf("progress %d after the failed listing, want below 1221 (1221-2000 were never listed)", p)
	}
	t.Logf("DownloadArticles: %v; progress %d", err, e.progress())
}

// dsRange returns the numbers from..to as a set.
func dsRange(from, to int64) map[int64]bool {
	m := make(map[int64]bool, to-from+1)
	for n := from; n <= to; n++ {
		m[n] = true
	}
	return m
}
