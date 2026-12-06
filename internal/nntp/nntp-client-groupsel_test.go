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
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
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
// Last of its GROUP, LISTGROUP and a MODE READER switch. A 423 keeps the selection.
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
	step("XOVER after the 423", func() error { return xover(g, 16, 20) }, nil, 1)
	step("XHDR, same group", func() error { _, err := c.XHdr(g, "Subject", 1, 5); return err }, nil, 1)
	step("XOVER, other group", func() error { return xover("other.group", 1, 5) }, nil, 2)
	step("XOVER, back to the first group", func() error { return xover(g, 1, 5) }, nil, 3)
	step("GROUP of a missing group (411)", func() error {
		_, code, err := c.SelectGroup("no.such.group")
		if code != 411 {
			return fmt.Errorf("GROUP no.such.group: code %d err %v, want 411", code, err)
		}
		return nil
	}, nil, 4)
	if c.selected != nil {
		t.Fatalf("selected group %+v after a 411, want none", c.selected)
	}
	step("XOVER after the 411", func() error { return xover(g, 1, 5) }, nil, 5)

	// articles 21-25 arrive: a range above the Last of the last GROUP (20) selects again
	cliQuirkFillMore(st, g, 21, 25)
	step("XOVER above Last", func() error { return xover(g, 21, 25) }, nil, 6)
	step("XOVER within the new Last", func() error { return xover(g, 22, 25) }, nil, 6)

	step("LISTGROUP", func() error { _, err := c.ListGroup(g, 0, 0); return err }, nil, 6)
	step("XOVER after LISTGROUP", func() error { return xover(g, 1, 5) }, nil, 7)

	c.ModeReader = false // the next SwitchToModeReader sends MODE READER again
	if err := cliQuirkRun(t, "MODE READER", c.SwitchToModeReader); err != nil {
		t.Fatalf("SwitchToModeReader: %v", err)
	}
	step("XOVER after MODE READER", func() error { return xover(g, 1, 5) }, nil, 8)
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

// A HeldConn keeps its connection between commands: its XOVER windows on one group select the
// group once although another caller works on another group over the same pool in between.
// After an error that closed the held connection the next window takes a new connection and
// selects again. Release returns the connection to the pool.
func TestCliGroupSelHeldConn(t *testing.T) {
	st := cliFakeNewStore()
	cliQuirkFill(st, "held.group", 1, 40)
	cliQuirkFill(st, "busy.group", 1, 40)
	s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{
		OverrideLine: map[string][]string{"XOVER 31-35": {"503 overview temporarily unavailable"}},
	})
	cfg := cliBackend(s)
	cfg.MaxConns = 2
	cfg.AuthFailureBackoff = -1
	pool := NewPool(cfg)
	t.Cleanup(func() { _ = pool.ClosePool() })

	h := pool.Hold()
	held := func(from, to int64) error {
		t.Helper()
		return cliQuirkRun(t, fmt.Sprintf("held XOver %d-%d", from, to), func() error {
			_, err := h.XOver("held.group", from, to, false)
			return err
		})
	}
	busy := func(from, to int64) {
		t.Helper()
		if err := cliQuirkRun(t, "busy XOver", func() error { _, err := pool.XOver("busy.group", from, to, false); return err }); err != nil {
			t.Fatalf("pool.XOver busy.group: %v", err)
		}
	}
	for i, r := range [][2]int64{{1, 5}, {6, 10}, {11, 15}, {16, 20}} {
		if err := held(r[0], r[1]); err != nil {
			t.Fatalf("held window %d: %v", i, err)
		}
		busy(r[0], r[1])
	}
	sel := func(g string) int {
		n := 0
		for _, l := range cliQuirkCmdLines(s, "GROUP") {
			if l == "GROUP "+g {
				n++
			}
		}
		return n
	}
	if n := sel("held.group"); n != 1 {
		t.Fatalf("GROUP held.group sent %d times for 4 held windows, want 1", n)
	}
	if n := sel("busy.group"); n != 1 {
		t.Fatalf("GROUP busy.group sent %d times, want 1 (the other connection)", n)
	}
	if err := held(31, 35); err == nil {
		t.Fatal("held window 31-35: no error, want the 503")
	}
	if err := held(36, 40); err != nil {
		t.Fatalf("held window after the 503: %v", err)
	}
	if n := sel("held.group"); n != 2 {
		t.Fatalf("GROUP held.group sent %d times after the reconnect, want 2", n)
	}
	h.Release()
	cliSessWaitStats(t, pool, "every connection idle after Release", func(ps PoolStats) bool {
		return ps.ActiveConnections > 0 && ps.IdleConnections == ps.ActiveConnections
	})
}

// A held connection whose reply had stray lines after it (a block after a 423, a line after
// the XOVER terminator) is closed as Put would close it: the next held window takes a fresh
// connection, selects the group there and reads its own reply. Before, the held connection
// was reused and the next window read the leftover lines as its reply.
func TestCliGroupSelHeldConnStrayLines(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lines    []string
		from, to int64
		want     error
	}{
		{"block after a 423", []string{"423 no articles in that range", "stray line", "."}, 10, 20, ErrNoArticlesInRange},
		{"line after the terminator", []string{"224 overview follows",
			"1\tsubject 1\tstray@test.invalid\tMon, 02 Jan 2006 15:04:05 +0000\t<1.stray.reply@fakeserver.invalid>\t\t100\t5",
			".", "stray line"}, 1, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// only the first window's exact line is faulted (a fault per command would hit the
			// fresh connection's first XOVER as well)
			st := cliFakeNewStore()
			cliQuirkFill(st, strayGroup, 1, 3)
			s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{
				OverrideLine: map[string][]string{fmt.Sprintf("XOVER %d-%d", tc.from, tc.to): tc.lines},
			})
			pool := strayPool(t, s)
			h := pool.Hold()
			defer h.Release()
			err := cliQuirkRun(t, "held XOver with the stray lines", func() error {
				_, err := h.XOver(strayGroup, tc.from, tc.to, false)
				return err
			})
			if (tc.want == nil && err != nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("held XOver with the stray lines: err %v, want %v", err, tc.want)
			}
			var ovs []OverviewLine
			if err := cliQuirkRun(t, "held XOver after the stray lines", func() error {
				var err error
				ovs, err = h.XOver(strayGroup, 1, 3, false)
				return err
			}); err != nil {
				t.Fatalf("held XOver after the stray lines: %v (the connection read the leftover lines)", err)
			}
			if got := cliQuirkNums(ovs); !slices.Equal(got, []int64{1, 2, 3}) {
				t.Fatalf("held XOver after the stray lines: articles %v, want [1 2 3]", got)
			}
			strayWantNewConn(t, pool, 2)
			if got := len(cliQuirkCmdLines(s, "GROUP")); got != 2 {
				t.Fatalf("%d GROUP commands, want 2 (one per connection)", got)
			}
		})
	}
}

// Release twice is harmless (the second does nothing), and a HeldConn whose pool was closed
// while it held a connection closes that connection on Release and refuses further commands.
func TestCliGroupSelHeldConnRelease(t *testing.T) {
	st := cliFakeNewStore()
	cliQuirkFill(st, "rel.group", 1, 5)
	s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{})
	pool := cliQuirkPool(t, s)
	held := func(h *HeldConn) error {
		t.Helper()
		return cliQuirkRun(t, "held XOver", func() error { _, err := h.XOver("rel.group", 1, 5, false); return err })
	}

	h := pool.Hold()
	h.Release() // nothing held yet
	if err := held(h); err != nil {
		t.Fatalf("held XOver: %v", err)
	}
	h.Release()
	h.Release()
	cliSessWaitStats(t, pool, "one idle connection after a double Release", func(ps PoolStats) bool {
		return ps.ActiveConnections == 1 && ps.IdleConnections == 1
	})

	// the pool is closed while h2 holds a connection
	h2 := pool.Hold()
	if err := held(h2); err != nil {
		t.Fatalf("held XOver before the close: %v", err)
	}
	if err := cliQuirkRun(t, "ClosePool", pool.ClosePool); err != nil {
		t.Fatalf("ClosePool: %v", err)
	}
	h2.Release()
	h2.Release()
	cliSessWaitStats(t, pool, "no connection left after Release on the closed pool", func(ps PoolStats) bool {
		return ps.ActiveConnections == 0
	})
	if err := held(h2); err == nil {
		t.Fatal("held XOver on the closed pool: no error")
	}
	if err := held(h); err == nil {
		t.Fatal("held XOver of a released HeldConn on the closed pool: no error")
	}
}

// A 211 that names another group than the one asked for returns its counts as before, but the
// selection is not remembered: the next XOVER sends GROUP again. A 211 without the group name
// is an error as before and is not remembered either.
func TestCliGroupSelReplyNamesOtherGroup(t *testing.T) {
	t.Run("other group", func(t *testing.T) {
		s := newCliFakeServer(t, cliFakeOpts{Script: []cliFakeStep{
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 other.group"}},
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 other.group"}},
			{Expect: "XOVER 1-3", Reply: []string{"423 no articles in that range"}},
			{Expect: "GROUP asked.group", Reply: []string{"211 3 1 3 asked.group"}},
			{Expect: "XOVER 1-3", Reply: []string{"423 no articles in that range"}},
			{Expect: "XOVER 1-3", Reply: []string{"423 no articles in that range"}},
		}})
		c, err := cliDial(t, s, nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		var gi *GroupInfo
		if err := cliQuirkRun(t, "SelectGroup", func() error { var err error; gi, _, err = c.SelectGroup("asked.group"); return err }); err != nil {
			t.Fatalf("SelectGroup: %v", err)
		}
		if gi.Name != "asked.group" || gi.Count != 3 || gi.First != 1 || gi.Last != 3 {
			t.Fatalf("SelectGroup: %+v, want the counts 3 1-3 under the asked name", gi)
		}
		if c.selected != nil {
			t.Fatalf("selected %+v after a 211 naming another group, want none", c.selected)
		}
		xover := func() {
			t.Helper()
			if err := cliQuirkRun(t, "XOver", func() error { _, err := c.XOver("asked.group", 1, 3, false); return err }); !errors.Is(err, ErrNoArticlesInRange) {
				t.Fatalf("XOver: err %v, want ErrNoArticlesInRange", err)
			}
		}
		xover() // GROUP again (other.group again: not remembered), XOVER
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
