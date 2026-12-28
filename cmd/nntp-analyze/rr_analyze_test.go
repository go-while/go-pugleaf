package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const rr1ArgsEnv = "RR1_NNTP_ANALYZE_ARGS"

// TestRRAnalyzeMain runs main() in the child process that rr1Run starts.
func TestRRAnalyzeMain(t *testing.T) {
	args := os.Getenv(rr1ArgsEnv)
	if args == "" {
		t.Skip("only runs as a child process")
	}
	os.Args = append([]string{"nntp-analyze"}, strings.Split(args, "\n")...)
	main()
}

// rr1Run runs the tool on the caches below dir and returns its exit status and stdout.
func rr1Run(t *testing.T, dir string, args ...string) (int, string) {
	t.Helper()
	args = append([]string{"-host", "news.invalid", "-data", dir, "-out", dir}, args...)
	cmd := exec.Command(os.Args[0], "-test.run=^TestRRAnalyzeMain$")
	cmd.Env = append(os.Environ(), rr1ArgsEnv+"="+strings.Join(args, "\n"))
	out, err := cmd.Output()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), string(out)
}

// rr1Cache writes the overview cache of a group and an active file with its name.
func rr1Cache(t *testing.T, dir, group, rows string) (active string) {
	t.Helper()
	cache := filepath.Join(dir, "cache", "news.invalid", fmt.Sprintf("%x.overview", sha256.Sum256([]byte(group))))
	if err := os.MkdirAll(filepath.Dir(cache), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
	active = filepath.Join(dir, group+".active")
	if err := os.WriteFile(active, []byte(group+" 1 1 y\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return active
}

const rr1Row = "%d\tsubj\tfrom\t%s\t<%d@x.invalid>\t\t100\t3\n"

func TestRRAnalyzeExitStatus(t *testing.T) {
	dir := t.TempDir()
	good := fmt.Sprintf(rr1Row, 1, "Mon, 02 Jan 2006 15:04:05 +0000", 1)
	goodActive := rr1Cache(t, dir, "rr.good", good)
	badActive := rr1Cache(t, dir, "rr.bad", good+"2\tcut\toff\n")
	for _, c := range []struct {
		flag, value string
		want        int
	}{
		{"-group", "rr.good", 0},
		{"-group", "rr.bad", 1},
		{"-groups-file", goodActive, 0},
		{"-groups-file", badActive, 1},
	} {
		code, out := rr1Run(t, dir, c.flag, c.value, "-validate-cache")
		if code != c.want {
			t.Errorf("%s %s: exit status %d, want %d", c.flag, c.value, code, c.want)
		}
		if c.want != 0 && strings.Contains(out, "All groups analyzed successfully") {
			t.Errorf("%s %s: a failed run reports success", c.flag, c.value)
		}
	}
}

func TestRRAnalyzeInvalidDates(t *testing.T) {
	dir := t.TempDir()
	var rows strings.Builder
	for n := 1; n <= 150; n++ {
		fmt.Fprintf(&rows, rr1Row, n, "", n)
	}
	active := rr1Cache(t, dir, "rr.undated", rows.String())
	code, out := rr1Run(t, dir, "-groups-file", active, "-cache-stats")
	summary, err := os.ReadFile(summaryFileName(dir, active))
	if code != 0 || err != nil {
		t.Fatalf("exit status %d, summary file: %v", code, err)
	}
	for name, text := range map[string]string{"stdout": out, "summary file": string(summary)} {
		if n := strings.Count(text, "Message ID: <"); n != 100 || !strings.Contains(text, "… and 50 more\n") {
			t.Errorf("%s: %d of 150 undated articles listed, want 100 and the number of the others", name, n)
		}
	}
}

func TestSummaryOutputFailure(t *testing.T) {
	dir := t.TempDir()
	active := rr1Cache(t, dir, "summary.failure", fmt.Sprintf(rr1Row, 1, "Mon, 02 Jan 2006 15:04:05 +0000", 1))
	if err := os.Mkdir(summaryFileName(dir, active), 0700); err != nil {
		t.Fatal(err)
	}
	if code, out := rr1Run(t, dir, "-groups-file", active, "-validate-cache"); code != 1 {
		t.Errorf("summary destination is a directory: exit %d, want 1\n%s", code, out)
	}
	if _, err := os.Stat("/dev/full"); err == nil {
		if err := writeSummaryToFile("/dev/full", nil, 0, 0, 0, 0, nil, nil, nil); err == nil {
			t.Error("summary write succeeded on a full device")
		}
	}
}
