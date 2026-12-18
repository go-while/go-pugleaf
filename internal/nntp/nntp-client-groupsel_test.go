package nntp

// One GROUP per group and connection (plan fetcher-fewer-group). A provider's nnrpd log showed
// our fetcher selecting the same group again and again on one connection: the XHDR stream asks
// a range in windows of 1000 numbers and sent GROUP before every window
// ("GROUP alt.fan.pst / XHDR message-id 11-1010 / GROUP alt.fan.pst / XHDR message-id
// 1011-2010 / GROUP alt.fan.pst / XHDR message-id 2011-2269"), and the start-by-date search
// sent GROUP before every XOVER window. A BackendConn now remembers the group it selected and
// sends GROUP only when another group (or none) is selected, or when the numbers asked for lie
// above the Last of its GROUP. The servers are kit Store servers on 127.0.0.1:0; every call
// runs under cliQuirkRun (cliWait is a hang guard only, no wall-clock assertion).

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	testkit "github.com/go-while/nntp-testkit"
)

// groupSelLines returns the client lines of s whose first word is one of verbs, in order.
func groupSelLines(s *cliFakeServer, verbs ...string) []string {
	var out []string
	for _, l := range s.Lines() {
		w, _, _ := strings.Cut(l, " ")
		for _, v := range verbs {
			if strings.EqualFold(w, v) {
				out = append(out, l)
				break
			}
		}
	}
	return out
}

// groupSelStream runs pool.XHdrFetchRange over start-end and returns the article numbers it
// streamed.
func groupSelStream(t *testing.T, pool *Pool, group string, start, end int64) []HeaderLine {
	t.Helper()
	ch := make(chan HeaderLine, 64)
	var got []HeaderLine
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for h := range ch {
			got = append(got, h)
		}
	}()
	err := cliQuirkRun(t, fmt.Sprintf("XHdrFetchRange %s %d-%d", group, start, end), func() error {
		return pool.XHdrFetchRange(group, start, end, ch, nil)
	})
	<-drained
	if err != nil {
		t.Fatalf("XHdrFetchRange %s %d-%d: %v", group, start, end, err)
	}
	return got
}

// The trace of the report, on one connection: the check selects alt.fan.pst, the XHDR stream
// over 11-2269 asks in three windows of up to 1000 numbers without selecting again, and the
// checks of two more groups select each once. Before the fix every XHDR window had its own
// GROUP in front of it (4 GROUP alt.fan.pst instead of 1).
func TestCliGroupSelXHdrWindowsOneGroup(t *testing.T) {
	const group = "alt.fan.pst"
	newServer := func(t *testing.T) (*cliFakeServer, *Pool) {
		st := cliFakeNewStore()
		st.AddGenerated(group, "generated group", cliFakeGenerator{Low: 1, High: 2269})
		cliQuirkFill(st, "alt.fan.pst.d", 1, 3)
		cliQuirkFill(st, "alt.fan.porkins", 1, 3)
		s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{})
		cfg := cliBackend(s)
		cfg.MaxConns = 1 // one connection, as in the provider's log
		cfg.AuthFailureBackoff = -1
		cfg.IdleExpire = -1 // never expires: no Cleanup pass closes a connection mid-test
		pool := NewPool(cfg)
		t.Cleanup(func() { _ = pool.ClosePool() })
		return s, pool
	}
	windows := []string{
		"XHDR message-id 11-1010",
		"XHDR message-id 1011-2010",
		"XHDR message-id 2011-2269",
	}
	check := func(t *testing.T, pool *Pool, g string) {
		t.Helper()
		if err := cliQuirkRun(t, "SelectGroup "+g, func() error { _, err := pool.SelectGroup(g); return err }); err != nil {
			t.Fatalf("SelectGroup %s: %v", g, err)
		}
	}

	t.Run("check-then-stream", func(t *testing.T) {
		s, pool := newServer(t)
		check(t, pool, group)
		if got := groupSelStream(t, pool, group, 11, 2269); len(got) != 2259 {
			t.Fatalf("streamed %d message-ids, want 2259", len(got))
		}
		check(t, pool, "alt.fan.pst.d")
		check(t, pool, "alt.fan.porkins")
		want := append(append([]string{"GROUP " + group}, windows...), "GROUP alt.fan.pst.d", "GROUP alt.fan.porkins")
		if got := groupSelLines(s, "GROUP", "XHDR"); !slices.Equal(got, want) {
			t.Fatalf("GROUP/XHDR lines\n%q\nwant\n%q", got, want)
		}
		if n := s.Accepted(); n != 1 {
			t.Fatalf("server accepted %d connections, want 1", n)
		}
	})

	t.Run("stream-alone", func(t *testing.T) {
		s, pool := newServer(t)
		groupSelStream(t, pool, group, 11, 2269)
		want := append([]string{"GROUP " + group}, windows...)
		if got := groupSelLines(s, "GROUP", "XHDR"); !slices.Equal(got, want) {
			t.Fatalf("GROUP/XHDR lines\n%q\nwant\n%q", got, want)
		}
	})
}

// A full group run as the fetcher drives it (check, XHDR stream over several windows, ARTICLE
// by message-id on parallel workers) over a pool of three connections sends GROUP at most once
// on every connection: counted per connection by the store's GroupNumbers hook (GROUP is the
// only command of this run that reports group numbers).
func TestCliGroupSelFullRunPerConnection(t *testing.T) {
	const group = "full.run"
	var mu sync.Mutex
	perConn := make(map[int]int)
	st := cliFakeNewStore()
	st.AddGenerated(group, "generated group", cliFakeGenerator{Low: 1, High: 2500,
		// complete articles for ARTICLE (Newsgroups and Date headers added)
		Article: func(group string, n int64) (cliFakeArticle, bool) {
			a, ok := cliFakeGeneratedArticle(group, n)
			return a.WithDefaults(group), ok
		}})
	nums := cliFakeGroupNums(func(conn int, g cliFakeGroup) cliFakeGroup {
		mu.Lock()
		perConn[conn]++
		mu.Unlock()
		return g
	})
	s := cliStoreServer(t, st, cliFakeStoreOpts{GroupNumbers: nums}, cliFakeFaults{})
	cfg := cliBackend(s)
	cfg.MaxConns = 3
	cfg.AuthFailureBackoff = -1
	cfg.IdleExpire = -1 // never expires: no Cleanup pass closes a connection mid-test
	pool := NewPool(cfg)
	t.Cleanup(func() { _ = pool.ClosePool() })

	var gi *GroupInfo
	if err := cliQuirkRun(t, "SelectGroup", func() error { var err error; gi, err = pool.SelectGroup(group); return err }); err != nil {
		t.Fatalf("SelectGroup: %v", err)
	}
	ids := groupSelStream(t, pool, group, gi.First, gi.Last)
	if len(ids) != 2500 {
		t.Fatalf("streamed %d message-ids, want 2500", len(ids))
	}
	// ARTICLE for the first 60 on three workers, as the fetcher's download workers do
	jobs := make(chan string)
	errs := make(chan error, 60)
	var wg sync.WaitGroup
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				if _, err := pool.GetArticle(&id, true); err != nil {
					errs <- fmt.Errorf("GetArticle %s: %w", id, err)
				}
			}
		}()
	}
	if err := cliQuirkRun(t, "ARTICLE workers", func() error {
		for _, h := range ids[:60] {
			jobs <- h.Value
		}
		close(jobs)
		wg.Wait()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	// a second range of the same group (a follow-up range of -fetch-articles-per-group)
	groupSelStream(t, pool, group, 1, 1500)

	mu.Lock()
	defer mu.Unlock()
	total := 0
	for conn, n := range perConn {
		total += n
		if n > 1 {
			t.Errorf("connection %d got GROUP %d times, want at most 1", conn, n)
		}
	}
	if got := s.Count("GROUP"); got != total {
		t.Fatalf("GROUP lines %d, GroupNumbers calls %d: another command reported group numbers", got, total)
	}
	if got := s.Count("XHDR"); got != 5 {
		t.Errorf("%d XHDR commands, want 5 (windows 1-1000, 1001-2000, 2001-2500, 1-1000, 1001-1500)", got)
	}
	t.Logf("GROUP per connection: %v (%d connections)", perConn, s.Accepted())
}

// An empty group (Last 0): the check sends exactly one GROUP and nothing else follows.
func TestCliGroupSelEmptyGroupOneGroup(t *testing.T) {
	st := cliFakeNewStore()
	st.AddGroup("empty.group", "no articles")
	s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{})
	pool := cliQuirkPool(t, s)
	var gi *GroupInfo
	if err := cliQuirkRun(t, "SelectGroup", func() error { var err error; gi, err = pool.SelectGroup("empty.group"); return err }); err != nil {
		t.Fatalf("SelectGroup: %v", err)
	}
	if gi.Last != 0 {
		t.Fatalf("Last %d, want 0", gi.Last)
	}
	if got, want := groupSelLines(s, "GROUP", "XHDR", "XOVER", "LISTGROUP"), []string{"GROUP empty.group"}; !slices.Equal(got, want) {
		t.Fatalf("lines %q, want %q", got, want)
	}
}

// What makes a connection select again: another group, a failed GROUP (411), numbers above the
// Last of its GROUP, a 423 (stray lines after it may still be on the way: keepsGroup),
// LISTGROUP and a MODE READER switch.
func TestCliGroupSelReselect(t *testing.T) {
	const g = "resel.group"
	st := cliFakeNewStore()
	cliQuirkFill(st, g, 1, 20)
	cliQuirkFill(st, "other.group", 1, 5)
	for n := int64(10); n <= 15; n++ {
		st.RemoveArticle(g, n)
	}
	s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{})
	c, err := cliDial(t, s, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	xover := func(group string, from, to int64) error {
		t.Helper()
		return cliQuirkRun(t, fmt.Sprintf("XOver %s %d-%d", group, from, to), func() error {
			_, err := c.XOver(group, from, to, false)
			return err
		})
	}
	groups := func() int { return len(cliQuirkCmdLines(s, "GROUP")) }
	step := func(name string, f func() error, wantErr error, wantGroups int) {
		t.Helper()
		err := f()
		if wantErr == nil && err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if wantErr != nil && !errors.Is(err, wantErr) {
			t.Fatalf("%s: err %v, want %v", name, err, wantErr)
		}
		if got := groups(); got != wantGroups {
			t.Fatalf("after %s: %d GROUP commands, want %d (lines %q)", name, got, wantGroups, s.Lines())
		}
	}

	step("first XOVER", func() error { return xover(g, 1, 5) }, nil, 1)
	step("second XOVER, same group", func() error { return xover(g, 6, 9) }, nil, 1)
	step("XOVER over a hole (423)", func() error { return xover(g, 10, 15) }, ErrNoArticlesInRange, 1)
	step("XOVER after the 423", func() error { return xover(g, 16, 20) }, nil, 2)
	step("XHDR, same group", func() error { _, err := c.XHdr(g, "Subject", 1, 5); return err }, nil, 2)
	step("XOVER, other group", func() error { return xover("other.group", 1, 5) }, nil, 3)
	step("XOVER, back to the first group", func() error { return xover(g, 1, 5) }, nil, 4)
	step("GROUP of a missing group (411)", func() error {
		_, code, err := c.SelectGroup("no.such.group")
		if code != 411 {
			return fmt.Errorf("GROUP no.such.group: code %d err %v, want 411", code, err)
		}
		return nil
	}, nil, 5)
	if c.selected != nil {
		t.Fatalf("selected group %+v after a 411, want none", c.selected)
	}
	step("XOVER after the 411", func() error { return xover(g, 1, 5) }, nil, 6)

	// articles 21-25 arrive: a range above the Last of the last GROUP (20) selects again
	cliQuirkFillMore(st, g, 21, 25)
	step("XOVER above Last", func() error { return xover(g, 21, 25) }, nil, 7)
	step("XOVER within the new Last", func() error { return xover(g, 22, 25) }, nil, 7)

	step("LISTGROUP", func() error { _, err := c.ListGroup(g, 0, 0); return err }, nil, 7)
	step("XOVER after LISTGROUP", func() error { return xover(g, 1, 5) }, nil, 8)

	c.ModeReader = false // the next SwitchToModeReader sends MODE READER again
	if err := cliQuirkRun(t, "MODE READER", c.SwitchToModeReader); err != nil {
		t.Fatalf("SwitchToModeReader: %v", err)
	}
	step("XOVER after MODE READER", func() error { return xover(g, 1, 5) }, nil, 9)
}

// cliQuirkFillMore adds articles from..to to an existing group of st.
func cliQuirkFillMore(st *cliFakeStore, group string, from, to int64) {
	for n := from; n <= to; n++ {
		st.AddArticle(group, cliFakeArticle{
			Number:  n,
			Headers: []string{"From: tester@quirk.invalid", fmt.Sprintf("Subject: article %d", n)},
			Body:    []string{fmt.Sprintf("body of article %d", n)},
		})
	}
}

// A connection the pool closed after an error is replaced by a new one, which selects the
// group again; the old connection's selection does not carry over.
func TestCliGroupSelReconnectSelectsAgain(t *testing.T) {
	const g = "recon.group"
	st := cliFakeNewStore()
	cliQuirkFill(st, g, 1, 10)
	s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{
		Override:      map[string][]string{"XOVER": {"503 overview temporarily unavailable"}},
		OverrideFrom:  map[string]int{"XOVER": 2}, // the second XOVER of a connection fails
		OverrideTimes: map[string]int{"XOVER": 1},
	})
	cfg := cliBackend(s)
	cfg.MaxConns = 1
	cfg.AuthFailureBackoff = -1
	cfg.IdleExpire = -1 // never expires: no Cleanup pass closes a connection mid-test
	pool := NewPool(cfg)
	t.Cleanup(func() { _ = pool.ClosePool() })
	xover := func() error {
		t.Helper()
		return cliQuirkRun(t, "pool.XOver", func() error { _, err := pool.XOver(g, 1, 5, false); return err })
	}
	if err := xover(); err != nil {
		t.Fatalf("first XOVER: %v", err)
	}
	if err := xover(); err == nil {
		t.Fatal("second XOVER: no error, want the 503")
	}
	if err := xover(); err != nil {
		t.Fatalf("XOVER on the new connection: %v", err)
	}
	if n := s.Accepted(); n != 2 {
		t.Fatalf("server accepted %d connections, want 2", n)
	}
	want := []string{"GROUP " + g, "XOVER 1-5", "XOVER 1-5", "GROUP " + g, "XOVER 1-5"}
	if got := groupSelLines(s, "GROUP", "XOVER"); !slices.Equal(got, want) {
		t.Fatalf("GROUP/XOVER lines\n%q\nwant\n%q", got, want)
	}
}

// Sequential XOVER windows through the pool (the start-by-date search) reuse the one idle
// connection, which has the group selected: one GROUP for all windows, although the pool may
// open three connections. A stray block after a 423 window makes Put close that connection;
// the next window runs on a fresh one, which selects the group once, and reads its own reply.
func TestCliGroupSelPoolWindows(t *testing.T) {
	const g = "win.group"
	st := cliFakeNewStore()
	cliQuirkFill(st, g, 1, 100)
	for n := int64(41); n <= 50; n++ {
		st.RemoveArticle(g, n)
	}
	s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{
		OverrideLine: map[string][]string{"XOVER 41-50": {"423 no articles in that range", "stray line", "."}},
	})
	cfg := cliBackend(s)
	cfg.MaxConns = 3
	cfg.AuthFailureBackoff = -1
	cfg.IdleExpire = -1 // never expires: no Cleanup pass closes a connection mid-test
	pool := NewPool(cfg)
	t.Cleanup(func() { _ = pool.ClosePool() })
	window := func(from, to int64) ([]OverviewLine, error) {
		t.Helper()
		var ovs []OverviewLine
		err := cliQuirkRun(t, fmt.Sprintf("pool.XOver %d-%d", from, to), func() error {
			var err error
			ovs, err = pool.XOver(g, from, to, false)
			return err
		})
		return ovs, err
	}
	for from := int64(1); from <= 31; from += 10 {
		if ovs, err := window(from, from+9); err != nil || len(ovs) != 10 {
			t.Fatalf("window %d-%d: %d lines, err %v", from, from+9, len(ovs), err)
		}
	}
	if n := len(cliQuirkCmdLines(s, "GROUP")); n != 1 {
		t.Fatalf("GROUP sent %d times for 4 sequential windows, want 1", n)
	}
	if n := s.Accepted(); n != 1 {
		t.Fatalf("server accepted %d connections, want 1", n)
	}

	if _, err := window(41, 50); !errors.Is(err, ErrNoArticlesInRange) {
		t.Fatalf("window 41-50 (423 with a stray block): err %v, want ErrNoArticlesInRange", err)
	}
	for from := int64(51); from <= 91; from += 10 {
		ovs, err := window(from, from+9)
		if err != nil || len(ovs) != 10 || ovs[0].ArticleNum != from {
			t.Fatalf("window %d-%d after the stray block: %d lines, err %v (the connection read the leftover lines?)", from, from+9, len(ovs), err)
		}
	}
	if n := len(cliQuirkCmdLines(s, "GROUP")); n != 2 {
		t.Fatalf("GROUP sent %d times, want 2 (one per connection)", n)
	}
	if n := s.Accepted(); n != 2 {
		t.Fatalf("server accepted %d connections, want 2 (the stray connection closed, one fresh)", n)
	}
}

// settleGroup keeps the selection only after success; it clears it after any error, a 423
// included, and after a panic (which it passes on unchanged).
func TestCliGroupSelSettle(t *testing.T) {
	sel := &GroupInfo{Name: "g", First: 1, Last: 5}
	run := func(err error, doPanic bool) (selected *GroupInfo, recovered any) {
		c := NewConn(&BackendConfig{})
		c.selected = sel
		func() {
			defer func() { recovered = recover() }()
			e := err
			defer c.settleGroup(&e)
			if doPanic {
				panic("boom")
			}
		}()
		return c.selected, recovered
	}
	if got, _ := run(nil, false); got != sel {
		t.Errorf("after success: selected %+v, want kept", got)
	}
	if got, _ := run(fmt.Errorf("x: %w", ErrNoArticlesInRange), false); got != nil {
		t.Errorf("after a 423: selected %+v, want none", got)
	}
	if got, _ := run(errors.New("read: connection reset"), false); got != nil {
		t.Errorf("after an error: selected %+v, want none", got)
	}
	got, rec := run(nil, true)
	if got != nil {
		t.Errorf("after a panic: selected %+v, want none", got)
	}
	if rec != "boom" {
		t.Errorf("recovered %v, want the original panic value boom", rec)
	}
}

// A 211 that names another group than the one asked for is ErrWrongGroup in SelectGroup (its
// counts are the other group's: issues.md #4); a case-only echo passes. The selection is not
// remembered: the next XOVER sends GROUP again. A 211 without the group name is an error as
// before and is not remembered either.
func TestCliGroupSelReplyNamesOtherGroup(t *testing.T) {
	t.Run("other group", func(t *testing.T) {
		s := newCliFakeServer(t, cliFakeOpts{Script: []cliFakeStep{
			{Expect: "GROUP asked.group", Reply: []string{"211 11 90 100 other.group"}},
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 ASKED.GROUP"}},
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 other.group"}},
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 ASKED.GROUP"}},
			{Expect: "XOVER 1-3", Reply: []string{"224 overview follows", "."}},
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 asked.group"}},
			{Expect: "XOVER 1-3", Reply: []string{"224 overview follows", "."}},
			{Expect: "XOVER 1-3", Reply: []string{"224 overview follows", "."}},
		}})
		c, err := cliDial(t, s, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		var gi *GroupInfo
		if err := cliQuirkRun(t, "SelectGroup", func() error { var err error; gi, _, err = c.SelectGroup("asked.group"); return err }); !errors.Is(err, ErrWrongGroup) || gi != nil {
			t.Fatalf("SelectGroup on a 211 for other.group: %+v, %v; want nil, ErrWrongGroup", gi, err)
		}
		if err := cliQuirkRun(t, "SelectGroup", func() error { var err error; gi, _, err = c.SelectGroup("asked.group"); return err }); err != nil {
			t.Fatalf("SelectGroup on a case-only echo: %v", err)
		}
		if gi.Name != "asked.group" || gi.Count != 3 || gi.First != 1 || gi.Last != 3 {
			t.Fatalf("SelectGroup: %+v, want the counts 3 1-3 under the asked name", gi)
		}
		if c.selected != nil {
			t.Fatalf("selected %+v after a case-only 211, want none", c.selected)
		}
		xover := func() {
			t.Helper()
			if err := cliQuirkRun(t, "XOver", func() error { _, err := c.XOver("asked.group", 1, 3, false); return err }); err != nil {
				t.Fatalf("XOver: %v", err)
			}
		}
		if err := cliQuirkRun(t, "XOver mismatch", func() error {
			_, err := c.XOver("asked.group", 1, 3, false)
			return err
		}); !errors.Is(err, ErrWrongGroup) {
			t.Fatalf("XOver on a 211 for other.group: %v, want ErrWrongGroup", err)
		}
		xover() // case-only echo accepted, selection not cached
		xover() // GROUP again, now the asked group: remembered
		xover() // no GROUP
		if m := s.Mismatches(); len(m) != 0 {
			t.Fatalf("Mismatches() = %q", m)
		}
	})
	t.Run("no group name", func(t *testing.T) {
		s := newCliFakeServer(t, cliFakeOpts{Script: []cliFakeStep{
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3"}},
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 asked.group"}},
		}})
		c, err := cliDial(t, s, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		if err := cliQuirkRun(t, "SelectGroup", func() error { _, _, err := c.SelectGroup("asked.group"); return err }); err == nil {
			t.Fatal("SelectGroup with a 211 without group name: no error")
		}
		if c.selected != nil {
			t.Fatalf("selected %+v after a 211 without group name, want none", c.selected)
		}
		if err := cliQuirkRun(t, "SelectGroup", func() error { _, _, err := c.SelectGroup("asked.group"); return err }); err != nil {
			t.Fatalf("SelectGroup: %v", err)
		}
		if c.selected == nil || c.selected.Name != "asked.group" {
			t.Fatalf("selected %+v after a matching 211, want asked.group", c.selected)
		}
		if m := s.Mismatches(); len(m) != 0 {
			t.Fatalf("Mismatches() = %q", m)
		}
	})
}

// groupSelAffinityServer is a store server with groups (5 articles each) whose GROUP sequence
// per connection is recorded (the GroupNumbers hook; only GROUP and LISTGROUP call it here).
func groupSelAffinityServer(t *testing.T, groups ...string) (*cliFakeServer, func() map[int][]string) {
	t.Helper()
	var mu sync.Mutex
	seq := make(map[int][]string)
	st := cliFakeNewStore()
	for _, g := range groups {
		cliQuirkFill(st, g, 1, 5)
	}
	nums := cliFakeGroupNums(func(conn int, g cliFakeGroup) cliFakeGroup {
		mu.Lock()
		seq[conn] = append(seq[conn], g.Name)
		mu.Unlock()
		return g
	})
	s := cliStoreServer(t, st, cliFakeStoreOpts{GroupNumbers: nums}, cliFakeFaults{})
	return s, func() map[int][]string {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[int][]string, len(seq))
		for k, v := range seq {
			out[k] = append([]string(nil), v...)
		}
		return out
	}
}

// groupSelCounts returns how often each group was selected, over all connections.
func groupSelCounts(seq map[int][]string) map[string]int {
	out := make(map[string]int)
	for _, gs := range seq {
		for _, g := range gs {
			out[g]++
		}
	}
	return out
}

// The pool hands a group command the idle connection that has the group selected: the check
// of three groups (one connection each, while slots are free) and then their XOVER/XHDR need
// no further GROUP. With every slot taken, a fourth group takes the least recently returned
// idle connection and switches it with one GROUP; the group it replaced is selected again on
// its next command (on the then least recently returned connection).
func TestCliGroupSelPoolAffinity(t *testing.T) {
	s, seq := groupSelAffinityServer(t, "aff.a", "aff.b", "aff.c", "aff.d")
	cfg := cliBackend(s)
	cfg.MaxConns = 3
	cfg.AuthFailureBackoff = -1
	cfg.IdleExpire = -1 // never expires: no Cleanup pass closes a connection mid-test
	pool := NewPool(cfg)
	t.Cleanup(func() { _ = pool.ClosePool() })
	check := func(g string) {
		t.Helper()
		if err := cliQuirkRun(t, "SelectGroup "+g, func() error { _, err := pool.SelectGroup(g); return err }); err != nil {
			t.Fatalf("SelectGroup %s: %v", g, err)
		}
	}
	xover := func(g string) {
		t.Helper()
		if err := cliQuirkRun(t, "XOver "+g, func() error { _, err := pool.XOver(g, 1, 5, false); return err }); err != nil {
			t.Fatalf("XOver %s: %v", g, err)
		}
	}
	for _, g := range []string{"aff.a", "aff.b", "aff.c"} {
		check(g)
	}
	groupSelStream(t, pool, "aff.a", 1, 5)
	xover("aff.b")
	xover("aff.c")
	xover("aff.a")
	if got := groupSelCounts(seq()); !maps.Equal(got, map[string]int{"aff.a": 1, "aff.b": 1, "aff.c": 1}) {
		t.Fatalf("GROUP counts %v, want one per group (sequences %v)", got, seq())
	}
	if n := s.Accepted(); n != 3 {
		t.Fatalf("server accepted %d connections, want 3 (one per group while slots are free)", n)
	}

	// idle now, oldest first: b, c, a. d takes b's connection; b then takes c's.
	check("aff.d")
	xover("aff.b")
	xover("aff.d")
	xover("aff.a")
	want := map[string]int{"aff.a": 1, "aff.b": 2, "aff.c": 1, "aff.d": 1}
	if got := groupSelCounts(seq()); !maps.Equal(got, want) {
		t.Fatalf("GROUP counts %v, want %v (sequences %v)", got, want, seq())
	}
	if n := s.Accepted(); n != 3 {
		t.Fatalf("server accepted %d connections, want 3 (MaxConns)", n)
	}
}

// A command that needs no group (ARTICLE by message-id) takes an idle connection and leaves
// its selection as it is: the group's next XOVER on it sends no GROUP.
func TestCliGroupSelPoolArticleKeepsSelection(t *testing.T) {
	s, seq := groupSelAffinityServer(t, "keep.a")
	pool := cliQuirkPool(t, s)
	xover := func(what string) {
		t.Helper()
		if err := cliQuirkRun(t, what, func() error { _, err := pool.XOver("keep.a", 1, 5, false); return err }); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	xover("XOver")
	id := "<2.keep.a@fakeserver.invalid>"
	if err := cliQuirkRun(t, "GetArticle", func() error { _, err := pool.GetArticle(&id, false); return err }); err != nil {
		t.Fatalf("GetArticle %s: %v", id, err)
	}
	xover("XOver after ARTICLE")
	if got := groupSelCounts(seq()); got["keep.a"] != 1 {
		t.Fatalf("GROUP keep.a sent %d times, want 1 (sequences %v)", got["keep.a"], seq())
	}
	if n := s.Accepted(); n != 1 {
		t.Fatalf("server accepted %d connections, want 1", n)
	}
}

// Six groups worked on in parallel over three connections (one check each, then rounds of
// XHDR stream, XOVER windows and ARTICLE): connections switch groups, but no connection ever
// selects the group it has selected already, and at most MaxConns connections are open.
func TestCliGroupSelPoolParallelGroups(t *testing.T) {
	groups := []string{"par.a", "par.b", "par.c", "par.d", "par.e", "par.f"}
	s, seq := groupSelAffinityServer(t, groups...)
	cfg := cliBackend(s)
	cfg.MaxConns = 3
	cfg.AuthFailureBackoff = -1
	cfg.IdleExpire = -1 // never expires: no Cleanup pass closes a connection mid-test
	pool := NewPool(cfg)
	t.Cleanup(func() { _ = pool.ClosePool() })

	errs := make(chan error, len(groups))
	var wg sync.WaitGroup
	for _, g := range groups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// the check: SelectGroup always sends GROUP, once per group as in a fetcher pass
			if _, err := pool.SelectGroup(g); err != nil {
				errs <- fmt.Errorf("SelectGroup %s: %w", g, err)
				return
			}
			for round := 0; round < 3; round++ {
				ch := make(chan HeaderLine, 8)
				done := make(chan struct{})
				var ids []string
				go func() {
					defer close(done)
					for h := range ch {
						ids = append(ids, h.Value)
					}
				}()
				err := pool.XHdrFetchRange(g, 1, 5, ch, nil)
				<-done
				if err != nil {
					errs <- fmt.Errorf("XHdrFetchRange %s: %w", g, err)
					return
				}
				// windows within Last (5): a window above it selects again for fresh counts
				for w := int64(1); w <= 5; w += 2 {
					if _, err := pool.XOver(g, w, min(w+1, 5), false); err != nil {
						errs <- fmt.Errorf("XOver %s: %w", g, err)
						return
					}
				}
				for _, id := range ids[:2] {
					if _, err := pool.GetArticle(&id, false); err != nil {
						errs <- fmt.Errorf("GetArticle %s: %w", id, err)
						return
					}
				}
			}
		}()
	}
	if err := cliQuirkRun(t, "parallel groups", func() error { wg.Wait(); return nil }); err != nil {
		t.Fatal(err)
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for conn, gs := range seq() {
		for i := 1; i < len(gs); i++ {
			if gs[i] == gs[i-1] {
				t.Errorf("connection %d selected %s twice in a row (sequence %v)", conn, gs[i], gs)
			}
		}
	}
	if n := s.MaxOpen(); n > 3 {
		t.Errorf("%d connections open at once, want at most 3 (MaxConns)", n)
	}
	if st := pool.Stats(); st.ActiveConnections > 3 || st.IdleConnections != st.ActiveConnections {
		t.Errorf("pool stats %+v: want at most 3 active, all idle at the end", st)
	}
	t.Logf("GROUP counts %v over %d connections", groupSelCounts(seq()), s.Accepted())
}

// Round-1 finding R1: the XHDR stream keeps one connection across its windows. A provider
// that answers the continuation re-ask "XHDR message-id 221-1220" with a 423 and then a stray
// "221 <x>" line and a "." left those lines unread; with the remembered selection the next
// window "XHDR message-id 1221-2000" (no GROUP before it) would read them as an empty
// success, and the stream would report the whole range listed. It now stops with
// ErrStrayReply before that window, sends nothing more on the connection and the pool closes
// it.
func TestCliGroupSelXHdrStrayAfter423(t *testing.T) {
	const g = "stray.cont"
	st := cliFakeNewStore()
	cliQuirkFill(st, g, 1, 220)
	cliQuirkFillMore(st, g, 1221, 2000)
	s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{
		OverrideLine: map[string][]string{"XHDR message-id 221-1220": {"423 no articles in that range", "221 <x@stray.invalid>", "."}},
	})
	cfg := cliBackend(s)
	cfg.MaxConns = 1
	cfg.AuthFailureBackoff = -1
	cfg.IdleExpire = -1
	pool := NewPool(cfg)
	t.Cleanup(func() { _ = pool.ClosePool() })

	ch := make(chan HeaderLine, 64)
	var got []HeaderLine
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for h := range ch {
			got = append(got, h)
		}
	}()
	err := cliQuirkRun(t, "XHdrFetchRange 1-2000", func() error { return pool.XHdrFetchRange(g, 1, 2000, ch, nil) })
	<-drained
	if !errors.Is(err, ErrStrayReply) {
		t.Fatalf("XHdrFetchRange: err %v, want ErrStrayReply (the stream must not report the range listed)", err)
	}
	for _, h := range got {
		if h.ArticleNum > 220 {
			t.Fatalf("streamed article %d (%q): the stray lines were taken as a reply", h.ArticleNum, h.Value)
		}
	}
	if len(got) != 220 {
		t.Errorf("streamed %d records, want 220 (1-220 before the stray lines)", len(got))
	}
	want := []string{"GROUP " + g, "XHDR message-id 1-1000", "XHDR message-id 221-1220"}
	if lines := groupSelLines(s, "GROUP", "XHDR"); !slices.Equal(lines, want) {
		t.Errorf("GROUP/XHDR lines %q, want %q (nothing sent after the stray lines)", lines, want)
	}
	cliSessWaitStats(t, pool, "the stray connection closed", func(ps PoolStats) bool {
		return ps.ActiveConnections == 0 && ps.TotalClosed == 1
	})
}

// groupSelWaiters returns how many GetContext calls are queued in pool.
func groupSelWaiters(pool *Pool) int {
	pool.mux.Lock()
	defer pool.mux.Unlock()
	return len(pool.waiters)
}

// groupSelGet runs pool.getContext for group in a goroutine; its result arrives on the
// returned channel.
type groupSelGot struct {
	c   *BackendConn
	err error
}

func groupSelGet(ctx context.Context, pool *Pool, group string) <-chan groupSelGot {
	out := make(chan groupSelGot, 1)
	go func() {
		c, err := pool.getContext(ctx, MODE_READER_MV, group)
		out <- groupSelGot{c, err}
	}()
	return out
}

// groupSelWait receives the result of a groupSelGet under the hang guard.
func groupSelWait(t *testing.T, what string, ch <-chan groupSelGot) groupSelGot {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(cliWait):
		t.Fatalf("%s still waiting after %v", what, cliWait)
		return groupSelGot{}
	}
}

// Round-1 finding R2: a returned connection goes straight to a queued waiter, as the channel
// pool handed it to a blocked receiver: the waiter for the connection's group first, else the
// first waiter. Idle connections are not taken past queued waiters, and a waiter whose ctx
// ends leaves the queue. Every step waits for the queue state it needs (barriers, no sleeps).
func TestCliGroupSelPoolHandoff(t *testing.T) {
	st := cliFakeNewStore()
	cliQuirkFill(st, "hand.a", 1, 5)
	cliQuirkFill(st, "hand.b", 1, 5)
	s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{})
	cfg := cliBackend(s)
	cfg.MaxConns = 2
	cfg.AuthFailureBackoff = -1
	cfg.IdleExpire = -1
	pool := NewPool(cfg)
	t.Cleanup(func() { _ = pool.ClosePool() })

	var c1, c2 *BackendConn
	if err := cliQuirkRun(t, "two connections", func() error {
		var err error
		if c1, err = pool.Get(MODE_READER_MV); err != nil {
			return err
		}
		c2, err = pool.Get(MODE_READER_MV)
		return err
	}); err != nil {
		t.Fatalf("Get: %v", err)
	}
	waitQueued := func(n int) {
		t.Helper()
		testkit.WaitFor(t, cliWait, fmt.Sprintf("%d queued waiters", n), func() bool { return groupSelWaiters(pool) == n })
	}

	wA := groupSelGet(context.Background(), pool, "hand.a")
	waitQueued(1)
	wB := groupSelGet(context.Background(), pool, "hand.b")
	waitQueued(2)

	// c1 has hand.b selected: it goes to the hand.b waiter, although that one came second
	if _, _, err := c1.SelectGroup("hand.b"); err != nil {
		t.Fatalf("SelectGroup hand.b on c1: %v", err)
	}
	if err := pool.Put(c1); err != nil {
		t.Fatalf("Put c1: %v", err)
	}
	if r := groupSelWait(t, "hand.b waiter", wB); r.err != nil || r.c != c1 {
		t.Fatalf("hand.b waiter got %p err %v, want c1 %p handed over", r.c, r.err, c1)
	}
	// c2 has no group: the first waiter gets it
	if err := pool.Put(c2); err != nil {
		t.Fatalf("Put c2: %v", err)
	}
	if r := groupSelWait(t, "hand.a waiter", wA); r.err != nil || r.c != c2 {
		t.Fatalf("hand.a waiter got %p err %v, want c2 %p handed over", r.c, r.err, c2)
	}
	if n := pool.Stats().IdleConnections; n != 0 {
		t.Fatalf("%d idle connections, want 0: handed connections are never filed", n)
	}

	// a waiter whose ctx ends leaves the queue; the next returned connection is filed idle
	ctx, cancel := context.WithCancel(context.Background())
	wC := groupSelGet(ctx, pool, "hand.a")
	waitQueued(1)
	cancel()
	if r := groupSelWait(t, "cancelled waiter", wC); !errors.Is(r.err, context.Canceled) || r.c != nil {
		t.Fatalf("cancelled waiter: conn %p err %v, want context.Canceled", r.c, r.err)
	}
	if n := groupSelWaiters(pool); n != 0 {
		t.Fatalf("%d waiters queued after the cancel, want 0", n)
	}
	if err := pool.Put(c2); err != nil {
		t.Fatalf("Put c2 again: %v", err)
	}
	if err := pool.Put(c1); err != nil {
		t.Fatalf("Put c1 again: %v", err)
	}
	if st := pool.Stats(); st.IdleConnections != 2 || st.ActiveConnections != 2 {
		t.Fatalf("pool stats %+v, want 2 idle of 2", st)
	}
	if n := s.Accepted(); n != 2 {
		t.Fatalf("server accepted %d connections, want 2", n)
	}
}

// Round-1 finding R3: when the provider refuses another connection, a group command takes an
// idle connection of another group (one GROUP switches it) instead of failing.
func TestCliGroupSelCreateFailsFallsBack(t *testing.T) {
	st := cliFakeNewStore()
	cliQuirkFill(st, "fb.a", 1, 5)
	cliQuirkFill(st, "fb.b", 1, 5)
	s := newCliFakeServer(t, cliFakeOpts{Store: st, MaxConns: 1}) // the provider allows one connection
	cfg := cliBackend(s)
	cfg.MaxConns = 2
	cfg.AuthFailureBackoff = -1
	cfg.IdleExpire = -1
	pool := NewPool(cfg)
	t.Cleanup(func() { _ = pool.ClosePool() })

	if err := cliQuirkRun(t, "SelectGroup fb.a", func() error { _, err := pool.SelectGroup("fb.a"); return err }); err != nil {
		t.Fatalf("SelectGroup fb.a: %v", err)
	}
	var ovs []OverviewLine
	if err := cliQuirkRun(t, "XOver fb.b", func() error {
		var err error
		ovs, err = pool.XOver("fb.b", 1, 5, false)
		return err
	}); err != nil {
		t.Fatalf("XOver fb.b with the second connection refused: %v (no fallback to the idle connection)", err)
	}
	if len(ovs) != 5 {
		t.Fatalf("XOver fb.b: %d lines, want 5", len(ovs))
	}
	want := []string{"GROUP fb.a", "GROUP fb.b", "XOVER 1-5"}
	if got := groupSelLines(s, "GROUP", "XOVER"); !slices.Equal(got, want) {
		t.Fatalf("GROUP/XOVER lines %q, want %q", got, want)
	}
	if st := pool.Stats(); st.ActiveConnections != 1 || st.IdleConnections != 1 {
		t.Fatalf("pool stats %+v, want 1 connection, idle (the refused one freed its slot)", st)
	}
}

// Round-2 finding B: a queued waiter that takes a slot token and finds that Put handed it a
// connection in the meantime passes the token on, so another queued waiter still learns of the
// free slot. Driven by holding pool.mux: the waiter takes the token, then blocks on the lock
// while the test does what Put does (dequeue it, hand it a connection).
func TestCliGroupSelWaiterPassesSlotToken(t *testing.T) {
	pool := NewPool(&BackendConfig{Host: "127.0.0.1", Port: 1, MaxConns: 2, IdleExpire: -1})
	t.Cleanup(func() { _ = pool.ClosePool() })
	handed := NewConn(pool.Backend) // never connected: only passed around
	w := &poolWaiter{group: "tok.a", ch: make(chan *BackendConn, 1)}

	pool.mux.Lock()
	held := true // a failing WaitFor/Fatal must not leave pool.mux locked for ClosePool
	defer func() {
		if held {
			pool.mux.Unlock()
		}
	}()
	pool.waiters = []*poolWaiter{w}
	pool.activeConns = 1 // one slot free
	pool.signalSlotFree()
	got := make(chan *BackendConn, 1)
	go func() {
		c, err := pool.waitQueued(context.Background(), w, 0, time.Time{})
		if err != nil {
			t.Errorf("waitQueued: %v", err)
		}
		got <- c
	}()
	testkit.WaitFor(t, cliWait, "the waiter takes the slot token", func() bool { return len(pool.slotFree) == 0 })
	if !pool.removeWaiterLocked(w) { // as Put does
		t.Fatal("waiter not queued")
	}
	w.ch <- handed
	held = false
	pool.mux.Unlock()

	select {
	case c := <-got:
		if c != handed {
			t.Fatalf("waiter returned %p, want the handed connection %p", c, handed)
		}
	case <-time.After(cliWait):
		t.Fatalf("waiter still blocked after %v", cliWait)
	}
	if n := len(pool.slotFree); n != 1 {
		t.Fatalf("%d slot tokens after the waiter took a handed connection, want 1 (passed on)", n)
	}
	pool.mux.Lock()
	pool.activeConns = 0 // the fake slot: nothing to close
	pool.mux.Unlock()
}

// Round-2 finding C: the group preference of takeWaiterLocked passes the oldest waiter over at
// most maxWaiterBypass times; then it gets the next connection whatever its group.
func TestCliGroupSelWaiterBypassBounded(t *testing.T) {
	pool := NewPool(&BackendConfig{Host: "127.0.0.1", Port: 1, MaxConns: 1, IdleExpire: -1})
	t.Cleanup(func() { _ = pool.ClosePool() })
	newW := func(g string) *poolWaiter { return &poolWaiter{group: g, ch: make(chan *BackendConn, 1)} }
	oldest := newW("byp.b")
	pool.mux.Lock()
	defer pool.mux.Unlock()
	pool.waiters = []*poolWaiter{oldest}
	for i := 0; i < maxWaiterBypass; i++ {
		pool.waiters = append(pool.waiters, newW("byp.a")) // group A waiters keep queueing
		if w := pool.takeWaiterLocked("byp.a"); w == oldest || w.group != "byp.a" {
			t.Fatalf("return %d of a byp.a connection went to %q, want a byp.a waiter", i+1, w.group)
		}
	}
	pool.waiters = append(pool.waiters, newW("byp.a"))
	if w := pool.takeWaiterLocked("byp.a"); w != oldest {
		t.Fatalf("after %d bypasses the byp.a connection went to %q, want the oldest waiter (byp.b)", maxWaiterBypass, w.group)
	}
	// a waiter without a group is the oldest: the same bound applies
	pool.waiters = nil
	none := newW("")
	pool.waiters = []*poolWaiter{none}
	for i := 0; i < maxWaiterBypass; i++ {
		pool.waiters = append(pool.waiters, newW("byp.a"))
		pool.takeWaiterLocked("byp.a")
	}
	pool.waiters = append(pool.waiters, newW("byp.a"))
	if w := pool.takeWaiterLocked("byp.a"); w != none {
		t.Fatalf("after %d bypasses the connection went to %q, want the oldest waiter (no group)", maxWaiterBypass, w.group)
	}
}
