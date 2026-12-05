package nntp

// Connection setup against a server that trickles its greeting below the per-Read deadline
// (council round 1 on fetcher-hung-article): the setup is bounded by ConnectTimeout in total,
// and Pool.GetArticleStop's stop also ends a setup in progress and the wait for a slot.
//
// No wall-clock assertion: cliConnOuter is only a hang guard. The timeout each test must beat
// is far above it, so the old behaviour trips the guard instead of passing slowly.

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// trickleServer greets one byte at a time, 50 ms apart, and never ends the line. entered gets
// one value per connection, closed counts the connections whose write failed (the client
// closed them).
func trickleServer(t *testing.T) (s *cliFakeServer, entered chan struct{}, closed *atomic.Int64) {
	t.Helper()
	entered = make(chan struct{}, 16)
	closed = new(atomic.Int64)
	s = newCliFakeServer(t, cliFakeOpts{NoGreeting: true, Handler: func(c *fakeserver.Conn) {
		entered <- struct{}{}
		msg := []byte("200 a greeting that never ends ")
		for i := 0; ; i++ {
			if _, err := c.Raw().Write(msg[i%len(msg) : i%len(msg)+1]); err != nil {
				closed.Add(1)
				return
			}
			if !c.Sleep(50 * time.Millisecond) {
				return // the server is closed
			}
		}
	}})
	return s, entered, closed
}

// The whole setup is bounded by ConnectTimeout, not only each Read.
func TestPoolSetupDeadlineEndsTrickledGreeting(t *testing.T) {
	s, _, closed := trickleServer(t)
	cfg := cliBackend(s)
	cfg.ConnectTimeout = time.Second
	cfg.ReadTimeout = 10 * cliConnOuter
	pool := cliConnPool(t, cfg)
	if c, _, err := cliConnGet(t, pool, MODE_READER_MV); err == nil {
		_ = pool.Put(c)
		t.Fatal("Get succeeded against a greeting that never ends")
	}
	cliWaitCount(t, "trickling connections closed by the client", closed.Load, 1)
}

// stop ends a connection setup in progress: GetArticleStop returns ErrArticleStopped, the
// socket is closed and the slot is free again. ConnectTimeout is far above the hang guard.
func TestPoolGetArticleStopDuringSetup(t *testing.T) {
	s, entered, closed := trickleServer(t)
	cfg := cliBackend(s)
	cfg.MaxConns = 1
	cfg.ConnectTimeout = 10 * cliConnOuter
	pool := cliConnPool(t, cfg)
	stop := make(chan struct{})
	done := make(chan error, 1)
	id := "<setup-stop@test.invalid>"
	go func() {
		_, err := pool.GetArticleStop(&id, true, stop)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(cliConnOuter):
		t.Fatalf("no connection within %v", cliConnOuter)
	}
	close(stop)
	select {
	case err := <-done:
		if !errors.Is(err, ErrArticleStopped) {
			t.Fatalf("GetArticleStop error %v, want ErrArticleStopped", err)
		}
	case <-time.After(cliConnOuter):
		t.Fatalf("GetArticleStop did not return within %v after stop (setup still running)", cliConnOuter)
	}
	cliWaitCount(t, "trickling connections closed by the client", closed.Load, 1)
	cliWaitCount(t, "free slots", func() int64 { return int64(cfg.MaxConns - pool.Stats().ActiveConnections) }, int64(cfg.MaxConns))
}

// stop ends the wait for a slot: the only slot is held, PoolWaitTimeout is far above the
// hang guard.
func TestPoolGetArticleStopDuringSlotWait(t *testing.T) {
	s := newCliFakeServer(t, cliFakeOpts{Handler: cliPeerHandler(&cliPeerOpts{})})
	cfg := cliBackend(s)
	cfg.MaxConns = 1
	cfg.PoolWaitTimeout = 10 * cliConnOuter
	pool := cliConnPool(t, cfg)
	held, _, err := cliConnGet(t, pool, MODE_STREAM_MV)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	defer func() { _ = pool.Put(held) }()
	stop := make(chan struct{})
	done := make(chan error, 1)
	id := "<slot-stop@test.invalid>"
	go func() {
		_, err := pool.GetArticleStop(&id, true, stop)
		done <- err
	}()
	time.Sleep(100 * time.Millisecond) // let it start waiting; it ends either way
	close(stop)
	select {
	case err := <-done:
		if !errors.Is(err, ErrArticleStopped) {
			t.Fatalf("GetArticleStop error %v, want ErrArticleStopped", err)
		}
	case <-time.After(cliConnOuter):
		t.Fatalf("GetArticleStop did not return within %v after stop (still waiting for a slot)", cliConnOuter)
	}
}

// A hard deadline beyond year 2262 saturates instead of wrapping into the past.
func TestHardDeadlineSaturates(t *testing.T) {
	far := time.Now().Add(time.Duration(1<<63 - 1))
	if n := hardDeadlineNanos(far); n != 1<<63-1 {
		t.Errorf("hardDeadlineNanos(%v) = %d, want the largest value", far, n)
	}
	now := time.Now()
	if n := hardDeadlineNanos(now); n != now.UnixNano() {
		t.Errorf("hardDeadlineNanos(now) = %d, want %d", n, now.UnixNano())
	}
	if n := hardDeadlineNanos(time.Unix(-5, 0)); n <= 0 {
		t.Errorf("hardDeadlineNanos(before 1970) = %d, want a positive (passed) value", n)
	}
}

// stopArticle runs GetArticleStop in the background, closes stop once ready is signalled and
// fails unless it returns ErrArticleStopped within the hang guard.
func stopArticle(t *testing.T, pool *Pool, ready <-chan struct{}) {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan error, 1)
	id := "<stop@test.invalid>"
	go func() {
		_, err := pool.GetArticleStop(&id, true, stop)
		done <- err
	}()
	select {
	case <-ready:
	case <-time.After(cliConnOuter):
		t.Fatalf("the server saw nothing within %v", cliConnOuter)
	}
	close(stop)
	select {
	case err := <-done:
		if !errors.Is(err, ErrArticleStopped) {
			t.Fatalf("GetArticleStop error %v, want ErrArticleStopped", err)
		}
	case <-time.After(cliConnOuter):
		t.Fatalf("GetArticleStop did not return within %v after stop", cliConnOuter)
	}
}

// (a) stop during the dial: a SOCKS5 proxy that accepts and never answers the handshake. The
// SOCKS negotiation takes the stop's context; ConnectTimeout is far above the hang guard.
func TestPoolGetArticleStopDuringSOCKSDial(t *testing.T) {
	entered := make(chan struct{}, 4)
	proxySrv := newCliFakeServer(t, cliFakeOpts{NoGreeting: true, Handler: func(c *fakeserver.Conn) {
		entered <- struct{}{}
		for c.Sleep(time.Second) { // never answers the SOCKS handshake
		}
	}})
	cfg := &BackendConfig{
		Host:           "news.example.invalid", // resolved by the proxy, never here
		Port:           119,
		MaxConns:       1,
		ConnectTimeout: 10 * cliConnOuter,
		ProxyEnabled:   true,
		ProxyType:      string(ProxyTypeSOCKS5),
		ProxyHost:      proxySrv.Host(),
		ProxyPort:      proxySrv.Port(),
	}
	pool := cliConnPool(t, cfg)
	stopArticle(t, pool, entered)
}

// modeServer answers MODE STREAM with 203 and trickles its reply to MODE READER one byte every
// 50 ms, never ending the line. readerAsked gets a value per MODE READER. The trickle carries
// no status code: the client's line reader hands a partial line on a deadline up as a line,
// and a partial "200 ..." would pass as a good reply.
func modeServer(t *testing.T) (*cliFakeServer, chan struct{}) {
	t.Helper()
	readerAsked := make(chan struct{}, 16)
	s := newCliFakeServer(t, cliFakeOpts{Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			switch strings.ToUpper(line) {
			case "MODE STREAM":
				_ = c.WriteLines("203 streaming permitted")
			case "MODE READER":
				readerAsked <- struct{}{}
				msg := []byte("a reply that never ends ")
				for i := 0; ; i++ {
					if _, err := c.Raw().Write(msg[i%len(msg) : i%len(msg)+1]); err != nil {
						return
					}
					if !c.Sleep(50 * time.Millisecond) {
						return
					}
				}
			case "QUIT":
				_ = c.WriteLines("205 bye")
				return
			default:
				_ = c.WriteLines("500 unknown")
			}
		}
	}})
	return s, readerAsked
}

// idleStreamPool returns a pool for s whose only connection is idle in stream mode.
func idleStreamPool(t *testing.T, s *cliFakeServer, ct time.Duration) *Pool {
	t.Helper()
	cfg := cliBackend(s)
	cfg.MaxConns = 1
	cfg.ConnectTimeout = ct
	cfg.ReadTimeout = 10 * cliConnOuter
	pool := cliConnPool(t, cfg)
	c, _, err := cliConnGet(t, pool, MODE_STREAM_MV)
	if err != nil {
		t.Fatalf("Get stream: %v", err)
	}
	if err := pool.Put(c); err != nil {
		t.Fatalf("Put: %v", err)
	}
	return pool
}

// (b) the switch of an idle stream-mode connection to reader mode is bounded by
// ConnectTimeout (the read timeout is far above the hang guard) ...
func TestPoolIdleModeSwitchBounded(t *testing.T) {
	s, _ := modeServer(t)
	pool := idleStreamPool(t, s, time.Second)
	if c, _, err := cliConnGet(t, pool, MODE_READER_MV); err == nil {
		_ = pool.Put(c)
		t.Fatal("Get reader succeeded against a MODE READER reply that never ends")
	}
}

// ... and ended by stop (ConnectTimeout far above the hang guard too).
func TestPoolGetArticleStopDuringIdleModeSwitch(t *testing.T) {
	s, readerAsked := modeServer(t)
	pool := idleStreamPool(t, s, 10*cliConnOuter)
	stopArticle(t, pool, readerAsked)
}

// (c) the sleep after a failed AUTHINFO returns on stop (AuthFailureBackoff far above the
// hang guard).
func TestPoolGetArticleStopDuringAuthBackoff(t *testing.T) {
	rejected := make(chan struct{}, 4)
	s := newCliFakeServer(t, cliFakeOpts{Handler: func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			if strings.HasPrefix(strings.ToUpper(line), "AUTHINFO") {
				_ = c.WriteLines("481 authentication rejected")
				rejected <- struct{}{}
				continue
			}
			_ = c.WriteLines("480 authentication required")
		}
	}})
	cfg := cliBackend(s)
	cfg.MaxConns = 1
	cfg.Username, cfg.Password = "fetcher", "wrong"
	cfg.AuthFailureBackoff = 10 * cliConnOuter
	pool := cliConnPool(t, cfg)
	stopArticle(t, pool, rejected)
}

// cliWaitCount waits until get() reaches want, at most cliConnOuter (a hang guard).
func cliWaitCount(t *testing.T, what string, get func() int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(cliConnOuter)
	for get() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%s: %d within %v, want %d", what, get(), cliConnOuter, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
