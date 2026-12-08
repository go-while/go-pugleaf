package nntp

// fetcher-empty-gap, the client half: Pool.XHdrFetchRangeStats (the fetcher's listing) takes a
// 423 to any request of its range as "no article in these numbers" (RFC 3977 8.5.2), not only
// to a continuation re-ask, and counts the reply lines it read but did not stream. The fetcher
// (internal/processor DownloadArticles) passes a range only when the listing returned nil and
// dropped no line. XHdrStreamedWait keeps a first-ask 423 an error
// (TestCliUpXHdrRecordCap/423-keeps-the-connection).

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// emptyGapStream runs pool.XHdrFetchRangeStats over start-end and returns the streamed numbers,
// the stats and the error.
func emptyGapStream(t *testing.T, pool *Pool, group string, start, end int64) ([]int64, XHdrRangeStats, error) {
	t.Helper()
	ch := make(chan HeaderLine, 64)
	var nums []int64
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for h := range ch {
			nums = append(nums, h.ArticleNum)
		}
	}()
	var stats XHdrRangeStats
	err := cliQuirkRun(t, fmt.Sprintf("XHdrFetchRangeStats %d-%d", start, end), func() error {
		return pool.XHdrFetchRangeStats(group, start, end, ch, nil, &stats)
	})
	<-drained
	return nums, stats, err
}

// A group with 1-5 and 2001-2010 (6-2000 gone): the 423 to the re-ask after record 5 ends its
// request as empty, and so does the 423 to the first ask of 1001-2000 (the second listing);
// both listings return nil with every record, nothing dropped, and the connection stays in
// the pool.
func TestCliXHdrFetchRangeEmptyGap(t *testing.T) {
	const g = "gap.group"
	st := cliFakeNewStore()
	cliQuirkFill(st, g, 1, 5)
	cliQuirkFillMore(st, g, 2001, 2010)
	s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{})
	pool := cliQuirkPool(t, s)

	nums, stats, err := emptyGapStream(t, pool, g, 1, 2010)
	if err != nil {
		t.Fatalf("XHdrFetchRangeStats 1-2010: %v, want nil (the gap answered with 423)", err)
	}
	var want []int64
	for n := int64(1); n <= 2010; n++ {
		if n <= 5 || n > 2000 {
			want = append(want, n)
		}
	}
	if !slices.Equal(nums, want) {
		t.Fatalf("streamed %v, want %v", nums, want)
	}
	if stats.Dropped != 0 {
		t.Errorf("Dropped = %d, want 0", stats.Dropped)
	}
	// the re-ask after record 5 asks the next 1000 numbers from 6 (6-1005); its 423 ends them,
	// so the stream goes on at 1006 (2001-2005 are in 1006-2005)
	wantX := []string{"XHDR message-id 1-1000", "XHDR message-id 6-1005", "XHDR message-id 1006-2005", "XHDR message-id 2006-2010"}
	if got := groupSelLines(s, "XHDR"); !slices.Equal(got, wantX) {
		t.Errorf("XHDR lines %q, want %q", got, wantX)
	}
	if n := s.Accepted(); n != 1 {
		t.Errorf("server accepted %d connections, want 1 (a 423 leaves the session in sync)", n)
	}
	if st := pool.Stats(); st.IdleConnections != 1 {
		t.Errorf("pool stats %+v: want the connection idle in the pool", st)
	}

	// the gap alone: one 423, a complete empty listing. The connection still has the group
	// selected (the first listing ended on records), so the only GROUP is the check of the
	// empty end (checkAfterEmptyEnd).
	groupsBefore := len(groupSelLines(s, "GROUP"))
	nums, stats, err = emptyGapStream(t, pool, g, 1001, 2000)
	if err != nil || len(nums) != 0 || stats.Dropped != 0 {
		t.Fatalf("XHdrFetchRangeStats 1001-2000: %v, %d records, %d dropped; want nil, 0, 0", err, len(nums), stats.Dropped)
	}
	if n := len(groupSelLines(s, "GROUP")) - groupsBefore; n != 1 {
		t.Errorf("%d GROUP commands for the gap listing, want 1 (the check of the empty end)", n)
	}
	if n := s.Accepted(); n != 1 {
		t.Errorf("server accepted %d connections, want 1 (the check keeps the connection)", n)
	}
}

// Lines that are read but not streamed (malformed, number 0, outside the range) are counted:
// the fetcher must not take the numbers around them as absent.
func TestCliXHdrFetchRangeDroppedLines(t *testing.T) {
	const g = "dropped.group"
	st := cliFakeNewStore()
	cliQuirkFill(st, g, 1, 10)
	// the records of 6, 7 and 8 are replaced by a malformed line, number 0 and number 99
	so := cliFakeStoreOpts{HdrLines: func(conn int, group, field string, lines []string) []string {
		if len(lines) == 10 && strings.HasPrefix(lines[0], "1 ") {
			lines[5], lines[6], lines[7] = "abc <malformed@dropped.invalid>", "0 <zero@dropped.invalid>", "99 <outside@dropped.invalid>"
		}
		return lines
	}}
	s := cliStoreServer(t, st, so, cliFakeFaults{})
	pool := cliQuirkPool(t, s)

	nums, stats, err := emptyGapStream(t, pool, g, 1, 10)
	if err != nil {
		t.Fatalf("XHdrFetchRangeStats 1-10: %v", err)
	}
	if want := []int64{1, 2, 3, 4, 5, 9, 10}; !slices.Equal(nums, want) {
		t.Fatalf("streamed %v, want %v", nums, want)
	}
	if stats.Dropped != 3 {
		t.Errorf("Dropped = %d, want 3 (malformed, number 0, outside 1-10)", stats.Dropped)
	}
	if stats.Malformed != 2 {
		t.Errorf("Malformed = %d, want 2 (malformed, number 0; the record outside the range names its number)", stats.Malformed)
	}
	if stats.MisplacedMin != 0 {
		t.Errorf("MisplacedMin = %d, want 0 (99 lies outside the whole range 1-10)", stats.MisplacedMin)
	}
}

// A record of the whole range named in the reply to a later window (the re-ask 6-10 names 3)
// is dropped like any record outside its request, and MisplacedMin reports it: it lies inside
// the listed range 1-10, so the fetcher's partial checkpoint must stay below it.
func TestCliXHdrFetchRangeMisplacedRecord(t *testing.T) {
	const g = "misplaced.group"
	st := cliFakeNewStore()
	cliQuirkFill(st, g, 1, 10)
	so := cliFakeStoreOpts{HdrLines: func(conn int, group, field string, lines []string) []string {
		switch {
		case len(lines) == 10 && strings.HasPrefix(lines[0], "1 "):
			return lines[:5] // capped: 1-5, the re-ask asks 6-10
		case len(lines) > 0 && strings.HasPrefix(lines[0], "6 "):
			lines[len(lines)-1] = "3 <misplaced@dropped.invalid>" // 3 in place of 10
		}
		return lines
	}}
	s := cliStoreServer(t, st, so, cliFakeFaults{})
	pool := cliQuirkPool(t, s)

	nums, stats, err := emptyGapStream(t, pool, g, 1, 10)
	if err != nil {
		t.Fatalf("XHdrFetchRangeStats 1-10: %v", err)
	}
	// 1-5, then 6-9 (3 dropped in place of 10), then the re-ask 10-10 lists 10
	if want := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}; !slices.Equal(nums, want) {
		t.Fatalf("streamed %v, want %v", nums, want)
	}
	if stats.MisplacedMin != 3 || stats.Malformed != 0 || stats.Dropped != 1 {
		t.Errorf("stats %+v, want MisplacedMin 3, Malformed 0, Dropped 1", stats)
	}
}

// A 423 to the last request of the range with more reply lines behind it (a broken server)
// shows nothing: the listing fails with ErrStrayReply instead of reporting the range listed,
// and the pool closes the connection.
func TestCliXHdrFetchRangeStray423(t *testing.T) {
	const g = "stray.gap"
	st := cliFakeNewStore()
	cliQuirkFill(st, g, 1, 5)
	cliQuirkFillMore(st, g, 2001, 2010)
	s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{
		OverrideLine: map[string][]string{"XHDR message-id 1001-2000": {"423 no articles in that range", "221 <x@stray.invalid>", "."}},
	})
	cfg := cliBackend(s)
	cfg.MaxConns = 1
	cfg.AuthFailureBackoff = -1
	cfg.IdleExpire = -1
	pool := NewPool(cfg)
	t.Cleanup(func() { _ = pool.ClosePool() })

	nums, _, err := emptyGapStream(t, pool, g, 1001, 2000)
	if !errors.Is(err, ErrStrayReply) {
		t.Fatalf("XHdrFetchRangeStats 1001-2000: err %v, want ErrStrayReply", err)
	}
	if len(nums) != 0 {
		t.Errorf("streamed %v from a 423 with stray lines", nums)
	}
	cliSessWaitStats(t, pool, "the stray connection closed", func(ps PoolStats) bool {
		return ps.ActiveConnections == 0 && ps.TotalClosed == 1
	})
}

// In the fetcher's listing the 211 must name the group asked for: a 211 for another group
// stops it with ErrWrongGroup before any XHDR is sent; a name that differs only in case is
// accepted, for the request and for the check of the empty end.
func TestCliXHdrFetchRangeGroupName(t *testing.T) {
	stream := func(t *testing.T, c *BackendConn) error {
		t.Helper()
		ch := make(chan HeaderLine, 8)
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range ch {
			}
		}()
		var stats XHdrRangeStats
		err := cliQuirkRun(t, "xhdrStreamed 1-3", func() error {
			return c.xhdrStreamed("asked.group", "message-id", 1, 3, ch, nil, true, &stats)
		})
		<-drained
		return err
	}
	t.Run("other-group", func(t *testing.T) {
		s := newCliFakeServer(t, cliFakeOpts{Script: []cliFakeStep{
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 other.group"}},
		}})
		c, err := cliDial(t, s, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		if err := stream(t, c); !errors.Is(err, ErrWrongGroup) {
			t.Fatalf("listing under another group: err %v, want ErrWrongGroup", err)
		}
		if n := len(groupSelLines(s, "XHDR")); n != 0 {
			t.Errorf("%d XHDR commands under another group's selection, want 0", n)
		}
	})
	t.Run("case-only", func(t *testing.T) {
		s := newCliFakeServer(t, cliFakeOpts{Script: []cliFakeStep{
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 ASKED.GROUP"}},
			{Expect: "XHDR message-id 1-3", Reply: []string{"423 No articles in that range"}},
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 Asked.Group"}},
		}})
		c, err := cliDial(t, s, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		if err := stream(t, c); err != nil {
			t.Fatalf("listing with a case-only echo: %v, want nil", err)
		}
		if m := s.Mismatches(); len(m) != 0 {
			t.Fatalf("Mismatches() = %q", m)
		}
	})
	// a GROUP failure at the check is reported as what it is, not as stray data; the listing
	// still fails
	t.Run("check-411", func(t *testing.T) {
		s := newCliFakeServer(t, cliFakeOpts{Script: []cliFakeStep{
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 asked.group"}},
			{Expect: "XHDR message-id 1-3", Reply: []string{"423 No articles in that range"}},
			{Expect: "GROUP asked.group", Reply: []string{"411 No such group"}},
		}})
		c, err := cliDial(t, s, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		err = stream(t, c)
		if err == nil || errors.Is(err, ErrStrayReply) || errors.Is(err, ErrWrongGroup) {
			t.Fatalf("listing whose check got a 411: err %v, want a GROUP error that is neither stray nor wrong group", err)
		}
	})
}
