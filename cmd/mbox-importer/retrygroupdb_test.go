package main

// Tests of the -convert-pagesize council fix: the importer's pre-queue lookup waits while the
// group database is temporarily unavailable (initialized or converted elsewhere, busy) instead
// of counting an article error.

import (
	"errors"
	"fmt"
	"testing"

	"github.com/mattn/go-sqlite3"
)

func TestRetryGroupDB(t *testing.T) {
	busy := fmt.Errorf("open group database: %w", sqlite3.Error{Code: sqlite3.ErrBusy})

	// busy once, then the lookup works
	calls := 0
	found, err := retryGroupDB(make(chan struct{}), "t.retry", func() (bool, error) {
		calls++
		if calls == 1 {
			return false, busy
		}
		return true, nil
	})
	if err != nil || !found || calls != 2 {
		t.Fatalf("busy then ok: found=%v err=%v calls=%d, want true, nil, 2", found, err, calls)
	}

	// a closed stop channel ends the wait with errStopped
	stop := make(chan struct{})
	close(stop)
	if _, err := retryGroupDB(stop, "t.retry", func() (bool, error) { return false, busy }); !errors.Is(err, errStopped) {
		t.Fatalf("stopped: err=%v, want errStopped", err)
	}

	// any other error is returned at once
	other := errors.New("disk I/O error")
	calls = 0
	if _, err := retryGroupDB(make(chan struct{}), "t.retry", func() (bool, error) { calls++; return false, other }); !errors.Is(err, other) || calls != 1 {
		t.Fatalf("other error: err=%v calls=%d, want it returned after 1 call", err, calls)
	}
}
