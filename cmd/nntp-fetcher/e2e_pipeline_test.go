//go:build unix

package main

// End-to-end test of the follow-up range pipeline: the next range is listed (XHDR) while the
// current one downloads. A proxy in front of the fake provider holds the first ARTICLE of range
// 11-20 until the provider got XHDR for 21-30, so the run only finishes if the listing of the
// next range does not wait for the current range's downloads (without the pipeline it hangs
// until the guard kills it). Hang guards only: no step asserts a duration.

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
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

// A SIGTERM while the listing of the next range hangs at the provider (XHDR 21-30 gets no reply
// until the test ends): the fetcher still exits, it does not wait for the listing in flight, and
// no range after the shutdown is downloaded. Hang guard only.
func TestE2EFetchPipelineStopDuringListing(t *testing.T) {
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
		once    sync.Once
		started = make(chan *os.Process, 1)
		signals = make(chan error, 1) // the result of the one SIGTERM
		done    = make(chan struct{}) // test end: the stalled XHDR returns
	)
	hook := func(conn int, group, field string, lines []string) []string {
		if len(lines) > 0 && strings.HasPrefix(lines[0], "21 ") {
			once.Do(func() { signals <- (<-started).Signal(syscall.SIGTERM) })
			<-done
		}
		return lines
	}
	e := pgE2EStart(t, bin, host, fakeserver.StoreOptions{HdrLines: hook})
	t.Cleanup(func() { close(done) })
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
		t.Fatalf("the fetcher did not end within %v after SIGTERM during a stalled listing\n%s", routeE2EWait, routeE2ETail(out.String(), 60))
	}
	select {
	case err := <-signals:
		if err != nil {
			t.Fatalf("SIGTERM: %v", err)
		}
	default:
		t.Fatalf("XHDR 21-30 was never sent (no SIGTERM)\n%s", routeE2ETail(out.String(), 60))
	}
	t.Logf("fetcher exit after SIGTERM: %v", werr)
	routeE2EContains(t, out.String(), "sigChan received shutdown signal")
	if p := e.progress(t); p != 10 && p != 20 {
		t.Errorf("progress %d, want 10 or 20 (the end of a committed range)", p)
	}
	for _, id := range routeE2EArticleIDs(e.srv.Lines()) {
		for i := 21; i <= pgE2EArticles; i++ {
			if id == routeE2EArticle("p", pgE2EGroup, i).MessageID {
				t.Errorf("ARTICLE %s fetched: a range after the shutdown was downloaded", id)
			}
		}
	}
}
