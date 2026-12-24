package history

// History index v3 with two processes (plan history-v3 sections 4 and 7): the test binary runs
// itself as helper processes (TestV3HelperProcess) on one history directory.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	v3HelperDirEnv   = "PUGLEAF_V3_HELPER_DIR"
	v3HelperGroupEnv = "PUGLEAF_V3_HELPER_GROUP"
	v3HelperRefuse   = "PUGLEAF_V3_HELPER_REFUSE" // the open must be refused: a history job holds the lock
	v3HelperGoFile   = "helpers-go"               // the helpers start their work when this file exists
	v3HelperIDs      = 300
	v3HelperProbe    = "<probe@v3.test>"
)

// TestV3HelperProcess is the helper process: it waits for the go file, opens the index (fresh
// init allowed), prints the key of the probe id and, with a group set, adds every shared id to
// that group. Skipped unless started by v3RunHelpers.
func TestV3HelperProcess(t *testing.T) {
	dir := os.Getenv(v3HelperDirEnv)
	if dir == "" {
		t.Skip("helper process only")
	}
	deadline := time.Now().Add(testWait)
	for {
		if _, err := os.Stat(filepath.Join(filepath.Dir(dir), v3HelperGoFile)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no go file")
		}
		time.Sleep(time.Millisecond)
	}
	histTestEnable(t, true)
	cfg := v3TestConfig(dir)
	cfg.BatchSize = 7 // many small transactions interleave with the other process
	cfg.BatchTimeout = 5
	if os.Getenv(v3HelperRefuse) != "" {
		v3JobLockGrace = 0
		h, err := NewHistory(cfg, nil)
		if err == nil {
			h.Close()
			t.Fatal("NewHistory opened the index while a history job holds the lock")
		}
		if !errors.Is(err, errV3JobRunning) {
			t.Fatalf("NewHistory error %v, want %v", err, errV3JobRunning)
		}
		fmt.Printf("REFUSED %v\n", err)
		return
	}
	h, err := NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	k, ok := h.KeyOf(v3HelperProbe)
	if !ok {
		h.Close()
		t.Fatal("not v3")
	}
	fmt.Printf("KEY %d\n", k)
	if g := os.Getenv(v3HelperGroupEnv); g != "" {
		group, err := strconv.ParseInt(g, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < v3HelperIDs; i++ {
			h.AddArticleAt(fmt.Sprintf("<shared-%d@v3.test>", i), group, int64(i+1)*group)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if e := h.GetStats().Errors; e != 0 {
		t.Fatalf("%d errors", e)
	}
}

// v3RunHelpers starts one helper per group (0 = no writes) on dir, releases them together and
// returns the probe key each printed.
func v3RunHelpers(t *testing.T, dir string, groups []int64) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	goFile := filepath.Join(filepath.Dir(dir), v3HelperGoFile)
	type helper struct {
		cmd *exec.Cmd
		out *bytes.Buffer
	}
	var helpers []helper
	for _, g := range groups {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV3HelperProcess$", "-test.count=1", "-test.v")
		env := append(os.Environ(), v3HelperDirEnv+"="+dir)
		if g > 0 {
			env = append(env, v3HelperGroupEnv+"="+strconv.FormatInt(g, 10))
		}
		cmd.Env = env
		out := &bytes.Buffer{}
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		helpers = append(helpers, helper{cmd, out})
	}
	if err := os.WriteFile(goFile, nil, 0644); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for i, hp := range helpers {
		err := hp.cmd.Wait()
		out := hp.out.String()
		if len(out) > 8192 {
			out = out[len(out)-8192:]
		}
		if err != nil {
			t.Fatalf("helper %d: %v\n%s", i, err, out)
		}
		key := ""
		sc := bufio.NewScanner(strings.NewReader(hp.out.String()))
		for sc.Scan() {
			if v, ok := strings.CutPrefix(sc.Text(), "KEY "); ok {
				key = v
			}
		}
		if key == "" {
			t.Fatalf("helper %d printed no key\n%s", i, out)
		}
		keys = append(keys, key)
	}
	return keys
}

// TestV3TwoProcessesInit: two processes starting together on a fresh directory both end in v3
// with one salt
func TestV3TwoProcessesInit(t *testing.T) {
	dir := v3TestDir(t)
	keys := v3RunHelpers(t, dir, []int64{0, 0})
	ver := v3TestReadVersion(t, dir)
	want := strconv.FormatInt(V3Key(ver.Salt[:], v3HelperProbe), 10)
	if keys[0] != want || keys[1] != want {
		t.Fatalf("helper keys %v, want both %s (one salt)", keys, want)
	}
}

// TestV3TwoProcessesWrite: two processes adding locations to the same message-ids (with a
// fresh init race first) lose no update
func TestV3TwoProcessesWrite(t *testing.T) {
	dir := v3TestDir(t)
	v3RunHelpers(t, dir, []int64{1, 2})
	h := v3TestOpen(t, histTestConfig(dir))
	if !h.IsV3() {
		t.Fatal("not v3")
	}
	for i := 0; i < v3HelperIDs; i++ {
		id := fmt.Sprintf("<shared-%d@v3.test>", i)
		locs := v3TestLocs(t, h, id)
		slices.SortFunc(locs, func(a, b Location) int { return int(a.GroupID - b.GroupID) })
		want := []Location{{1, int64(i + 1)}, {2, int64(i+1) * 2}}
		if !slices.Equal(locs, want) {
			t.Fatalf("%s: locations %v, want %v", id, locs, want)
		}
	}
}
