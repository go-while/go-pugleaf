//go:build unix

package main

// End-to-end test of -fetch-articles-per-group and the per-provider lock (unix: flock): the
// real nntp-fetcher binary against one fake provider (kit fakeserver in Store mode) whose group
// has 40 articles, with -max-batch 10 (the smallest range) in place of 1000. The ranges a run
// fetched are the XHDR commands the provider got; the progress comes from the progress
// database. Every case has its own scratch -data root in t.TempDir(). Hang guards only
// (routeE2EWait): no step asserts a duration.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/proc"
)

const (
	pgE2EProvider = "e2e-pergroup"
	pgE2EGroup    = "alt.ranges"
	pgE2EArticles = 40
)

// pgE2EEnv is one case: its data root, run directory and fake provider.
type pgE2EEnv struct {
	bin, host, data, run string
	srv                  *fakeserver.Server
}

// pgE2EStart starts the fake provider with the store options so (hooks; zero value: none) and seeds a
// fresh data root with it as the only enabled provider and the active group pgE2EGroup (plus
// extraGroups, each with pgE2EArticles articles too).
func pgE2EStart(t *testing.T, bin, host string, so fakeserver.StoreOptions, extraGroups ...string) *pgE2EEnv {
	t.Helper()
	tmp := t.TempDir()
	e := &pgE2EEnv{bin: bin, host: host, data: filepath.Join(tmp, "data-test-e2e-pergroup"), run: filepath.Join(tmp, "run")}
	for _, d := range []string{e.data, e.run} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	st := fakeserver.NewStore()
	groups := append([]string{pgE2EGroup}, extraGroups...)
	for _, g := range groups {
		st.AddGroup(g, "per-group e2e")
		for i := 1; i <= pgE2EArticles; i++ {
			st.AddArticle(g, routeE2EArticle("p", g, i))
		}
	}
	srv, err := fakeserver.Start(fakeserver.Options{Addr: "127.0.0.1:0", Store: st, StoreOpts: so, Deadline: routeE2EWait})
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
			Name: pgE2EProvider, Grp: "e2e", Host: "127.0.0.1", Port: srv.Port(), SSL: false, MaxConns: 2,
			Enabled: true, Priority: 1,
		}); err != nil {
			t.Fatalf("AddProvider: %v", err)
		}
		for _, g := range groups {
			if err := db.InsertNewsgroup(&models.Newsgroup{Name: g, Active: true, Status: "y", LowWater: 1}); err != nil {
				t.Fatalf("InsertNewsgroup %s: %v", g, err)
			}
		}
	})
	return e
}

// args returns the fetcher arguments of a case: the scratch root, the host name, -max-batch 10.
func (e *pgE2EEnv) args(extra ...string) []string {
	return append([]string{"-data", e.data, "-nntphostname", e.host, "-max-batch", "10", "-group", pgE2EGroup}, extra...)
}

// fetch runs the fetcher and fails the test unless it exits with want.
func (e *pgE2EEnv) fetch(t *testing.T, want int, extra ...string) string {
	t.Helper()
	out, code := proc.Run(t, proc.RunOptions{Path: e.bin, Args: e.args(extra...), Dir: e.run, Timeout: routeE2EWait})
	if code != want {
		t.Fatalf("nntp-fetcher %s: exit %d, want %d\n%s", strings.Join(extra, " "), code, want, routeE2ETail(out, 60))
	}
	return out
}

// ranges returns the article ranges of the XHDR commands the provider got, in order.
func (e *pgE2EEnv) ranges() []string {
	var out []string
	for _, l := range e.srv.Lines() {
		f := strings.Fields(l)
		if len(f) >= 3 && strings.EqualFold(f[0], "XHDR") {
			out = append(out, f[2])
		}
	}
	return out
}

// progress returns the stored progress of the group.
func (e *pgE2EEnv) progress(t *testing.T) int64 {
	t.Helper()
	return routeE2EProgress(t, e.data)[pgE2EProvider+"|"+pgE2EGroup]
}

func TestE2EFetchArticlesPerGroup(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: builds and runs the fetcher binary")
	}
	if euid := os.Geteuid(); euid >= 0 && euid < 1000 {
		t.Skipf("skipping: OpenDatabase refuses euid %d (< 1000)", euid)
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("go tool not found: %v", err)
	}
	bin := proc.GoBuild(t, "", "github.com/go-while/go-pugleaf/cmd/nntp-fetcher", "-X main.appVersion=e2e-test")

	t.Run("negative-refused", func(t *testing.T) {
		e := pgE2EStart(t, bin, "example.org", fakeserver.StoreOptions{})
		out := e.fetch(t, 2, "-fetch-articles-per-group", "-1")
		routeE2EContains(t, out, "-fetch-articles-per-group -1: must be 0")
		if n := e.srv.Accepted(); n != 0 {
			t.Errorf("the refused run connected to the provider %d times", n)
		}
	})

	host, hostErr := routeE2EHostname()
	if hostErr != nil {
		t.Skipf("no usable -nntphostname (set PUGLEAF_E2E_HOST): %v", hostErr)
	}
	for _, c := range []struct {
		name   string
		extra  []string
		ranges []string
		last   int64
	}{
		{"unset-one-range", nil, []string{"1-10"}, 10},
		{"25-three-ranges", []string{"-fetch-articles-per-group", "25"}, []string{"1-10", "11-20", "21-25"}, 25},
		{"5-one-short-range", []string{"-fetch-articles-per-group", "5"}, []string{"1-5"}, 5},
		{"0-until-caught-up", []string{"-fetch-articles-per-group", "0"}, []string{"1-10", "11-20", "21-30", "31-40"}, 40},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := pgE2EStart(t, bin, host, fakeserver.StoreOptions{})
			out := e.fetch(t, 0, c.extra...)
			if got := e.ranges(); !slices.Equal(got, c.ranges) {
				t.Errorf("XHDR ranges %v, want %v\noutput tail:\n%s", got, c.ranges, routeE2ETail(out, 40))
			}
			if got := e.progress(t); got != c.last {
				t.Errorf("progress %d, want %d", got, c.last)
			}
			if got, want := e.srv.Count("ARTICLE"), int(c.last); got != want {
				t.Errorf("%d ARTICLE commands, want %d", got, want)
			}
		})
	}

	// the per-provider lock (held here as a running fetcher would hold it): a -reset-progress
	// of that provider is refused (exit 1), a fetch run skips its pass; once released both work
	t.Run("provider-lock", func(t *testing.T) {
		e := pgE2EStart(t, bin, host, fakeserver.StoreOptions{})
		release, err := lockProvider(e.data, pgE2EProvider)
		if err != nil {
			t.Fatalf("lockProvider: %v", err)
		}
		out := e.fetch(t, 1, "-reset-progress", "5")
		routeE2EContains(t, out, "-reset-progress refused: provider '"+pgE2EProvider+"'", errProviderBusy.Error())
		routeE2ELacks(t, out, "Download progress reset completed")
		out = e.fetch(t, 0)
		routeE2EContains(t, out, "[FETCHER-ROUTE]: provider '"+pgE2EProvider+"': pass skipped (1 groups)")
		if got := e.ranges(); len(got) != 0 {
			t.Errorf("the skipped pass listed %v", got)
		}
		if p, ok := routeE2EProgress(t, e.data)[pgE2EProvider+"|"+pgE2EGroup]; ok {
			t.Errorf("progress %d written while another process held the provider lock", p)
		}
		release()
		e.fetch(t, 0, "-reset-progress", "5")
		if got := e.progress(t); got != 5 {
			t.Errorf("progress after the reset %d, want 5", got)
		}
		e.fetch(t, 0)
		if got, want := e.ranges(), []string{"6-15"}; !slices.Equal(got, want) {
			t.Errorf("XHDR ranges after the reset %v, want %v", got, want)
		}
	})

	// the next run continues where the budget stopped the last one
	t.Run("next-run-continues", func(t *testing.T) {
		e := pgE2EStart(t, bin, host, fakeserver.StoreOptions{})
		e.fetch(t, 0, "-fetch-articles-per-group", "15")
		e.fetch(t, 0, "-fetch-articles-per-group", "15")
		if got, want := e.ranges(), []string{"1-10", "11-15", "16-25", "26-30"}; !slices.Equal(got, want) {
			t.Errorf("XHDR ranges %v, want %v", got, want)
		}
		if got := e.progress(t); got != 30 {
			t.Errorf("progress %d, want 30", got)
		}
	})

	// SIGTERM while the second range is listed: the run ends after that range, no third one
	// starts, and the progress stands at the end of a committed range
	t.Run("shutdown-after-current-range", func(t *testing.T) {
		var (
			once    sync.Once
			started = make(chan *os.Process, 1)
			signals = make(chan error, 1) // the result of the one SIGTERM
		)
		hook := func(conn int, group, field string, lines []string) []string {
			if len(lines) > 0 && strings.HasPrefix(lines[0], "11 ") {
				once.Do(func() {
					select {
					case p := <-started:
						signals <- p.Signal(syscall.SIGTERM)
					case <-time.After(routeE2EWait):
						signals <- fmt.Errorf("the fetcher process was not handed over within %v", routeE2EWait)
					}
				})
			}
			return lines
		}
		e := pgE2EStart(t, bin, host, fakeserver.StoreOptions{HdrLines: hook})
		ctx, cancel := context.WithTimeout(context.Background(), routeE2EWait)
		defer cancel()
		cmd := exec.CommandContext(ctx, e.bin, e.args("-fetch-articles-per-group", "0")...)
		cmd.Dir = e.run
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatalf("start the fetcher: %v", err)
		}
		started <- cmd.Process
		werr := cmd.Wait()
		if ctx.Err() != nil {
			t.Fatalf("the fetcher did not end within %v after SIGTERM\n%s", routeE2EWait, routeE2ETail(out.String(), 60))
		}
		select {
		case err := <-signals:
			if err != nil {
				t.Fatalf("SIGTERM: %v", err)
			}
		case <-time.After(routeE2EWait):
			t.Fatalf("the second range was never listed (no SIGTERM sent)\n%s", routeE2ETail(out.String(), 60))
		}
		t.Logf("fetcher exit after SIGTERM: %v", werr)
		routeE2EContains(t, out.String(), "sigChan received shutdown signal")
		// The follow-up ranges run as a pipeline: 21-30 may be listed ahead while 11-20 is
		// handled (whether its XHDR goes out before the fetcher has seen the signal is a race),
		// but no range after the shutdown is downloaded.
		got := e.ranges()
		if len(got) < 2 || len(got) > 3 || got[0] != "1-10" || got[1] != "11-20" || (len(got) == 3 && got[2] != "21-30") {
			t.Errorf("XHDR ranges %v, want [1-10 11-20] or [1-10 11-20 21-30] (no range after the shutdown)\n%s", got, routeE2ETail(out.String(), 40))
		}
		for _, id := range routeE2EArticleIDs(e.srv.Lines()) {
			for i := 21; i <= pgE2EArticles; i++ {
				if id == routeE2EArticle("p", pgE2EGroup, i).MessageID {
					t.Errorf("ARTICLE %s fetched: a range after the shutdown was downloaded", id)
				}
			}
		}
		if p := e.progress(t); p != 10 && p != 20 {
			t.Errorf("progress %d, want 10 or 20 (the end of a committed range)", p)
		}
	})
}

// With -fetch-articles-per-group 0 a download worker stays on its group: one worker
// (-download-max-par 1) fetches every range of one group before it starts the other, instead of
// handing the next range to the back of the queue behind the other groups.
func TestE2EFetchStaysOnGroup(t *testing.T) {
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
	const second = pgE2EGroup + ".two"
	// The base (follow-ups to the tail of the queue) only passes if the second group reaches
	// the queue after every range of the first; to make that practically impossible the first
	// XHDR is held until the check workers sent GROUP for both groups (the newsgroup list cache
	// below keeps LIST, which would also call GroupNumbers, out of the run). This does not prove
	// the second group is queued yet: TestDownloadWorkerStaysOnGroup covers the worker loop
	// with both groups queued, deterministically. Hang guard only.
	var (
		mu       sync.Mutex
		selected = map[string]bool{}
		both     = make(chan struct{})
		held     bool
	)
	nums := func(conn int, g fakeserver.Group) fakeserver.Group {
		mu.Lock()
		selected[g.Name] = true
		if len(selected) == 2 {
			select {
			case <-both:
			default:
				close(both)
			}
		}
		mu.Unlock()
		return g
	}
	hold := func(conn int, group, field string, lines []string) []string {
		mu.Lock()
		first := !held
		held = true
		mu.Unlock()
		if first {
			select {
			case <-both:
			case <-time.After(routeE2EWait):
			}
		}
		return lines
	}
	e := pgE2EStart(t, bin, host, fakeserver.StoreOptions{GroupNumbers: nums, HdrLines: hold}, second)
	cache := filepath.Join(e.data, "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", cache, err)
	}
	if err := os.WriteFile(filepath.Join(cache, "127.0.0.1.list"), []byte(pgE2EGroup+"\n"+second+"\n"), 0o644); err != nil {
		t.Fatalf("write the newsgroup list cache: %v", err)
	}
	out := e.fetch(t, 0, "-group", pgE2EGroup+"*", "-fetch-articles-per-group", "0", "-download-max-par", "1")

	// the groups of the download log lines, in order
	var seq []string
	for _, l := range strings.Split(out, "\n") {
		const mark = "Downloading articles for newsgroup: '"
		i := strings.Index(l, mark)
		if i < 0 {
			continue
		}
		rest := l[i+len(mark):]
		if j := strings.IndexByte(rest, '\''); j > 0 {
			seq = append(seq, rest[:j])
		}
	}
	switches := 0
	for i := 1; i < len(seq); i++ {
		if seq[i] != seq[i-1] {
			switches++
		}
	}
	perGroup := map[string]int{}
	for _, g := range seq {
		perGroup[g]++
	}
	for _, g := range []string{pgE2EGroup, second} {
		if want := pgE2EArticles / 10; perGroup[g] != want { // -max-batch 10
			t.Errorf("%d download ranges of %s, want %d", perGroup[g], g, want)
		}
	}
	if len(seq) < 2 || switches > 1 {
		t.Errorf("download ranges by group %v: want each group's ranges back to back (at most one switch, got %d)\noutput tail:\n%s", seq, switches, routeE2ETail(out, 60))
	}
	got := routeE2EProgress(t, e.data)
	for _, g := range []string{pgE2EGroup, second} {
		if p := got[pgE2EProvider+"|"+g]; p != pgE2EArticles {
			t.Errorf("progress of %s = %d, want %d", g, p, pgE2EArticles)
		}
	}
}
