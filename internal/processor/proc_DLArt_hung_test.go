package processor

// A provider that answers ARTICLE with 220 and the whole article but never sends the
// terminating dot (seen with nntp.perl.org, colobus 3.0, for two articles of perl.perl4lib
// whose last body line ends with a dot). The read of such an article fails only after the
// client's read timeout. Before the fix the run was given up after a fixed 60 s without
// progress, below the default read timeout of 2 min: the progress was never written and
// every later run fetched the same range again and hung on the same articles.
//
// Pinned here: the run waits for the read timeout (the stall limit is above it), the hung
// articles end as per-article errors in fetch_retries, every other article is stored, the
// progress reaches the end of the range and the timed-out connections are closed, never
// handed out again. downloadStallFloor (the former fixed limit) is set far below the read
// timeout, so a stall limit that ignores the read timeout gives the run up.
//
// No wall-clock assertion: testWait (PUGLEAF_TEST_DEADLINE) is only a hang guard.

import (
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

func TestDLArtHungArticleIsPerArticleError(t *testing.T) {
	const high = 40
	hung := []int64{7, 8} // with two workers both connections can hang at once, as seen live
	group := dlFakeNewGroup()
	hungIDs := make(map[string]bool)
	for _, n := range hung {
		hungIDs[dlFakeMsgID(group, n)] = true
	}
	f := &dlFake{high: high, hungIDs: hungIDs}

	saved := downloadStallFloor
	downloadStallFloor = 10 * time.Millisecond
	t.Cleanup(func() { downloadStallFloor = saved })

	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.ReadTimeout = time.Second
		cfg.ConnectTimeout = 5 * time.Second
	})

	if err := e.run(1, high); err != nil {
		t.Fatalf("DownloadArticles gave the run up on a hung article: %v", err)
	}
	e.wantProgress(high)

	got := e.stored()
	if len(got) != high-len(hung) {
		t.Errorf("%d articles stored, want %d (all but the hung ones)", len(got), high-len(hung))
	}
	for n := int64(1); n <= high; n++ {
		id := dlFakeMsgID(group, n)
		want := 1
		if hungIDs[id] {
			want = 0
		}
		if got[id] != want {
			t.Errorf("article %d (%s) stored %d times, want %d", n, id, got[id], want)
		}
	}
	if n, want := f.articles.Load(), int64(high+(articleTries-1)*len(hung)); n != want {
		t.Errorf("%d ARTICLE commands, want %d (each hung article asked for %d times)", n, want, articleTries)
	}

	// the hung articles are retries of the next run, nothing else
	due, err := e.pdb.DueFetchRetries(dlFakeProvider, group, time.Now().Add(time.Hour), 16)
	if err != nil {
		t.Fatalf("DueFetchRetries: %v", err)
	}
	var dueIDs []string
	for _, r := range due {
		dueIDs = append(dueIDs, r.MessageID)
		if r.Attempts != 0 {
			t.Errorf("retry %s has %d attempts, want 0", r.MessageID, r.Attempts)
		}
	}
	var wantIDs []string
	for id := range hungIDs {
		wantIDs = append(wantIDs, id)
	}
	sort.Strings(dueIDs)
	sort.Strings(wantIDs)
	if strings.Join(dueIDs, " ") != strings.Join(wantIDs, " ") {
		t.Errorf("fetch_retries = %v, want %v", dueIDs, wantIDs)
	}

	// the timed-out connections were closed by the client and never used again
	waitHungClosed(t, f, articleTries*int64(len(hung)))
	if n := f.hungReused.Load(); n != 0 {
		t.Errorf("%d commands sent on a connection whose reply never ended, want 0", n)
	}

	// The retry of a hung article fails the same way and counts a failed attempt: the row is
	// not due again right away (FetchRetryBackoff), but it stays.
	if err := e.proc.RetryFetchArticles(group, e.pdb, e.stop); err != nil {
		t.Fatalf("RetryFetchArticles: %v", err)
	}
	if dueNow, err := e.pdb.DueFetchRetries(dlFakeProvider, group, time.Now(), 16); err != nil || len(dueNow) != 0 {
		t.Errorf("failed retries due again at once: %v, %v", dueNow, err)
	}
	later, err := e.pdb.DueFetchRetries(dlFakeProvider, group, time.Now().Add(2*time.Hour), 16)
	if err != nil || len(later) != len(hung) {
		t.Fatalf("retries after a failed try: %v, %v (want %d rows)", later, err, len(hung))
	}
	for _, r := range later {
		if r.Attempts != 1 {
			t.Errorf("retry %s has %d attempts after one failed try, want 1", r.MessageID, r.Attempts)
		}
	}
	waitHungClosed(t, f, 2*articleTries*int64(len(hung)))
	if n := f.hungReused.Load(); n != 0 {
		t.Errorf("%d commands sent on a connection whose reply never ended, want 0", n)
	}
}

// waitHungClosed waits until the client closed want hung connections of f, at most testWait
// (a hang guard: the pool closes a failed connection in the background).
func waitHungClosed(t *testing.T, f *dlFake, want int64) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for f.hungClosed.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%d hung connections closed by the client within %v, want %d", f.hungClosed.Load(), testWait, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The stall limit of a run is above everything one item may take: articleTries times pool wait,
// connect and the total ARTICLE deadline (twice each), the wait for a lost connection and a margin, at
// least the floor, saturating; a step configured without a deadline means no limit (0).
func TestDownloadStallLimit(t *testing.T) {
	floor := downloadStallFloor
	defAD := (&nntp.BackendConfig{}).ArticleDeadline()
	for _, c := range []struct {
		name string
		b    *nntp.BackendConfig
		want time.Duration
	}{
		{"nil backend", nil, floor},
		{"defaults", &nntp.BackendConfig{}, articleTries*(nntp.DefaultPoolWaitTimeout+2*config.DefaultConnectTimeout+2*defAD) + downloadStallMargin},
		{"configured", &nntp.BackendConfig{ArticleTimeout: 5 * time.Minute, ConnectTimeout: 10 * time.Second, PoolWaitTimeout: 20 * time.Second, ReconnectFor: time.Hour},
			articleTries*(20*time.Second+20*time.Second+10*time.Minute) + time.Hour + downloadStallMargin},
		{"short deadlines", &nntp.BackendConfig{ArticleTimeout: time.Second, ConnectTimeout: time.Second, PoolWaitTimeout: time.Second}, floor},
		{"no read timeout: the article budget bounds it", &nntp.BackendConfig{ReadTimeout: -1}, articleTries*(nntp.DefaultPoolWaitTimeout+2*config.DefaultConnectTimeout+2*defAD) + downloadStallMargin},
		{"no connect deadline", &nntp.BackendConfig{ConnectTimeout: -1}, 0},
		{"no pool wait deadline", &nntp.BackendConfig{PoolWaitTimeout: -1}, 0},
		{"no ARTICLE deadline", &nntp.BackendConfig{ArticleTimeout: -1}, 0},
		{"no read timeout and no budget", &nntp.BackendConfig{ReadTimeout: -1, MaxArticleResponseBytes: -1}, 0},
		{"saturating", &nntp.BackendConfig{ArticleTimeout: time.Duration(math.MaxInt64 - 1)}, time.Duration(math.MaxInt64)},
	} {
		got := downloadStallLimit(c.b)
		if got != c.want {
			t.Errorf("%s: downloadStallLimit = %v, want %v", c.name, got, c.want)
		}
		if c.b != nil && got > 0 && got != time.Duration(math.MaxInt64) {
			if ad := c.b.ArticleDeadline(); got <= ad {
				t.Errorf("%s: stall limit %v not above the ARTICLE deadline %v", c.name, got, ad)
			}
		}
	}
	if defAD <= nntp.DefaultClientReadTimeout {
		t.Errorf("default ARTICLE deadline %v not above the read timeout %v", defAD, nntp.DefaultClientReadTimeout)
	}
}
