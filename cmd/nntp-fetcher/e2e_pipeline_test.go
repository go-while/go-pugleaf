//go:build unix

package main

// End-to-end test of the follow-up range pipeline: the next range is listed (XHDR) while the
// current one downloads. A proxy in front of the fake provider holds the first ARTICLE of range
// 11-20 until the provider got XHDR for 21-30, so the run only finishes if the listing of the
// next range does not wait for the current range's downloads (without the pipeline it hangs
// until the guard kills it). Hang guards only: no step asserts a duration.

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/proc"
)

func TestE2EFetchPipelineListsAhead(t *testing.T) {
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

	var (
		mu           sync.Mutex
		armed, taken bool                  // XHDR 11-20 seen; the one ARTICLE held
		gate         = make(chan struct{}) // closed by XHDR 21-30
		done         = make(chan struct{}) // test end: release a held line
	)
	hook := func(conn int, group, field string, lines []string) []string {
		mu.Lock()
		defer mu.Unlock()
		if len(lines) > 0 && strings.HasPrefix(lines[0], "11 ") {
			armed = true
		}
		if len(lines) > 0 && strings.HasPrefix(lines[0], "21 ") && armed {
			select {
			case <-gate:
			default:
				close(gate)
			}
		}
		return lines
	}
	e := pgE2EStart(t, bin, host, fakeserver.StoreOptions{HdrLines: hook})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	t.Cleanup(func() { close(done); _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				s, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", e.srv.Port()))
				if err != nil {
					return
				}
				defer s.Close()
				go func() { _, _ = io.Copy(c, s); _ = c.Close() }()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					mu.Lock()
					hold := armed && !taken && strings.HasPrefix(strings.ToUpper(line), "ARTICLE ")
					taken = taken || hold
					mu.Unlock()
					if hold {
						select {
						case <-gate:
						case <-done:
							return
						}
					}
					if _, err := io.WriteString(s, line); err != nil {
						return
					}
				}
			}()
		}
	}()
	routeE2EWithDB(t, e.data, func(db *database.Database) {
		ps, err := db.GetProviders()
		if err != nil {
			t.Fatalf("GetProviders: %v", err)
		}
		for _, p := range ps {
			if p.Name == pgE2EProvider {
				p.Port = ln.Addr().(*net.TCPAddr).Port
				if err := db.SetProvider(p); err != nil {
					t.Fatalf("SetProvider: %v", err)
				}
			}
		}
	})

	out := e.fetch(t, 0, "-fetch-articles-per-group", "0")
	if got, want := e.ranges(), []string{"1-10", "11-20", "21-30", "31-40"}; !slices.Equal(got, want) {
		t.Errorf("XHDR ranges %v, want %v", got, want)
	}
	mu.Lock()
	if !taken {
		t.Errorf("no ARTICLE of range 11-20 was held")
	}
	mu.Unlock()
	routeE2ELacks(t, out, "Error fetching article")
	// the ranges committed one after another, in order (logged after the progress is written)
	var ends []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "DownloadArticles: '"+pgE2EGroup+"' processed") {
			if i := strings.LastIndex(l, " end="); i >= 0 {
				ends = append(ends, strings.TrimSpace(l[i+len(" end="):]))
			}
		}
	}
	if want := []string{"10", "20", "30", "40"}; !slices.Equal(ends, want) {
		t.Errorf("committed range ends %v, want %v\n%s", ends, want, routeE2ETail(out, 40))
	}
	if got := e.progress(t); got != pgE2EArticles {
		t.Errorf("progress %d, want %d", got, pgE2EArticles)
	}
	if got := e.srv.Count("ARTICLE"); got != pgE2EArticles {
		t.Errorf("%d ARTICLE commands, want %d", got, pgE2EArticles)
	}
}
