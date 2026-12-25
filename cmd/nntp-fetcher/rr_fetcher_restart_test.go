package main

// End-to-end tests with the real nntp-fetcher binary against the kit's fake provider, on the
// harness of e2e_emptygap_test.go: a provider that numbers a group below our position, and a
// first range that stops after it stored some articles. Hang guards only (routeE2EWait).

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/proc"
)

func TestRRFetcherGroupRestart(t *testing.T) {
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

	// Our position (40) is above the provider's last article (12), as after the provider
	// renumbered the group: the run says so and names the command that starts the group
	// again, and that command does.
	for _, c := range []struct {
		name    string
		first   int
		restart []string
	}{
		{"renumbered-from-1", 1, []string{"-download-start-date", "1970-01-01"}},
		{"renumbered-from-5", 5, []string{"-reset-progress", "4"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var nums []int
			for n := c.first; n <= 12; n++ {
				nums = append(nums, n)
			}
			e := gapE2EStart(t, bin, host, nums, nil, fakeserver.StoreOptions{}, fakeserver.Faults{})
			e.fetch(t, "-reset-progress", "40")
			out := e.fetch(t)
			routeE2EContains(t, out,
				fmt.Sprintf("WARNING ng '%s': position 40 on provider '%s' is above its last article (range %d-12)", gapE2EGroup, gapE2EProvider, c.first),
				"./pugleaf-fetcher -data '"+e.data+"' -group '"+gapE2EGroup+"' -provider '"+gapE2EProvider+"' "+strings.Join(c.restart, " "))
			if n := e.srv.Count("ARTICLE"); n != 0 {
				t.Errorf("%d ARTICLE commands with the position above the last article, want 0", n)
			}
			e.fetch(t, append([]string{"-provider", gapE2EProvider}, c.restart...)...)
			e.fetch(t)
			if got := e.progress(t); got != 12 {
				t.Errorf("progress after the restart %d, want 12", got)
			}
			if got, want := e.srv.Count("ARTICLE"), len(nums); got != want {
				t.Errorf("%d ARTICLE commands after the restart, want %d", got, want)
			}
		})
	}

	// The first range of a group stops (the login expires at article 5) after articles 1, 3
	// and 4 were stored; article 2 had failed before. The next run starts the group at its
	// first article again and fetches the rest. Before, it started at the date of the newest
	// stored article (4) and never asked for article 2.
	// The same for a first run with a start date, also in a group with expiry_days, whose limit
	// must not replace that date in the next run.
	for _, c := range []struct {
		name   string
		expiry int
		first  []string
	}{
		{"first-range-interrupted", 0, nil},
		{"date-start-interrupted", 0, []string{"-download-start-date", "1970-01-01"}},
		{"date-start-interrupted-expiry", 30, []string{"-download-start-date", "1970-01-01"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := func(n int) string { return routeE2EArticle("g", gapE2EGroup, n).MessageID }
			day0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			date := func(n int) time.Time { return day0.AddDate(0, 0, 10*n) }
			nums := []int{1, 2, 3, 4, 5, 6, 7, 8}
			e := gapE2EStart(t, bin, host, nums, date, fakeserver.StoreOptions{}, fakeserver.Faults{})
			bad := gapE2EStart(t, bin, host, nums, date, fakeserver.StoreOptions{}, fakeserver.Faults{
				OverrideLine: map[string][]string{
					"ARTICLE " + id(2): {"503 try again later"},
					"ARTICLE " + id(5): {"480 Authentication required"},
				},
			})
			usePort := func(port int) {
				routeE2EWithDB(t, e.data, func(db *database.Database) {
					ps, err := db.GetProviders()
					if err != nil {
						t.Fatalf("GetProviders: %v", err)
					}
					for _, p := range ps {
						if p.Name == gapE2EProvider {
							p.Port, p.MaxConns = port, 1 // one connection: the articles are asked in order
							if err := db.SetProvider(p); err != nil {
								t.Fatalf("SetProvider: %v", err)
							}
						}
					}
				})
			}
			usePort(bad.srv.Port())
			if c.expiry > 0 {
				routeE2EWithDB(t, e.data, func(db *database.Database) {
					if err := db.UpdateNewsgroupExpiry(gapE2EGroup, c.expiry); err != nil {
						t.Fatalf("UpdateNewsgroupExpiry: %v", err)
					}
				})
			}
			e.fetch(t, append([]string{"-max-batch", "100"}, c.first...)...)
			usePort(e.srv.Port())
			out := e.fetch(t, "-max-batch", "100")
			if asked := routeE2EArticleIDs(e.srv.Lines()); !slices.Contains(asked, id(2)) {
				t.Errorf("the second run never asked for article 2 (asked %v)\noutput tail:\n%s", asked, routeE2ETail(out, 40))
			}
			if got := e.progress(t); got != 8 {
				t.Errorf("progress after the second run %d, want 8", got)
			}
		})
	}
}
