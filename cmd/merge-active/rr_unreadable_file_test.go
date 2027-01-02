package main

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestRRUnreadableActiveFile: a file that cannot be read makes the merge fail with exit status 1
// and without the completion message. main() runs in a child process for its real exit status.
func TestRRUnreadableActiveFile(t *testing.T) {
	if dir := os.Getenv("RR13_MERGE_DIR"); dir != "" {
		flag.CommandLine = flag.NewFlagSet("merge-active", flag.ExitOnError)
		os.Args = []string{"merge-active", "-dir", dir}
		main()
		return
	}
	for _, tc := range []struct {
		name, content string // no content: a link to a file that does not exist
		wantExit      int
	}{
		{"readable", "rr.b 20 1 y\n", 0},
		{"line above 64 KiB", "rr.b 20 1 y\n" + strings.Repeat("x", 70*1024) + "\n", 1},
		{"cannot be opened", "", 1},
	} {
		dir := t.TempDir()
		adfOptMergeWrite(t, filepath.Join(dir, "active.isc"), "rr.a 10 1 y\n")
		other := filepath.Join(dir, "b.active")
		if tc.content != "" {
			adfOptMergeWrite(t, other, tc.content)
		} else if err := os.Symlink(filepath.Join(dir, "missing"), other); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestRRUnreadableActiveFile$")
		cmd.Env = append(os.Environ(), "RR13_MERGE_DIR="+dir)
		out, _ := cmd.CombinedOutput()
		exit := cmd.ProcessState.ExitCode()
		complete := strings.Contains(string(out), "MERGE COMPLETE")
		if exit != tc.wantExit || complete != (tc.wantExit == 0) {
			t.Errorf("%s: exit=%d complete=%v, want exit=%d\n%s", tc.name, exit, complete, tc.wantExit, out)
		}
	}
}
