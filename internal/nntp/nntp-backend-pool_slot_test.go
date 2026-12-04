package nntp

import (
	"testing"
	"time"
)

// A caller waiting in Pool.Get for a slot gets a new connection as soon as a held connection
// is force-closed (the slot is free although no connection comes back to the pool): the
// fetcher's next ARTICLE after a read timeout must not wait out PoolWaitTimeout and fail with
// "timeout waiting for connection from pool". PoolWaitTimeout is far above the hang guard, so
// a waiter that is not woken by the freed slot trips the guard.
func TestPoolWaiterWakesOnFreedSlot(t *testing.T) {
	s := newCliFakeServer(t, cliFakeOpts{Handler: cliPeerHandler(&cliPeerOpts{})})
	cfg := cliBackend(s)
	cfg.MaxConns = 1
	cfg.PoolWaitTimeout = 10 * cliConnOuter
	pool := cliConnPool(t, cfg)

	held, _, err := cliConnGet(t, pool, MODE_STREAM_MV)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	type result struct {
		conn *BackendConn
		err  error
	}
	got := make(chan result, 1)
	go func() {
		c, err := pool.Get(MODE_STREAM_MV)
		got <- result{c, err}
	}()
	// give the second Get time to start waiting (it succeeds either way once the slot is
	// free; only a waiter already asleep shows the missing wake-up)
	time.Sleep(100 * time.Millisecond)
	held.ForceCloseConn()

	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("waiting Get failed after the held connection was closed: %v", r.err)
		}
		_ = pool.Put(r.conn)
	case <-time.After(cliConnOuter):
		t.Fatalf("waiting Get not woken within %v after the only slot was freed (PoolWaitTimeout %v)", cliConnOuter, cfg.PoolWaitTimeout)
	}
}
