package nntp

// A provider that takes no new connection for a while (BackendConfig.ReconnectFor,
// Pool.waitReconnect): Get waits for it, once per outage for the whole pool.
//
// No wall-clock assertion: cliConnOuter is only a hang guard.

import (
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// awayServer is a provider that closes every connection right after the greeting while away is
// set (refused counts them), and the config of a pool with one connection that is never reused.
func awayServer(t *testing.T) (cfg *BackendConfig, away *atomic.Bool, refused *atomic.Int64) {
	t.Helper()
	away, refused = new(atomic.Bool), new(atomic.Int64)
	s := newCliFakeServer(t, cliFakeOpts{Handler: func(c *fakeserver.Conn) {
		if away.Load() {
			refused.Add(1)
			return
		}
		for {
			if _, err := c.ReadLine(); err != nil {
				return
			}
			_ = c.WriteLines("200 reader mode")
		}
	}})
	cfg = cliBackend(s)
	cfg.MaxConns = 1
	cfg.IdleExpire = time.Nanosecond
	cfg.ReconnectFor = 10 * cliConnOuter
	saved := reconnectPause
	reconnectPause = time.Millisecond
	t.Cleanup(func() { reconnectPause = saved })
	return cfg, away, refused
}

// awayGet is one Get and Put.
func awayGet(t *testing.T, pool *Pool) error {
	t.Helper()
	c, _, err := cliConnGet(t, pool, MODE_READER_MV)
	if err == nil {
		_ = pool.Put(c)
	}
	return err
}

func TestPoolReconnectWaits(t *testing.T) {
	cfg, away, refused := awayServer(t)
	pool := cliConnPool(t, cfg)
	if err := awayGet(t, pool); err != nil {
		t.Fatal(err)
	}
	away.Store(true)
	done := make(chan error, 1)
	go func() {
		c, err := pool.Get(MODE_READER_MV)
		if err == nil {
			_ = pool.Put(c)
		}
		done <- err
	}()
	cliWaitCount(t, "refused connections", refused.Load, 3)
	away.Store(false)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Get did not wait for the provider: %v", err)
		}
	case <-time.After(cliConnOuter):
		t.Fatalf("Get did not return within %v after the provider was back", cliConnOuter)
	}
}

// After ReconnectFor the outage is known: every further Get tries once, until a connection
// works again; the next outage is waited for again.
func TestPoolReconnectGivesUpOnce(t *testing.T) {
	cfg, away, refused := awayServer(t)
	cfg.ReconnectFor = 50 * time.Millisecond
	pool := cliConnPool(t, cfg)
	outage := func() {
		t.Helper()
		if err := awayGet(t, pool); err != nil {
			t.Fatal(err)
		}
		away.Store(true)
		n := refused.Load()
		if err := awayGet(t, pool); err == nil || refused.Load() < n+2 {
			t.Fatalf("first Get of the outage: %v after %d tries, want an error after more than one", err, refused.Load()-n)
		}
		n = refused.Load()
		if err := awayGet(t, pool); err == nil || refused.Load() != n+1 {
			t.Fatalf("second Get of the outage: %v after %d tries, want an error after one", err, refused.Load()-n)
		}
		away.Store(false)
	}
	outage()
	outage()
}

func TestPoolReconnectNeverAnswered(t *testing.T) {
	cfg, _, _ := awayServer(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Host, cfg.Port = "127.0.0.1", ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if err := awayGet(t, cliConnPool(t, cfg)); err == nil {
		t.Fatal("Get connected to a closed port")
	}
}

func TestPoolReconnectStopped(t *testing.T) {
	cfg, away, refused := awayServer(t)
	reconnectPause = 10 * cliConnOuter
	pool := cliConnPool(t, cfg)
	if err := awayGet(t, pool); err != nil {
		t.Fatal(err)
	}
	away.Store(true)
	stop, done, id := make(chan struct{}), make(chan error, 1), "<reconnect-stop@test.invalid>"
	go func() {
		_, err := pool.GetArticleStop(&id, true, stop)
		done <- err
	}()
	cliWaitCount(t, "refused connections", refused.Load, 1)
	close(stop)
	select {
	case err := <-done:
		if !errors.Is(err, ErrArticleStopped) {
			t.Fatalf("GetArticleStop = %v, want ErrArticleStopped", err)
		}
	case <-time.After(cliConnOuter):
		t.Fatalf("GetArticleStop did not return within %v after the stop", cliConnOuter)
	}
}
