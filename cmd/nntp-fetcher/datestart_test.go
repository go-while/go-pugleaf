package main

// findDateStart (plan fetcher-date-start-nonmonotone) against the kit's fake server in Store
// mode (127.0.0.1:0, never another host): the start of a date run is the lowest article whose
// Date is on/after the target or unreadable, also when the Dates are not in number order (a
// backfill numbered after newer articles). Hang guards only (routeE2EWait): no step asserts a
// duration.

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

const dsfGroup = "alt.date.start"

var (
	dsfOld    = time.Date(2005, 3, 1, 12, 0, 0, 0, time.UTC) // a backfill
	dsfRecent = time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	dsfTarget = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

// dsfServe starts a fake provider with the articles nums of dsfGroup dated date(n) and the
// store options so, and returns a pool for it and the server.
func dsfServe(t *testing.T, nums []int64, date func(n int64) time.Time, so fakeserver.StoreOptions) (*nntp.Pool, *fakeserver.Server) {
	t.Helper()
	st := fakeserver.NewStore()
	st.AddGroup(dsfGroup, "date start test")
	for _, n := range nums {
		a := routeE2EArticleAt("t", dsfGroup, int(n), date(n))
		a.Number = n
		st.AddArticle(dsfGroup, a)
	}
	srv, err := fakeserver.Start(fakeserver.Options{Addr: "127.0.0.1:0", Store: st, StoreOpts: so, Deadline: routeE2EWait})
	if err != nil {
		t.Skipf("fake provider: %v", err)
	}
	t.Cleanup(srv.Close)
	pool := nntp.NewPool(&nntp.BackendConfig{
		Host:               "127.0.0.1",
		Port:               srv.Port(),
		MaxConns:           2,
		ConnectTimeout:     30 * time.Second,
		AuthFailureBackoff: -1,
		Provider:           &config.Provider{Name: "date-start-fake", Host: "127.0.0.1", Port: srv.Port()},
	})
	t.Cleanup(func() { _ = pool.ClosePool() })
	return pool, srv
}

// dsfRange is from..to.
func dsfRange(from, to int64) []int64 {
	var out []int64
	for n := from; n <= to; n++ {
		out = append(out, n)
	}
	return out
}

// dsfChunk sets dateStartChunk for one test.
func dsfChunk(t *testing.T, n int64) {
	t.Helper()
	prev := dateStartChunk
	dateStartChunk = n
	t.Cleanup(func() { dateStartChunk = prev })
}

// dsfDateLines counts the XHDR Date commands srv got.
func dsfDateLines(srv *fakeserver.Server) int {
	var n int
	for _, l := range srv.Lines() {
		if f := strings.Fields(l); len(f) >= 2 && strings.EqualFold(f[0], "XHDR") && strings.EqualFold(f[1], "Date") {
			n++
		}
	}
	return n
}

func dsfFind(t *testing.T, pool *nntp.Pool, first, last int64, target time.Time) int64 {
	t.Helper()
	got, err := findDateStart(pool, dsfGroup, target, first, last, nil)
	if err != nil {
		t.Fatalf("findDateStart: %v", err)
	}
	return got
}

// Recent articles numbered below a backfill block: the start is the first recent one, not one
// above the backfill (a bisection by Date landed at 49 here and skipped 1-10).
func TestFindDateStartBackfillBlock(t *testing.T) {
	for _, c := range []struct {
		name   string
		recent func(n int64) bool
		want   int64
	}{
		{"recent-first", func(n int64) bool { return n <= 10 || n > 50 }, 1},
		{"recent-between", func(n int64) bool { return (n > 40 && n <= 50) || n > 80 }, 41},
	} {
		t.Run(c.name, func(t *testing.T) {
			pool, _ := dsfServe(t, dsfRange(1, 90), func(n int64) time.Time {
				if c.recent(n) {
					return dsfRecent.Add(time.Duration(n) * time.Hour)
				}
				return dsfOld.Add(time.Duration(n) * time.Hour)
			}, fakeserver.StoreOptions{})
			if got := dsfFind(t, pool, 1, 90, dsfTarget); got != c.want {
				t.Errorf("start %d, want %d", got, c.want)
			}
		})
	}
}

// Rising Dates: the first article on/after the target.
func TestFindDateStartRising(t *testing.T) {
	day0 := time.Date(2020, 1, 1, 12, 0, 0, 0, time.UTC)
	date := func(n int64) time.Time { return day0.AddDate(0, 0, int(n)) }
	pool, _ := dsfServe(t, dsfRange(1, 100), date, fakeserver.StoreOptions{})
	if got := dsfFind(t, pool, 1, 100, date(37).Add(-time.Hour)); got != 37 {
		t.Errorf("start %d, want 37", got)
	}
}

// An unreadable or missing Date below the first article on/after the target is a start too
// (unknown is fetched, never skipped).
func TestFindDateStartUnreadableDate(t *testing.T) {
	for _, value := range []string{"not a date", "(none)"} {
		t.Run(strconv.Quote(value), func(t *testing.T) {
			so := fakeserver.StoreOptions{HdrLines: func(conn int, group, field string, lines []string) []string {
				if !strings.EqualFold(field, "Date") {
					return lines
				}
				for i, l := range lines {
					if strings.HasPrefix(l, "12 ") {
						lines[i] = "12 " + value
					}
				}
				return lines
			}}
			pool, _ := dsfServe(t, dsfRange(1, 60), func(n int64) time.Time {
				if n > 50 {
					return dsfRecent
				}
				return dsfOld
			}, so)
			if got := dsfFind(t, pool, 1, 60, dsfTarget); got != 12 {
				t.Errorf("start %d, want 12 (the article with Date %q)", got, value)
			}
		})
	}
}

// A dropped reply line (no article number) may stand for any article of its chunk: the start is
// the chunk's first number.
func TestFindDateStartDroppedLine(t *testing.T) {
	dsfChunk(t, 1000)
	so := fakeserver.StoreOptions{HdrLines: func(conn int, group, field string, lines []string) []string {
		for i, l := range lines {
			if strings.HasPrefix(l, "1500 ") {
				lines[i] = "x" + l
			}
		}
		return lines
	}}
	pool, _ := dsfServe(t, dsfRange(1, 3000), func(n int64) time.Time {
		if n > 2500 {
			return dsfRecent
		}
		return dsfOld
	}, so)
	if got := dsfFind(t, pool, 1, 3000, dsfTarget); got != 1001 {
		t.Errorf("start %d, want 1001 (the first number of the chunk with the dropped line)", got)
	}
}

// A gap of more than 1000 numbers (423 to whole requests) is crossed.
func TestFindDateStartGap(t *testing.T) {
	nums := append(dsfRange(1, 5), dsfRange(2001, 2010)...)
	pool, _ := dsfServe(t, nums, func(n int64) time.Time {
		if n > 2000 {
			return dsfRecent
		}
		return dsfOld
	}, fakeserver.StoreOptions{})
	if got := dsfFind(t, pool, 1, 2010, dsfTarget); got != 2001 {
		t.Errorf("start %d, want 2001", got)
	}
}

// The search goes on over chunks and stops after the chunk with the start.
func TestFindDateStartChunks(t *testing.T) {
	dsfChunk(t, 1000)
	pool, srv := dsfServe(t, dsfRange(1, 3500), func(n int64) time.Time {
		if n >= 2600 {
			return dsfRecent
		}
		return dsfOld
	}, fakeserver.StoreOptions{})
	if got := dsfFind(t, pool, 1, 3500, dsfTarget); got != 2600 {
		t.Errorf("start %d, want 2600", got)
	}
	if got := dsfDateLines(srv); got != 3 {
		t.Errorf("%d XHDR Date commands, want 3 (1-1000, 1001-2000, 2001-3000)", got)
	}
}

// Nothing on/after the target: the start is the last article.
func TestFindDateStartNoneAfter(t *testing.T) {
	pool, _ := dsfServe(t, dsfRange(1, 40), func(n int64) time.Time { return dsfOld }, fakeserver.StoreOptions{})
	if got := dsfFind(t, pool, 1, 40, dsfTarget); got != 40 {
		t.Errorf("start %d, want 40", got)
	}
}

// A provider without XHDR: an error, no start (the caller writes no progress).
func TestFindDateStartXhdrUnsupported(t *testing.T) {
	pool, _ := dsfServe(t, dsfRange(1, 40), func(n int64) time.Time { return dsfRecent }, fakeserver.StoreOptions{NoXhdr: true})
	if got, err := findDateStart(pool, dsfGroup, dsfTarget, 1, 40, nil); err == nil {
		t.Fatalf("findDateStart without XHDR: start %d and no error, want an error", got)
	}
}
