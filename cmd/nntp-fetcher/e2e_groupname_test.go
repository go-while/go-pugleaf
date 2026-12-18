package main

// issues.md #4: the fetcher's check of a group (pool.SelectGroup) took the counts of a 211 that
// named another group. With the progress at 10 and articles 1-100, "211 11 90 100 other.group"
// started the group at 90; a correct second GROUP let the listing pass and the progress reached
// 100 without 11-89 ever being asked. Now that 211 is an error: the progress stays at 10 and the
// next run against a provider that answers right starts at 11.

import (
	"os"
	"os/exec"
	"slices"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/proc"
)

func TestE2EFetchGroupNameMismatch(t *testing.T) {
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
	var nums []int
	for n := 1; n <= 100; n++ {
		nums = append(nums, n)
	}
	e := gapE2EStart(t, bin, host, nums, nil, fakeserver.StoreOptions{}, fakeserver.Faults{})
	// the same articles behind a provider whose first GROUP on a connection names another group
	bad := gapE2EStart(t, bin, host, nums, nil, fakeserver.StoreOptions{}, fakeserver.Faults{
		OverrideLine:  map[string][]string{"GROUP " + gapE2EGroup: {"211 11 90 100 other.group"}},
		OverrideTimes: map[string]int{"GROUP": 1},
	})
	usePort := func(port int) {
		routeE2EWithDB(t, e.data, func(db *database.Database) {
			ps, err := db.GetProviders()
			if err != nil {
				t.Fatalf("GetProviders: %v", err)
			}
			for _, p := range ps {
				if p.Name == gapE2EProvider {
					p.Port, p.MaxConns = port, 1 // one connection: the listing reuses the checked one
					if err := db.SetProvider(p); err != nil {
						t.Fatalf("SetProvider: %v", err)
					}
				}
			}
		})
	}

	usePort(e.srv.Port())
	e.fetch(t, "-max-batch", "100", "-fetch-articles-per-group", "10")
	if got := e.progress(t); got != 10 {
		t.Fatalf("progress after the first run %d, want 10", got)
	}
	usePort(bad.srv.Port())
	out := e.fetch(t, "-max-batch", "100", "-fetch-articles-per-group", "0")
	if got := e.progress(t); got != 10 {
		t.Errorf("progress after a 211 for another group %d, want 10\noutput tail:\n%s", got, routeE2ETail(out, 40))
	}
	if n := bad.srv.Count("ARTICLE"); n != 0 {
		t.Errorf("%d ARTICLE commands after a 211 for another group, want 0", n)
	}
	usePort(e.srv.Port())
	e.fetch(t, "-max-batch", "100", "-fetch-articles-per-group", "0")
	if got, want := e.ranges(), []string{"1-10", "11-100"}; !slices.Equal(got, want) {
		t.Errorf("XHDR ranges %v, want %v", got, want)
	}
	if got := e.progress(t); got != 100 {
		t.Errorf("progress after the retry %d, want 100", got)
	}
}
