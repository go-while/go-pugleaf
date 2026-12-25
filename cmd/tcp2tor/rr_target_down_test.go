package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// rr13Socks is a SOCKS5 proxy that cannot reach hosts named down*; every other CONNECT succeeds.
func rr13Socks(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 300)
			_, _ = io.ReadFull(c, buf[:3]) // version, one method, no auth
			_, _ = c.Write([]byte{5, 0})
			_, _ = io.ReadFull(c, buf[:5]) // version, CONNECT, 0, domain name, its length
			host := buf[5 : 5+int(buf[4])]
			_, _ = io.ReadFull(c, buf[5:5+len(host)+2])
			reply := byte(0)
			if strings.HasPrefix(string(host), "down") {
				reply = 4 // host unreachable
			}
			_, _ = c.Write([]byte{5, reply, 0, 1, 0, 0, 0, 0, 0, 0})
			_ = c.Close()
		}
	}()
	return ln.Addr().String()
}

// TestRRTargetDownAtStart: a target that is down at start does not keep the other mappings, or
// its own listener, from starting. When every target is down the program ends with an error.
// runConfigFileMode ends the process or waits for a signal, so it runs in a child process.
func TestRRTargetDownAtStart(t *testing.T) {
	if cfg := os.Getenv("RR13_TOR_CFG"); cfg != "" {
		limits := serverLimits{MaxConns: defaultMaxConns, IdleTimeout: defaultIdleTimeout}
		runConfigFileMode(cfg, os.Getenv("RR13_TOR_SOCKS"), "", 0, "", "", 30, false, limits, nil)
		return
	}
	socks := rr13Socks(t)
	for second, wantStart := range map[string]bool{"up.onion": true, "down2.onion": false} {
		var addrs []string
		var free []net.Listener // both open at once, so the ports differ
		for range 2 {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			free = append(free, ln)
			addrs = append(addrs, ln.Addr().String())
		}
		for _, ln := range free {
			_ = ln.Close()
		}
		cfg := filepath.Join(t.TempDir(), "tcp2tor.cfg")
		body := fmt.Sprintf("%s:down1.onion:119\n%s:%s:119\n", addrs[0], addrs[1], second)
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRRTargetDownAtStart$")
		cmd.Env = append(os.Environ(), "RR13_TOR_CFG="+cfg, "RR13_TOR_SOCKS="+socks)
		stderr, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		// Read the log until both listeners are up or the program has ended
		started, out := false, ""
		for sc := bufio.NewScanner(stderr); !started && sc.Scan(); {
			out += sc.Text() + "\n"
			started = strings.Contains(sc.Text(), "Started proxy server 2")
		}
		if started {
			for _, addr := range addrs {
				c, err := net.Dial("tcp", addr)
				if err != nil {
					t.Errorf("second target %s: listener %s: %v", second, addr, err)
					continue
				}
				_ = c.Close()
			}
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		if started != wantStart || (!wantStart && cmd.ProcessState.ExitCode() != 1) {
			t.Errorf("second target %s: started=%v exit=%d, want started=%v\n%s",
				second, started, cmd.ProcessState.ExitCode(), wantStart, out)
		}
	}
}
