package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/inpaths"
)

func newDumpDir(t *testing.T) (string, string) {
	t.Helper()
	data := t.TempDir()
	dir := filepath.Join(data, "logs", "path")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	return data, dir
}

func writeDumpFile(t *testing.T, dir, name, contents string, modified time.Time) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(contents), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	return path
}

func testDump(source string, end time.Time) string {
	return fmt.Sprintf("!!NINP 3.1.1 %d %d 2 1 %d\n%s 1 peer.test.invalid 1\n!!NLREC\n:0!1\n!!NLEND 1\n",
		end.Unix()-1, end.Unix(), end.Unix(), source)
}

func TestPreviewReportWindow(t *testing.T) {
	data, dir := newDumpDir(t)
	now := time.Unix(1800000000, 0)
	boundary := now.Add(-reportDay)
	older := boundary.Add(-time.Second)
	recentDump := testDump("recent.test.invalid", boundary)
	recentFile := writeDumpFile(t, dir, "inpaths.recent", recentDump, boundary)
	writeDumpFile(t, dir, "inpaths.older", testDump("older.test.invalid", older), older)
	writeDumpFile(t, dir, "inpaths.future", "outside window", now.Add(time.Second))
	writeDumpFile(t, dir, "inpaths.empty", "", now)
	writeDumpFile(t, dir, "uninvolved.txt", "ignored", now)
	if err := os.Mkdir(filepath.Join(dir, "inpaths.directory"), 0755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		days      []string
		wantOlder bool
	}{
		{name: "one day"},
		{name: "two days", days: []string{"-r", "2"}, wantOlder: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			args := append([]string{"-n", "-data", data, "-host", "local.test.invalid"}, tc.days...)
			if got := run(args, &stdout, &stderr, now); got != 0 || stderr.Len() != 0 {
				t.Fatalf("exit %d, stderr %q", got, stderr.String())
			}
			if report := stdout.String(); !strings.Contains(report, "recent.test.invalid") ||
				strings.Contains(report, "older.test.invalid") != tc.wantOlder {
				t.Fatalf("unexpected report %q", report)
			}
		})
	}
	if contents, err := os.ReadFile(recentFile); err != nil || string(contents) != recentDump {
		t.Fatalf("snapshot after preview: contents=%q err=%v", contents, err)
	}
}

func TestPreviewIgnoresSymlinkEntries(t *testing.T) {
	data, dir := newDumpDir(t)
	now := time.Unix(1800000000, 0)
	outside := writeDumpFile(t, t.TempDir(), "elsewhere", "must stay outside", now)
	if err := os.Symlink(outside, filepath.Join(dir, "inpaths.link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	rootLink := filepath.Join(t.TempDir(), "data-link")
	if err := os.Symlink(data, rootLink); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	args := []string{"-n", "-data", rootLink, "-host", "local.test.invalid"}
	if got := run(args, &stdout, &stderr, now); got != 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "no inpaths dumps") {
		t.Fatalf("exit %d, stdout %q, stderr %q", got, stdout.String(), stderr.String())
	}
}

func TestPreviewWeekOfScheduledFetchRuns(t *testing.T) {
	data, dir := newDumpDir(t)
	now := time.Unix(1800000000, 0)
	const interval = 5 * time.Minute
	const runs = int(7 * reportDay / interval)
	const relay = "scheduled.test.invalid"
	for i := range runs {
		end := now.Add(-time.Duration(i) * interval)
		writeDumpFile(t, dir, fmt.Sprintf("inpaths.%d.fetcher", end.Unix()), testDump(relay, end), end)
	}
	var stdout, stderr bytes.Buffer
	args := []string{"-n", "-data", data, "-host", "local.test.invalid", "-r", "7"}
	if got := run(args, &stdout, &stderr, now); got != 0 || stderr.Len() != 0 {
		t.Fatalf("exit %d, stderr %q", got, stderr.String())
	}
	if !strings.Contains(stdout.String(), fmt.Sprintf("\n%d\t%s\n", runs, relay)) {
		t.Fatalf("expected %d occurrences of %s in report %q", runs, relay, stdout.String())
	}
}

func TestPreviewMergesRepeatedGraphRecords(t *testing.T) {
	data, dir := newDumpDir(t)
	now := time.Unix(1800000000, 0)
	// 1,023 records per dump, with only 512 distinct sites and 511
	// distinct links across all dumps. Stay below the old file limit.
	snapshot := inpaths.Snapshot{Start: now.Unix(), End: now.Unix(), Average: now.Unix(), Articles: 1}
	for i := range 512 {
		name := fmt.Sprintf("relay%d.invalid", i)
		if i > 0 {
			snapshot.Links = append(snapshot.Links, inpaths.Link{From: snapshot.Sites[i-1].Name, To: name, Count: 1})
		}
		snapshot.Sites = append(snapshot.Sites, inpaths.Site{Name: name, Count: 1})
	}
	var dump bytes.Buffer
	if err := inpaths.WriteDump(&dump, snapshot); err != nil {
		t.Fatal(err)
	}
	const runs = 1_000
	contents := dump.String()
	for i := range runs {
		writeDumpFile(t, dir, fmt.Sprintf("inpaths.repeat-%04d", i), contents, now)
	}
	var stdout, stderr bytes.Buffer
	args := []string{"-n", "-data", data, "-host", "local.test.invalid"}
	if got := run(args, &stdout, &stderr, now); got != 0 || stderr.Len() != 0 {
		t.Fatalf("exit %d, stderr %q", got, stderr.String())
	}
	if !strings.Contains(stdout.String(), "\n1000\trelay0.invalid\n") {
		t.Fatal("report did not keep the sum of repeated site occurrences")
	}
}

func TestPreviewFollowsConfiguredLogDirectory(t *testing.T) {
	data, target := t.TempDir(), t.TempDir()
	dir := filepath.Join(target, "path")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(data, "logs")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	now := time.Unix(1800000000, 0)
	writeDumpFile(t, dir, "inpaths.sample", testDump("linked.test.invalid", now), now)
	var stdout, stderr bytes.Buffer
	args := []string{"-n", "-data", data, "-host", "local.test.invalid"}
	if got := run(args, &stdout, &stderr, now); got != 0 || !strings.Contains(stdout.String(), "linked.test.invalid") {
		t.Fatalf("exit %d, stdout %q, stderr %q", got, stdout.String(), stderr.String())
	}
}

func TestPreviewEmptyDataDirectory(t *testing.T) {
	var stdout, stderr bytes.Buffer
	args := []string{"-n", "-data", t.TempDir(), "-host", "local.test.invalid"}
	if got := run(args, &stdout, &stderr, time.Now()); got != 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "no inpaths dumps") {
		t.Fatalf("exit %d, stdout %q, stderr %q", got, stdout.String(), stderr.String())
	}
}

func TestPreviewFailsWithoutPartialReport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, path string)
	}{
		{name: "corrupt", damage: func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("invalid dump"), 0644); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "oversize", damage: func(t *testing.T, path string) {
			if err := os.Truncate(path, maxDumpSize+1); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, dir := newDumpDir(t)
			now := time.Unix(1800000000, 0)
			writeDumpFile(t, dir, "inpaths.first", testDump("first.test.invalid", now), now)
			bad := writeDumpFile(t, dir, "inpaths.last", testDump("last.test.invalid", now), now)
			tc.damage(t, bad)
			if err := os.Chtimes(bad, now, now); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			args := []string{"-n", "-data", data, "-host", "local.test.invalid"}
			if got := run(args, &stdout, &stderr, now); got != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "inpaths.last") {
				t.Fatalf("exit %d, stdout %q, stderr %q", got, stdout.String(), stderr.String())
			}
		})
	}
}

func TestPreviewUsage(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"-n"},
		{"-n", "-host", "invalid!host"},
		{"-n", "-host", "local.test.invalid", "extra"},
		{"-n", "-host", "local.test.invalid", "-r", "0"},
		{"-n", "-host", "local.test.invalid", "-r", "106752"},
	} {
		if got := run(args, io.Discard, io.Discard, time.Time{}); got != 2 {
			t.Errorf("args %q exit %d, want 2", args, got)
		}
	}
	if got := run([]string{"-h"}, io.Discard, io.Discard, time.Time{}); got != 0 {
		t.Errorf("help exit %d, want 0", got)
	}
}

type failedOutput struct{}

func (failedOutput) Write([]byte) (int, error) {
	return 0, errors.New("preview output unavailable")
}

func TestPreviewReportsOutputFailure(t *testing.T) {
	data, dir := newDumpDir(t)
	now := time.Unix(1800000000, 0)
	writeDumpFile(t, dir, "inpaths.sample", testDump("source.test.invalid", now), now)
	var stderr bytes.Buffer
	args := []string{"-n", "-data", data, "-host", "local.test.invalid"}
	if got := run(args, failedOutput{}, &stderr, now); got != 1 || !strings.Contains(stderr.String(), "preview output unavailable") {
		t.Fatalf("exit %d, stderr %q", got, stderr.String())
	}
}
