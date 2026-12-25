package main

import (
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// rr3ChildArgs carries the command line of nntp-transfer to the child process of
// TestRRSignalStopsRunWithExit1.
const rr3ChildArgs = "RR3_TRANSFER_ARGS"

// rr3Hostname returns a host name nntp-transfer accepts as local_nntp_hostname (a dotted name
// that resolves, see processor.validateHostname), or "" when this host has none.
func rr3Hostname() string {
	cands := []string{os.Getenv("PUGLEAF_E2E_HOST")}
	if h, err := os.Hostname(); err == nil {
		cands = append(cands, h)
	}
	for _, h := range append(cands, "localhost4.localdomain4", "rr3.localhost", "example.org") {
		if l := strings.ToLower(h); !strings.Contains(h, ".") || l == "localhost.localdomain" || net.ParseIP(h) != nil {
			continue
		}
		if ips, err := net.LookupIP(h); err == nil && len(ips) > 0 {
			return h
		}
	}
	return ""
}

// TestRRSignalStopsRunWithExit1: nntp-transfer gets SIGTERM while a CHECK reply is due. The
// transfer is not finished, so the process exits non-zero (it exited 0, and
// scripts/nntp-transfer-loop.sh went on to the next month). The program runs as a child
// process of the test binary that calls main().
func TestRRSignalStopsRunWithExit1(t *testing.T) {
	if args := os.Getenv(rr3ChildArgs); args != "" {
		appVersion = "0.0.0-test"
		os.Args = append(os.Args[:1], strings.Fields(args)...)
		main() // returns after a run that counts as finished: this process then exits 0
		return
	}
	if runtime.GOOS == "windows" || os.Geteuid() < 1000 {
		t.Skip("needs signals and an euid >= 1000")
	}
	host := rr3Hostname()
	if host == "" {
		t.Skip("no host name that resolves for local_nntp_hostname (set PUGLEAF_E2E_HOST)")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// the data directory of the run: the hostname setting and one group, closed again
	dir, group := t.TempDir(), "rr.transfer.signal"
	database.NO_CACHE_BOOT = true
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dir
	cfg.BackupDir = dir + "/backups"
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	if err := db.SetConfigValue(config.CFG_KEY_HOSTNAME, host); err != nil {
		t.Fatalf("SetConfigValue: %v", err)
	}
	txIHaveSeed(t, db, group, 2)
	close(db.StopChan)
	db.WG.Wait()
	if err := db.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	release := make(chan struct{})
	var held atomic.Bool
	s := txIHavePeer(t, &fakeserver.PeerOptions{
		BeforeReply: func(c *fakeserver.Conn, cmd, line, status string) {
			if cmd == "CHECK" && held.CompareAndSwap(false, true) {
				c.Wait(release) // the reply stays due until the test ends
			}
		},
	})
	t.Cleanup(func() { close(release) })
	cmd := exec.Command(exe, "-test.run", "^TestRRSignalStopsRunWithExit1$", "-test.count=1")
	cmd.Dir = t.TempDir() // main() takes its backup directory relative to the working directory
	cmd.Env = append(os.Environ(), rr3ChildArgs+"="+strings.Join([]string{"-data", dir, "-host", s.Host(),
		"-port", strconv.Itoa(s.Port()), "-ssl=false", "-redis-cache=false", "-ihave", "never", "-group", group}, " "))
	out := &txLogBuf{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", exe, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	stop := func(why string) {
		_ = cmd.Process.Kill()
		<-exited
		t.Fatalf("%s; output of the run:\n%s", why, out.String())
	}
	for deadline := time.Now().Add(txIHaveWait); s.Count("CHECK") == 0; time.Sleep(10 * time.Millisecond) {
		if len(exited) > 0 || time.Now().After(deadline) {
			stop("no CHECK reached the peer")
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		stop("SIGTERM not sent: " + err.Error())
	}
	select {
	case <-exited:
	case <-time.After(txIHaveWait):
		stop("the run did not end after SIGTERM")
	}
	if !strings.Contains(out.String(), "Received shutdown signal") {
		t.Fatalf("the run ended without handling the signal; its output:\n%s", out.String())
	}
	if code := cmd.ProcessState.ExitCode(); code == 0 {
		t.Fatalf("stopped by SIGTERM with a CHECK reply due: exit code 0, want non-zero")
	}
}
