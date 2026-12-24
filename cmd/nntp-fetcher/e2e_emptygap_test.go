package main

// End-to-end test of fetcher-empty-gap: the real nntp-fetcher binary against one fake provider
// (kit fakeserver in Store mode, 127.0.0.1:0; its XHDR answers 423 for a range without
// articles, as INN does) whose group has the articles 1-5 and 2001-2010: 6-2000 is a gap of at
// least -max-batch (1000) numbers (an archive with numbering gaps, expired or cancelled
// ranges). Before the fix the range 1001-2000 was asked on every run and the progress stayed at
// 1000 for good. Now a range that the provider lists completely (every XHDR request answered up
// to its terminator or with a 423, nothing dropped) is passed; a listing that fails or drops a
// line keeps the progress. A date start whose range is not passed restores the cursor it
// replaced. Every case has its own scratch -data root in t.TempDir(). Hang guards only
// (routeE2EWait): no step asserts a duration.

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/proc"
)

const (
	gapE2EProvider = "e2e-gap"
	gapE2EGroup    = "alt.gap"
)

// gapE2EEnv is one case: its data root, run directory and fake provider.
type gapE2EEnv struct {
	bin, host, data, run string
	srv                  *fakeserver.Server
}

// gapE2EStart starts the fake provider with the articles nums of gapE2EGroup (dated date(n),
// nil: routeE2EArticle's dates) and the articles extra (with their Number), the store options so
// and the faults f, and seeds a fresh data root with it as the only enabled provider and the
// group as an active newsgroup.
func gapE2EStart(t *testing.T, bin, host string, nums []int, date func(n int) time.Time, so fakeserver.StoreOptions, f fakeserver.Faults, extra ...fakeserver.Article) *gapE2EEnv {
	t.Helper()
	tmp := t.TempDir()
	e := &gapE2EEnv{bin: bin, host: host, data: filepath.Join(tmp, "data-test-e2e-emptygap"), run: filepath.Join(tmp, "run")}
	for _, d := range []string{e.data, e.run} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	st := fakeserver.NewStore()
	st.AddGroup(gapE2EGroup, "empty gap e2e")
	for _, n := range nums {
		a := routeE2EArticle("g", gapE2EGroup, n)
		if date != nil {
			a = routeE2EArticleAt("g", gapE2EGroup, n, date(n))
		}
		a.Number = int64(n)
		st.AddArticle(gapE2EGroup, a)
	}
	for _, a := range extra {
		st.AddArticle(gapE2EGroup, a)
	}
	srv, err := fakeserver.Start(fakeserver.Options{Addr: "127.0.0.1:0", Store: st, StoreOpts: so, Faults: f, Deadline: routeE2EWait})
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
			Name: gapE2EProvider, Grp: "e2e", Host: "127.0.0.1", Port: srv.Port(), SSL: false, MaxConns: 2,
			Enabled: true, Priority: 1,
		}); err != nil {
			t.Fatalf("AddProvider: %v", err)
		}
		if err := db.InsertNewsgroup(&models.Newsgroup{Name: gapE2EGroup, Active: true, Status: "y", LowWater: 1}); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", gapE2EGroup, err)
		}
	})
	return e
}

// fetch runs the fetcher on gapE2EGroup with extra arguments and fails the test unless it exits 0.
func (e *gapE2EEnv) fetch(t *testing.T, extra ...string) string {
	t.Helper()
	args := append([]string{"-data", e.data, "-nntphostname", e.host, "-group", gapE2EGroup}, extra...)
	out, code := proc.Run(t, proc.RunOptions{Path: e.bin, Args: args, Dir: e.run, Timeout: routeE2EWait})
	if code != 0 {
		t.Fatalf("nntp-fetcher %s: exit %d, want 0\n%s", strings.Join(extra, " "), code, routeE2ETail(out, 60))
	}
	return out
}

// ranges returns the article ranges of the XHDR commands the provider got, in order.
func (e *gapE2EEnv) ranges() []string {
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
func (e *gapE2EEnv) progress(t *testing.T) int64 {
	t.Helper()
	return routeE2EProgress(t, e.data)[gapE2EProvider+"|"+gapE2EGroup]
}

// gapE2ENums is 1-5 and 2001-2010.
func gapE2ENums() []int {
	nums := []int{1, 2, 3, 4, 5}
	for n := 2001; n <= 2010; n++ {
		nums = append(nums, n)
	}
	return nums
}

func TestE2EFetchEmptyGap(t *testing.T) {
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
	const gapReq = "XHDR message-id 1001-2000"

	// -fetch-articles-per-group 0: the gap is passed in one run (423 to the first ask of
	// 1001-2000) and the articles behind it are fetched
	t.Run("until-caught-up", func(t *testing.T) {
		e := gapE2EStart(t, bin, host, gapE2ENums(), nil, fakeserver.StoreOptions{}, fakeserver.Faults{})
		out := e.fetch(t, "-max-batch", "1000", "-fetch-articles-per-group", "0")
		if got, want := e.ranges(), []string{"1-1000", "6-1000", "1001-2000", "2001-2010"}; !slices.Equal(got, want) {
			t.Errorf("XHDR ranges %v, want %v\noutput tail:\n%s", got, want, routeE2ETail(out, 40))
		}
		if got := e.progress(t); got != 2010 {
			t.Errorf("progress %d, want 2010\noutput tail:\n%s", got, routeE2ETail(out, 40))
		}
		if got, want := e.srv.Count("ARTICLE"), len(gapE2ENums()); got != want {
			t.Errorf("%d ARTICLE commands, want %d (1-5 and 2001-2010)", got, want)
		}
	})

	// one range per run (-fetch-articles-per-group unset): run after run the progress moves,
	// it does not stay at 1000
	t.Run("one-range-per-run", func(t *testing.T) {
		e := gapE2EStart(t, bin, host, gapE2ENums(), nil, fakeserver.StoreOptions{}, fakeserver.Faults{})
		var seq []int64
		for range 3 {
			e.fetch(t, "-max-batch", "1000")
			seq = append(seq, e.progress(t))
		}
		if want := []int64{1000, 2000, 2010}; !slices.Equal(seq, want) {
			t.Errorf("progress after each run %v, want %v", seq, want)
		}
		if got, want := e.srv.Count("ARTICLE"), len(gapE2ENums()); got != want {
			t.Errorf("%d ARTICLE commands, want %d", got, want)
		}
	})

	// a provider that answers an empty range with an empty 221 reply instead of 423
	t.Run("empty-221", func(t *testing.T) {
		f := fakeserver.Faults{OverrideLine: map[string][]string{gapReq: {"221 Header follows", "."}}}
		e := gapE2EStart(t, bin, host, gapE2ENums(), nil, fakeserver.StoreOptions{}, f)
		e.fetch(t, "-max-batch", "1000", "-fetch-articles-per-group", "0")
		if got := e.progress(t); got != 2010 {
			t.Errorf("progress %d, want 2010", got)
		}
	})

	// listings of the gap that do not show it empty keep the progress at 1000, run after run:
	// an error reply, and a complete reply with a line that was dropped (malformed)
	for _, c := range []struct {
		name  string
		reply []string
	}{
		{"listing-error", []string{"503 overview database trouble"}},
		{"dropped-line", []string{"221 Header follows", "abc <malformed@gap.invalid>", "."}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := fakeserver.Faults{OverrideLine: map[string][]string{gapReq: c.reply}}
			e := gapE2EStart(t, bin, host, gapE2ENums(), nil, fakeserver.StoreOptions{}, f)
			for i := range 2 {
				out := e.fetch(t, "-max-batch", "1000", "-fetch-articles-per-group", "0")
				if got := e.progress(t); got != 1000 {
					t.Fatalf("run %d: progress %d, want 1000 (the gap was not shown empty)\noutput tail:\n%s", i+1, got, routeE2ETail(out, 40))
				}
			}
			if got := e.srv.Count("ARTICLE"); got != 5 {
				t.Errorf("%d ARTICLE commands, want 5 (only 1-5)", got)
			}
		})
	}

	// A date start (-download-start-date) below the progress whose range is listed with
	// dropped lines only: the range is not passed, and the cursor the date start replaced (40)
	// is restored instead of staying at the temporary one below it for good.
	t.Run("date-start-not-passed-restores", func(t *testing.T) {
		const n = 40
		day0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		var broken atomic.Bool
		so := fakeserver.StoreOptions{HdrLines: func(conn int, group, field string, lines []string) []string {
			if !broken.Load() {
				return lines
			}
			out := make([]string, len(lines))
			for i, l := range lines {
				out[i] = "x" + l // no article number: dropped by the client
			}
			return out
		}}
		var nums []int
		for i := 1; i <= n; i++ {
			nums = append(nums, i)
		}
		e := gapE2EStart(t, bin, host, nums, func(i int) time.Time { return day0.AddDate(0, 0, i) }, so, fakeserver.Faults{})
		e.fetch(t, "-max-batch", "10", "-fetch-articles-per-group", "0")
		if got := e.progress(t); got != n {
			t.Fatalf("progress after the first run %d, want %d", got, n)
		}
		broken.Store(true)
		out := e.fetch(t, "-max-batch", "10", "-download-start-date", day0.AddDate(0, 0, 25).Format("2006-01-02"))
		routeE2EContains(t, out, "not passed")
		if got := e.progress(t); got != n {
			t.Errorf("progress after the date start %d, want %d (the cursor before it)\noutput tail:\n%s", got, n, routeE2ETail(out, 40))
		}
		if got := e.srv.Count("ARTICLE"); got != n {
			t.Errorf("%d ARTICLE commands, want %d", got, n)
		}
	})
}
