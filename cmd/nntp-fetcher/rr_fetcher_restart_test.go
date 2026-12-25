package main

// End-to-end tests with the real nntp-fetcher binary against the kit's fake provider, on the
// harness of e2e_emptygap_test.go: a provider that numbers a group below our position. Hang
// guards only (routeE2EWait).

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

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
				"./pugleaf-fetcher -group '"+gapE2EGroup+"' -provider '"+gapE2EProvider+"' "+strings.Join(c.restart, " "))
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
}
