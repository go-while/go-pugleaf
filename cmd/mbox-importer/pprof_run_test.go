package main

import "testing"

// TestPprofAddrRefusedByRun: the run ends with exit code 2 before anything listens.
func TestPprofAddrRefusedByRun(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", "localhost:"} {
		if code, _ := miRun(t, "-data", t.TempDir(), "-status", "-pprof", addr); code != 2 {
			t.Errorf("-pprof %s: exit code %d, want 2", addr, code)
		}
	}
}
