package main

// End-to-end test of plan fetcher-fewer-group: the real nntp-fetcher binary against one fake
// provider (kit fakeserver in Store mode, 127.0.0.1:0) never sends a redundant GROUP: a
// connection selects a group again only after it selected another group in between. A
// provider's nnrpd log showed the same group selected several times a second; the fetcher's
// XHDR stream had sent GROUP before every window of 1000 numbers and the start-by-date search
// before every XOVER window. The GROUP sequence of every connection comes from the store's
// GroupNumbers hook; GROUP, LISTGROUP and LIST ACTIVE call it, so the fetcher's newsgroup list
// cache (<data>/cache/<host>.list) is written beforehand and it sends no LIST, and the test
// checks that the hook saw exactly the GROUP and LISTGROUP lines. Every case has its own scratch -data root
// in t.TempDir(). Hang guards only (routeE2EWait): no step asserts a duration.

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/proc"
)

const gsE2EProvider = "e2e-groupsel"

// gsE2EGroup is one group of the fake provider: n articles dated date(i).
type gsE2EGroup struct {
	name string
	n    int
	date func(i int) time.Time // nil: routeE2EArticle's dates
}

// gsE2EEnv is one case: data root, run directory, the provider and its GROUP counts.
type gsE2EEnv struct {
	bin, host, data, run string
	srv                  *fakeserver.Server

	mu      sync.Mutex
	perConn map[int][]string // connection → the groups it selected, in order
}

// gsE2EStart starts the provider with groups (MaxConns maxConns) and seeds a fresh data root
// with it as the only enabled provider and the groups as active newsgroups.
func gsE2EStart(t *testing.T, bin, host string, maxConns int, groups ...gsE2EGroup) *gsE2EEnv {
	t.Helper()
	tmp := t.TempDir()
	e := &gsE2EEnv{bin: bin, host: host, data: filepath.Join(tmp, "data-test-e2e-groupsel"), run: filepath.Join(tmp, "run"),
		perConn: make(map[int][]string)}
	for _, d := range []string{e.data, e.run} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	st := fakeserver.NewStore()
	for _, g := range groups {
		st.AddGroup(g.name, "groupsel e2e")
		for i := 1; i <= g.n; i++ {
			if g.date != nil {
				st.AddArticle(g.name, routeE2EArticleAt("s", g.name, i, g.date(i)))
			} else {
				st.AddArticle(g.name, routeE2EArticle("s", g.name, i))
			}
		}
	}
	nums := func(conn int, g fakeserver.Group) fakeserver.Group {
		e.mu.Lock()
		e.perConn[conn] = append(e.perConn[conn], g.Name)
		e.mu.Unlock()
		return g
	}
	srv, err := fakeserver.Start(fakeserver.Options{Addr: "127.0.0.1:0", Store: st, StoreOpts: fakeserver.StoreOptions{GroupNumbers: nums}, Deadline: routeE2EWait})
	if err != nil {
		t.Skipf("fake provider: %v", err)
	}
	t.Cleanup(srv.Close)
	e.srv = srv
	routeE2EWithDB(t, e.data, func(db *database.Database) {
		existing, err := db.GetProviders()
		if err != nil {
			t.Fatalf("GetProviders: %v", err)
		}
		for _, p := range existing {
			if p.Enabled {
				p.Enabled = false
				if err := db.SetProvider(p); err != nil {
					t.Fatalf("disable provider %s: %v", p.Name, err)
				}
			}
		}
		if err := db.AddProvider(&models.Provider{
			Name: gsE2EProvider, Grp: "e2e", Host: "127.0.0.1", Port: srv.Port(), SSL: false, MaxConns: maxConns,
			Enabled: true, Priority: 1,
		}); err != nil {
			t.Fatalf("AddProvider: %v", err)
		}
		for _, g := range groups {
			if err := db.InsertNewsgroup(&models.Newsgroup{Name: g.name, Active: true, Status: "y", LowWater: 1}); err != nil {
				t.Fatalf("InsertNewsgroup %s: %v", g.name, err)
			}
		}
	})
	// the newsgroup list cache of FileCachedListNewsgroups (one name per line, fresh): no LIST,
	// whose LIST ACTIVE would call the GroupNumbers hook for every group
	var names []string
	for _, g := range groups {
		names = append(names, g.name)
	}
	cache := filepath.Join(e.data, "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", cache, err)
	}
	if err := os.WriteFile(filepath.Join(cache, "127.0.0.1.list"), []byte(strings.Join(names, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write the newsgroup list cache: %v", err)
	}
	return e
}

// fetch runs the fetcher with the scratch root, the host name and extra; it must exit 0.
func (e *gsE2EEnv) fetch(t *testing.T, extra ...string) string {
	t.Helper()
	args := append([]string{"-data", e.data, "-nntphostname", e.host}, extra...)
	out, code := proc.Run(t, proc.RunOptions{Path: e.bin, Args: args, Dir: e.run, Timeout: routeE2EWait})
	if code != 0 {
		t.Fatalf("nntp-fetcher %s: exit %d, want 0\n%s", strings.Join(extra, " "), code, routeE2ETail(out, 60))
	}
	return out
}

// selects returns the GROUP count of every group (all connections) and fails the test for a
// connection that selected a group twice in a row (a redundant GROUP).
func (e *gsE2EEnv) selects(t *testing.T) map[string]int {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	total, hook := make(map[string]int), 0
	for conn, seq := range e.perConn {
		for i, g := range seq {
			hook++
			total[g]++
			if i > 0 && seq[i-1] == g {
				t.Errorf("connection %d selected %s twice in a row (its GROUP sequence: %v)", conn, g, seq)
			}
		}
	}
	if lines := e.srv.Count("GROUP") + e.srv.Count("LISTGROUP"); lines != hook {
		t.Fatalf("%d GROUP/LISTGROUP lines but %d group-number reports: the per-connection sequence is off", lines, hook)
	}
	t.Logf("GROUP sequence per connection: %v (%d connections)", e.perConn, e.srv.Accepted())
	return total
}

// xhdr returns the XHDR command lines the provider got, in order.
func (e *gsE2EEnv) xhdr() []string {
	var out []string
	for _, l := range e.srv.Lines() {
		if f := strings.Fields(l); len(f) > 0 && strings.EqualFold(f[0], "XHDR") {
			out = append(out, l)
		}
	}
	return out
}

func TestE2EFetchOneGroupPerConnection(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: builds and runs the fetcher binary")
	}
	if euid := os.Geteuid(); euid >= 0 && euid < 1000 {
		t.Skipf("skipping: OpenDatabase refuses euid %d (< 1000)", euid)
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("go tool not found: %v", err)
	}
	host, hostErr := routeE2EHostname()
	if hostErr != nil {
		t.Skipf("no usable -nntphostname (set PUGLEAF_E2E_HOST): %v", hostErr)
	}
	bin := proc.GoBuild(t, "", "github.com/go-while/go-pugleaf/cmd/nntp-fetcher", "-X main.appVersion=e2e-test")

	// The shape of the provider's trace: one range of 2269 numbers (-max-batch 15000,
	// -fetch-articles-per-group 0) listed in XHDR windows of 1000, then the ARTICLEs; and two
	// empty groups whose check finds nothing to fetch.
	// Before the fix every XHDR window sent its own GROUP (4 GROUP alt.fan.pst, 3 of them in a
	// row on the XHDR connection). The pool hands the XHDR stream the idle connection the check
	// selected the group on, so every group is selected exactly once.
	t.Run("ranges", func(t *testing.T) {
		e := gsE2EStart(t, bin, host, 3,
			gsE2EGroup{name: "alt.fan.pst", n: 2269},
			gsE2EGroup{name: "alt.fan.pst.d"},
			gsE2EGroup{name: "alt.fan.porkins"},
		)
		out := e.fetch(t, "-max-batch", "15000", "-fetch-articles-per-group", "0", "-group", "alt.fan.pst,alt.fan.pst.d,alt.fan.porkins")
		want := []string{"XHDR message-id 1-1000", "XHDR message-id 1001-2000", "XHDR message-id 2001-2269"}
		if got := e.xhdr(); !slices.Equal(got, want) {
			t.Errorf("XHDR lines %q, want %q\noutput tail:\n%s", got, want, routeE2ETail(out, 40))
		}
		if got := e.srv.Count("ARTICLE"); got != 2269 {
			t.Errorf("%d ARTICLE commands, want 2269", got)
		}
		sel := e.selects(t)
		// the check selects it; the XHDR stream gets that connection back from the pool
		if n := sel["alt.fan.pst"]; n != 1 {
			t.Errorf("GROUP alt.fan.pst sent %d times, want exactly 1 (the check; the XHDR stream reuses its connection)", n)
		}
		for _, g := range []string{"alt.fan.pst.d", "alt.fan.porkins"} {
			if n := sel[g]; n != 1 {
				t.Errorf("GROUP %s sent %d times, want exactly 1 (an empty group: the check only)", g, n)
			}
		}
		if got := routeE2EProgress(t, e.data)[gsE2EProvider+"|alt.fan.pst"]; got != 2269 {
			t.Errorf("progress of alt.fan.pst %d, want 2269", got)
		}
	})

	// A date start (-download-start-date): the start-by-date search lists the Dates in several
	// XHDR windows of 1000, then the range is listed and fetched. Before the fix every XOVER
	// window of the earlier search sent its own GROUP.
	t.Run("date-start", func(t *testing.T) {
		const n = 2300 // one article per hour
		day0 := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
		e := gsE2EStart(t, bin, host, 3, gsE2EGroup{name: "alt.dated", n: n, date: func(i int) time.Time { return day0.Add(time.Duration(i) * time.Hour) }})
		start := day0.Add(2200 * time.Hour) // the start date is the day of article 2200
		out := e.fetch(t, "-max-batch", "15000", "-download-start-date", start.Format("2006-01-02"), "-group", "alt.dated")
		var windows int
		for _, l := range e.xhdr() {
			if f := strings.Fields(l); len(f) >= 2 && strings.EqualFold(f[1], "Date") {
				windows++
			}
		}
		if windows < 3 {
			t.Fatalf("%d XHDR Date windows, want several (the test needs a multi-window search)\noutput tail:\n%s", windows, routeE2ETail(out, 40))
		}
		sel := e.selects(t)
		if got := sel["alt.dated"]; got != 1 {
			t.Errorf("GROUP alt.dated sent %d times for %d XHDR Date windows and the XHDR range, want exactly 1 (the check; search and XHDR reuse its connection)", got, windows)
		}
		if got := routeE2EProgress(t, e.data)[gsE2EProvider+"|alt.dated"]; got != n {
			t.Errorf("progress of alt.dated %d, want %d", got, n)
		}
		if got := e.srv.Count("ARTICLE"); got < n-2200+1 {
			t.Errorf("%d ARTICLE commands, want at least %d (from the start date on)", got, n-2200+1)
		}
		t.Logf("%d XHDR Date windows, %d GROUP, %d ARTICLE", windows, sel["alt.dated"], e.srv.Count("ARTICLE"))
	})

	// Five groups downloaded in parallel (-download-max-par 4) over three connections, two
	// ranges each: a connection may switch groups (more groups than connections), but never
	// selects the group it has selected already (selects checks that per connection).
	t.Run("parallel-groups", func(t *testing.T) {
		groups := []gsE2EGroup{{name: "par.a", n: 150}, {name: "par.b", n: 150}, {name: "par.c", n: 150}, {name: "par.d", n: 150}, {name: "par.e", n: 150}}
		e := gsE2EStart(t, bin, host, 3, groups...)
		e.fetch(t, "-max-batch", "100", "-fetch-articles-per-group", "0", "-download-max-par", "4", "-group", "par.*")
		sel := e.selects(t)
		prog := routeE2EProgress(t, e.data)
		for _, g := range groups {
			if sel[g.name] < 1 {
				t.Errorf("GROUP %s never sent", g.name)
			}
			if got := prog[gsE2EProvider+"|"+g.name]; got != int64(g.n) {
				t.Errorf("progress of %s %d, want %d", g.name, got, g.n)
			}
		}
		if got := e.srv.Count("ARTICLE"); got != 5*150 {
			t.Errorf("%d ARTICLE commands, want %d", got, 5*150)
		}
		t.Logf("GROUP per group: %v", sel)
	})
}
