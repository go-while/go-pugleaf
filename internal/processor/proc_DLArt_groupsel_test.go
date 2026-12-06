package processor

// One GROUP for the start-by-date search (plan fetcher-fewer-group): FindStartArticleByDate
// reads many XOVER windows of one group. It now holds one pool connection for the whole search
// (nntp.HeldConn) and the connection remembers its selected group, so the search sends one
// GROUP; before, every window sent its own GROUP. The fake is dsFake of the date-search tests
// (127.0.0.1:0, never another host); no wall-clock assertion (testWait is a hang guard only).

import (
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
			if got := srv.Count("GROUP"); got != 1 {
				t.Errorf("GROUP sent %d times for %d XOVER windows, want 1", got, xovers)
			}
			if got := srv.Accepted(); got != 1 {
				t.Errorf("server accepted %d connections, want 1 (one held connection)", got)
			}
			if st := pool.Stats(); st.IdleConnections != st.ActiveConnections {
				t.Errorf("pool stats %+v after the search: the held connection was not released", st)
			}
			t.Logf("%d XOVER windows, %d GROUP", xovers, srv.Count("GROUP"))
		})
	}
}

// A broken server sends a stray block after a 423 window of the date search: the held
// connection is closed (as Put closes a returned one), the next window runs on a fresh
// connection (one GROUP there) and the search ends at the same start as against a clean
// server. Before, the held connection was reused and the next window read the stray lines as
// its reply, so the search failed.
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
	if n := srv.Count("GROUP"); n != 2 {
		t.Errorf("GROUP sent %d times, want 2 (one per connection)", n)
	}
}

// dsRange returns the numbers from..to as a set.
func dsRange(from, to int64) map[int64]bool {
	m := make(map[int64]bool, to-from+1)
	for n := from; n <= to; n++ {
		m[n] = true
	}
	return m
}
