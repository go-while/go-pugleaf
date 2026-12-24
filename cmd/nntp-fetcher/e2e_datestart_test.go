package main

// End-to-end test of plan fetcher-date-start-nonmonotone: the real nntp-fetcher binary against
// one fake provider (gapE2EStart: kit fakeserver in Store mode, 127.0.0.1:0) whose group has
// recent articles numbered below a backfill block of old ones (1-10 and 51-60 recent, 11-50
// old). A date start must fetch every recent article: before the fix the start-by-date search
// bisected by Date, landed above the backfill and the progress passed 1-10 without fetching
// them. Every case has its own scratch -data root in t.TempDir(). Hang guards only
// (routeE2EWait): no step asserts a duration.

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/proc"
)

func TestE2EFetchDateStartNonMonotone(t *testing.T) {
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

	const n = 60
	recent := func(i int) bool { return i <= 10 || i > 50 }
	var nums []int
	var want []string // message-ids of the recent articles
	for i := 1; i <= n; i++ {
		nums = append(nums, i)
		if recent(i) {
			want = append(want, fmt.Sprintf("<g-%s-%d@e2e-routing.invalid>", gapE2EGroup, i))
		}
	}
	// check fails unless every recent article was asked for and the progress is at n
	check := func(t *testing.T, e *gapE2EEnv, out string) {
		t.Helper()
		asked := routeE2EArticleIDs(e.srv.Lines())
		for _, id := range want {
			if !slices.Contains(asked, id) {
				t.Errorf("recent article %s was never asked for (asked %d articles)\noutput tail:\n%s", id, len(asked), routeE2ETail(out, 40))
			}
		}
		if got := e.progress(t); got != n {
			t.Errorf("progress %d, want %d", got, n)
		}
	}

	// -download-start-date before the recent articles
	t.Run("download-start-date", func(t *testing.T) {
		old := time.Date(2005, 3, 1, 12, 0, 0, 0, time.UTC)
		fresh := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
		e := gapE2EStart(t, bin, host, nums, func(i int) time.Time {
			if recent(i) {
				return fresh.Add(time.Duration(i) * time.Hour)
			}
			return old.Add(time.Duration(i) * time.Hour)
		}, fakeserver.StoreOptions{}, fakeserver.Faults{})
		out := e.fetch(t, "-max-batch", "100", "-download-start-date", "2026-01-01")
		check(t, e, out)
	})

	// the first run of a group with expiry_days starts at now - expiry_days
	t.Run("expiry-days", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Hour)
		e := gapE2EStart(t, bin, host, nums, func(i int) time.Time {
			if recent(i) {
				return now.Add(-48 * time.Hour).Add(time.Duration(i) * time.Minute)
			}
			return now.AddDate(-8, 0, 0).Add(time.Duration(i) * time.Hour)
		}, fakeserver.StoreOptions{}, fakeserver.Faults{})
		routeE2EWithDB(t, e.data, func(db *database.Database) {
			if err := db.UpdateNewsgroupExpiry(gapE2EGroup, 30); err != nil {
				t.Fatalf("UpdateNewsgroupExpiry: %v", err)
			}
		})
		out := e.fetch(t, "-max-batch", "100")
		check(t, e, out)
	})
}
