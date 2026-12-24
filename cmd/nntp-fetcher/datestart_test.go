package main

// findDateStart (plan fetcher-date-start-nonmonotone) against the kit's fake server in Store
// mode (127.0.0.1:0, never another host): the start of a date run is the lowest article whose
// Date is on/after the target or unreadable, also when the Dates are not in number order (a
// backfill numbered after newer articles). Hang guards only (routeE2EWait): no step asserts a
// duration.

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/processor"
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

// dsfFind runs findDateStart with the width of a -max-batch range.
func dsfFind(t *testing.T, pool *nntp.Pool, first, last int64, target time.Time) int64 {
	t.Helper()
	return dsfFindW(t, pool, first, last, processor.MaxBatchSize, target)
}

// dsfFindW runs findDateStart with the given width (the download's range size).
func dsfFindW(t *testing.T, pool *nntp.Pool, first, last, width int64, target time.Time) int64 {
	t.Helper()
	got, err := findDateStart(pool, dsfGroup, target, first, last, width, nil)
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

// The search goes on over chunks and stops dateStartChunk numbers after the chunk with the
// start.
func TestFindDateStartChunks(t *testing.T) {
	dsfChunk(t, 1000)
	pool, srv := dsfServe(t, dsfRange(1, 6000), func(n int64) time.Time {
		if n >= 2600 {
			return dsfRecent
		}
		return dsfOld
	}, fakeserver.StoreOptions{})
	if got := dsfFind(t, pool, 1, 6000, dsfTarget); got != 2600 {
		t.Errorf("start %d, want 2600", got)
	}
	if got := dsfDateLines(srv); got != 4 {
		t.Errorf("%d XHDR Date commands, want 4 (1-1000, 1001-2000, 2001-3000, and 3001-4000 after the start)", got)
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
	if got, err := findDateStart(pool, dsfGroup, dsfTarget, 1, 40, 1000, nil); err == nil {
		t.Fatalf("findDateStart without XHDR: start %d and no error, want an error", got)
	}
}

// dsfCapHandler serves dsfGroup with articles 1-oldTo (old), none up to recentFrom-1 and
// recentFrom-last (recent) like a provider that answers only the first capSpan numbers of an
// XHDR request (423 when that part is empty) without saying so (review r1 finding 1).
func dsfCapHandler(capSpan, oldTo, recentFrom, last int64) func(c *fakeserver.Conn) {
	exists := func(n int64) bool { return (n >= 1 && n <= oldTo) || (n >= recentFrom && n <= last) }
	return func(c *fakeserver.Conn) {
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			f := strings.Fields(line)
			if len(f) == 0 {
				_ = c.WriteLines("500 empty command")
				continue
			}
			switch strings.ToUpper(f[0]) {
			case "QUIT":
				_ = c.WriteLines("205 bye")
				return
			case "MODE":
				_ = c.WriteLines("200 reader mode")
			case "CAPABILITIES":
				_ = c.WriteLines("101 capability list follows", "VERSION 2", "READER", ".")
			case "GROUP":
				if len(f) != 2 || f[1] != dsfGroup {
					_ = c.WriteLines("411 no such newsgroup")
					continue
				}
				_ = c.WriteLines(fmt.Sprintf("211 %d 1 %d %s", oldTo+last-recentFrom+1, last, dsfGroup))
			case "XHDR":
				lo, hi, ok := strings.Cut(f[len(f)-1], "-")
				from, err1 := strconv.ParseInt(lo, 10, 64)
				to, err2 := strconv.ParseInt(hi, 10, 64)
				if len(f) != 3 || !ok || err1 != nil || err2 != nil {
					_ = c.WriteLines("501 bad range")
					continue
				}
				to = min(to, from+capSpan-1, last)
				out := []string{"221 Date header follows"}
				for n := from; n <= to; n++ {
					if !exists(n) {
						continue
					}
					d := dsfOld
					if n >= recentFrom {
						d = dsfRecent
					}
					out = append(out, strconv.FormatInt(n, 10)+" "+d.Format(fakeserver.DateLayout))
				}
				if len(out) == 1 {
					_ = c.WriteLines("423 no articles in that range")
					continue
				}
				_ = c.WriteLines(append(out, ".")...)
			default:
				_ = c.WriteLines("500 unknown command")
			}
		}
	}
}

// A provider that serves only the first 100 numbers of a request and 423 to an empty rest,
// with -max-batch 100 (set at or below the provider's cap): every Date request stays within
// it, so 201-300 behind the empty 101-200 is listed (before: XHDR Date 1-300 got 1-100, the
// continuation 101-300 a 423, and the search passed 201-299 as empty).
func TestFindDateStartProviderRangeCap(t *testing.T) {
	prev := processor.MaxBatchSize
	processor.MaxBatchSize = 100
	t.Cleanup(func() { processor.MaxBatchSize = prev })
	pool := dsfCapPool(t, dsfCapHandler(100, 100, 201, 300))
	if got := dsfFind(t, pool, 1, 300, dsfTarget); got != 201 {
		t.Errorf("start %d, want 201 (the first recent article behind the gap)", got)
	}
}

// The same provider with -fetch-articles-per-group 100 below -max-batch 1000: the Date
// requests stay within the download's range size, so 1101-1200 behind the empty 101-1100 is
// listed (review r2 finding 2; before: XHDR Date 1-1000 got 1-100, 101-1000 and 1001-1200
// a 423, and the search passed 1101-1199 as empty).
func TestFindDateStartWidthFromRange(t *testing.T) {
	pool := dsfCapPool(t, dsfCapHandler(100, 100, 1101, 1200))
	if got := dsfFindW(t, pool, 1, 1200, 100, dsfTarget); got != 1101 {
		t.Errorf("start %d, want 1101 (the first recent article behind the gap)", got)
	}
}

// dsfCapPool starts a fake provider with handler h and returns a pool for it.
func dsfCapPool(t *testing.T, h func(c *fakeserver.Conn)) *nntp.Pool {
	t.Helper()
	srv := fakeserver.New(t, fakeserver.Options{Deadline: routeE2EWait, Handler: h})
	pool := nntp.NewPool(&nntp.BackendConfig{
		Host:               srv.Host(),
		Port:               srv.Port(),
		MaxConns:           1,
		ConnectTimeout:     30 * time.Second,
		AuthFailureBackoff: -1,
		Provider:           &config.Provider{Name: "date-start-cap", Host: srv.Host(), Port: srv.Port()},
	})
	t.Cleanup(func() { _ = pool.ClosePool() })
	return pool
}

// A record missing from its own chunk's reply and named in the next chunk's reply (below that
// request) is dropped there; the start must not pass it (review r1 finding 3), also when the
// chunk it is missing from has a start of its own at its end (review r2 finding 1: 1000 is
// recent too; with the default dateStartChunk and -max-batch 1000).
func TestFindDateStartRecordInLaterChunk(t *testing.T) {
	for _, c := range []struct {
		name   string
		chunk  int64
		recent func(n int64) bool
	}{
		{"no-start-in-its-chunk", 1000, func(n int64) bool { return false }},
		{"start-at-chunk-end", 0, func(n int64) bool { return n == 1000 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.chunk > 0 {
				dsfChunk(t, c.chunk)
			}
			dsfRecordInLaterChunk(t, c.recent)
		})
	}
}

// dsfRecordInLaterChunk serves 1-3000, old unless recent(n), with 999 (recent) left out of the
// reply to 1-1000 and named in the reply to 1001-2000; the start must be at most 999.
func dsfRecordInLaterChunk(t *testing.T, recent func(n int64) bool) {
	t.Helper()
	so := fakeserver.StoreOptions{HdrLines: func(conn int, group, field string, lines []string) []string {
		var out []string
		for _, l := range lines {
			if !strings.HasPrefix(l, "999 ") { // 999 left out of its own reply
				out = append(out, l)
			}
		}
		if len(out) > 0 && strings.HasPrefix(out[0], "1001 ") {
			for i, l := range out {
				if strings.HasPrefix(l, "1500 ") { // ... and named in the next one, in place of 1500 (no more lines than asked for)
					out[i] = "999 " + dsfRecent.Format(fakeserver.DateLayout)
				}
			}
		}
		return out
	}}
	pool, _ := dsfServe(t, dsfRange(1, 3000), func(n int64) time.Time {
		if recent(n) {
			return dsfRecent
		}
		return dsfOld
	}, so)
	if got := dsfFind(t, pool, 1, 3000, dsfTarget); got > 999 {
		t.Errorf("start %d, want at most 999 (named in the reply to 1001-2000)", got)
	}
}
