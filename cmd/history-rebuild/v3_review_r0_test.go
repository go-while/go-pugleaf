package main

// Tests of the round-0 review fixes of the history v3 council: the -tmp lock and the ownership of
// a work directory (A), the spill under a low RLIMIT_NOFILE (C), and the -trim holder checks and
// gone-group refusal (D). Every fixture lives below t.TempDir(); ./data is never used.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history"
)

// v3NoManifest fails when hd holds a MANIFEST
func v3NoManifest(t *testing.T, hd, what string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(hd, history.V3ManifestFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s: MANIFEST written (%v)", what, err)
	}
}

// TestV3MigrateSharedTmpRefused: a second migration (another history directory) with the -tmp of
// a running one refuses before it writes anything; it runs once the first one ended
func TestV3MigrateSharedTmpRefused(t *testing.T) {
	fx1 := newV3Fixture(t, false)
	fx2 := newV3Fixture(t, false)
	fx2.tmp = fx1.tmp
	o1 := fx1.opts()
	ran := false
	var err2 error
	o1.beforePass3 = func() {
		ran = true
		_, err2 = runV3Migrate(context.Background(), fx2.opts())
	}
	v3Run(t, o1)
	if !ran {
		t.Fatal("the hook did not run")
	}
	if err2 == nil || !strings.Contains(err2.Error(), "in use by another history-rebuild job") {
		t.Fatalf("second migration with the same -tmp: %v", err2)
	}
	v3NoManifest(t, fx2.hd, "refused migration")
	v3CheckAnswers(t, fx1)
	v3CheckLayout(t, fx1, true)

	v3Run(t, fx2.opts())
	v3CheckAnswers(t, fx2)
	v3CheckLayout(t, fx2, true)
}

// TestV3MigrateForeignWorkDirRefused: the spill of an interrupted migration of another history
// directory in the same -tmp is neither read nor removed: the other migration refuses, the
// interrupted one continues with its spill
func TestV3MigrateForeignWorkDirRefused(t *testing.T) {
	fx1 := newV3Fixture(t, false)
	fx2 := newV3Fixture(t, false)
	fx2.tmp = fx1.tmp
	o := fx1.opts()
	o.crashAt, o.crashFile = "pass2", 3
	if _, err := runV3Migrate(context.Background(), o); !errors.Is(err, errV3SimulatedCrash) {
		t.Fatalf("crash run: %v", err)
	}
	done := filepath.Join(fx1.tmp, v3WorkDirName, v3SpillDoneFile)
	before, err := os.ReadFile(done)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runV3Migrate(context.Background(), fx2.opts()); err == nil || !strings.Contains(err.Error(), "another history directory") {
		t.Fatalf("migration beside a foreign work directory: %v", err)
	}
	v3NoManifest(t, fx2.hd, "refused migration")
	if after, err := os.ReadFile(done); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the foreign spill was touched (%v)", err)
	}
	st := v3Run(t, fx1.opts())
	if !st.SpillReused || st.FilesReused != 3 {
		t.Fatalf("interrupted migration did not continue with its spill: %+v", st)
	}
	v3CheckAnswers(t, fx1)
	v3Run(t, fx2.opts())
	v3CheckAnswers(t, fx2)
}

// TestV3MigrateSpillOfOtherHistoryNotReused: a spill whose spill.done names another history
// directory is not reused (pass 1 runs again) and the result is right
func TestV3MigrateSpillOfOtherHistoryNotReused(t *testing.T) {
	fx := newV3Fixture(t, false)
	o := fx.opts()
	o.crashAt, o.crashFile = "pass2", 3
	if _, err := runV3Migrate(context.Background(), o); !errors.Is(err, errV3SimulatedCrash) {
		t.Fatalf("crash run: %v", err)
	}
	root, err := v3HistoryRoot(fx.hd)
	if err != nil {
		t.Fatal(err)
	}
	done := filepath.Join(fx.tmp, v3WorkDirName, v3SpillDoneFile)
	data, err := os.ReadFile(done)
	if err != nil {
		t.Fatal(err)
	}
	forged := strings.Replace(string(data), "history "+root+"\n", "history /elsewhere/history\n", 1)
	if forged == string(data) {
		t.Fatalf("spill.done names no history directory:\n%s", data)
	}
	if err := os.WriteFile(done, []byte(forged), 0600); err != nil {
		t.Fatal(err)
	}
	st := v3Run(t, fx.opts())
	if st.SpillReused || st.FilesReused != 3 {
		t.Fatalf("re-run stats %+v (want a new pass 1, the finished files reused)", st)
	}
	v3CheckAnswers(t, fx)
	v3CheckLayout(t, fx, true)
}

// TestV3Pass2RefusesForeignSpill: pass 2 reads the spill files only under a spill.done of this
// run and history directory
func TestV3Pass2RefusesForeignSpill(t *testing.T) {
	work := t.TempDir()
	m := &v3Migration{o: &v3MigrateOptions{}, st: &v3MigrateStats{}, hd: t.TempDir(), workDir: work, root: "/this/history",
		runID: "run-1", saltHash: "salthash", srcHash: "srchash", levels: 2, memRecs: 1 << 16}
	idxs, _ := v3SpillBuckets(2, 0)
	for _, idx := range idxs {
		if err := os.WriteFile(filepath.Join(work, v3SpillName(2, idx)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeDone := func(hist string) {
		t.Helper()
		content := fmt.Sprintf("pugleaf-history v3 spill\nrun-id run-1\nsalt-sha256 salthash\nsources srchash\nhistory %s\nlevels 2\n", hist)
		if err := os.WriteFile(filepath.Join(work, v3SpillDoneFile), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeDone("/other/history")
	if err := m.pass2File(context.Background(), 0); err == nil || !strings.Contains(err.Error(), "not the one of this run") {
		t.Fatalf("pass 2 on a foreign spill: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(m.hd, history.V3NewFileName(0))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pass 2 on a foreign spill wrote %s (%v)", history.V3NewFileName(0), err)
	}
	writeDone("/this/history")
	if err := m.pass2File(context.Background(), 0); err != nil {
		t.Fatalf("pass 2 on the spill of this run: %v", err)
	}
	if !m.done[0] {
		t.Fatal("file 0 not done")
	}
}

// TestV3RebuildSharedTmpRefused: a rebuild refuses while another job holds its -tmp work
// directory lock, and beside the work directory of an interrupted rebuild of another history
// directory
func TestV3RebuildSharedTmpRefused(t *testing.T) {
	fx1 := newV3RebuildFixture(t)
	fx2 := newV3RebuildFixture(t)
	fx2.tmp = fx1.tmp
	unlock, err := v3LockWorkDir(fx1.tmp, v3RebuildWorkDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runV3Rebuild(context.Background(), fx2.rebuildOpts(false)); err == nil || !strings.Contains(err.Error(), "in use by another history-rebuild job") {
		unlock()
		t.Fatalf("rebuild with a locked -tmp: %v", err)
	}
	unlock()
	v3NoManifest(t, fx2.hd, "refused rebuild")

	o := fx1.rebuildOpts(false)
	o.crashAt, o.crashFile = "pass2", 3
	if _, err := runV3Rebuild(context.Background(), o); !errors.Is(err, errV3SimulatedCrash) {
		t.Fatalf("crash run: %v", err)
	}
	if _, err := runV3Rebuild(context.Background(), fx2.rebuildOpts(false)); err == nil || !strings.Contains(err.Error(), "another history directory") {
		t.Fatalf("rebuild beside a foreign work directory: %v", err)
	}
	v3NoManifest(t, fx2.hd, "refused rebuild")
	st, err := runV3Rebuild(context.Background(), fx1.rebuildOpts(false))
	if err != nil || !st.SpillReused {
		t.Fatalf("interrupted rebuild: %v %+v", err, st)
	}
	v3CheckAnswers(t, fx1)
	v3RebuildCheckLayout(t, fx1)
	if _, err := runV3Rebuild(context.Background(), fx2.rebuildOpts(false)); err != nil {
		t.Fatalf("rebuild after the other one ended: %v", err)
	}
	v3CheckAnswers(t, fx2)
	v3RebuildCheckLayout(t, fx2)
}

// v3SetNoFile replaces the open file limit by limit (no raise possible) and the count of open
// descriptors by inUse for one test
func v3SetNoFile(t *testing.T, limit uint64, inUse int) {
	t.Helper()
	savedLim, savedRaise, savedFDs := v3NoFileLimitFn, v3RaiseNoFileFn, v3OpenFDsFn
	t.Cleanup(func() { v3NoFileLimitFn, v3RaiseNoFileFn, v3OpenFDsFn = savedLim, savedRaise, savedFDs })
	v3NoFileLimitFn = func() uint64 { return limit }
	v3RaiseNoFileFn = func(uint64) (bool, error) { return false, nil }
	v3OpenFDsFn = func() int { return inUse }
}

// TestV3BucketFilesBounded: with maxOpen 2 the buckets take turns; every record lands in its
// file in order, and no more than two files are open at once
func TestV3BucketFilesBounded(t *testing.T) {
	dir := t.TempDir()
	paths := make([]string, 10)
	for i := range paths {
		if i == 4 {
			continue // no file at this index
		}
		paths[i] = filepath.Join(dir, fmt.Sprintf("b%d", i))
	}
	b, err := newV3BucketFiles(paths, 8, 2)
	if err != nil {
		t.Fatal(err)
	}
	want := make([][]byte, len(paths))
	for n := 0; n < 500; n++ {
		i := (n * 7) % len(paths)
		if i == 4 {
			continue
		}
		rec := []byte(fmt.Sprintf("%04d", n))
		want[i] = append(want[i], rec...)
		if err := b.write(i, rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.close(true); err != nil {
		t.Fatal(err)
	}
	if b.peak < 1 || b.peak > 2 {
		t.Fatalf("peak %d open files, want 1..2", b.peak)
	}
	for i, p := range paths {
		if p == "" {
			continue
		}
		got, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(got, want[i]) {
			t.Fatalf("bucket %d: %q (%v), want %q", i, got, err, want[i])
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "b4")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file created for an empty path (%v)", err)
	}
}

// TestV3MigrateLowNoFile: with room for only 5 spill files the migration spills in two levels
// with at most 5 open at once and gives the same index; with room for fewer than v3MinSpillOpen it
// refuses before MANIFEST, naming the hard limit
func TestV3MigrateLowNoFile(t *testing.T) {
	fx := newV3Fixture(t, false)
	v3SetNoFile(t, uint64(20+v3FDHeadroom+v3MinSpillOpen-1), 20)
	_, err := runV3Migrate(context.Background(), fx.opts())
	if err == nil || !strings.Contains(err.Error(), "raise the hard limit") {
		t.Fatalf("migration without room for spill files: %v", err)
	}
	v3NoManifest(t, fx.hd, "refused migration")

	v3SetNoFile(t, uint64(20+v3FDHeadroom+5), 20)
	st := v3Run(t, fx.opts())
	if st.Levels != 2 || st.SpillOpenMax < 1 || st.SpillOpenMax > 5 {
		t.Fatalf("levels %d, at most %d spill files open (want 2 levels, 1..5 open)", st.Levels, st.SpillOpenMax)
	}
	v3CheckAnswers(t, fx)
	v3CheckLayout(t, fx, true)
}

// TestV3RebuildLowNoFile: a rebuild with room for 3 spill files gives the same index
func TestV3RebuildLowNoFile(t *testing.T) {
	fx := newV3RebuildFixture(t)
	v3SetNoFile(t, uint64(20+v3FDHeadroom+3), 20)
	st, err := runV3Rebuild(context.Background(), fx.rebuildOpts(false))
	if err != nil {
		t.Fatalf("runV3Rebuild: %v", err)
	}
	if st.Levels != 2 || st.SpillOpenMax < 1 || st.SpillOpenMax > 3 {
		t.Fatalf("levels %d, at most %d spill files open (want 2 levels, 1..3 open)", st.Levels, st.SpillOpenMax)
	}
	v3CheckAnswers(t, fx)
	v3RebuildCheckLayout(t, fx)
}

// TestV3TrimLowNoFile: -validate-only with room for 3 of the 256 spill files counts the same as
// without a limit; without room it refuses
func TestV3TrimLowNoFile(t *testing.T) {
	fx := newV3TrimFixture(t)
	base, err := runV3Trim(context.Background(), fx.opts(true), fx.db, nil)
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	v3SetNoFile(t, uint64(20+v3FDHeadroom+3), 20)
	st, err := runV3Trim(context.Background(), fx.opts(true), fx.db, nil)
	if err != nil {
		t.Fatalf("validate with 3 open spill files: %v", err)
	}
	st.StartTime, st.EndTime = base.StartTime, base.EndTime
	if *st != *base {
		t.Fatalf("validate with 3 open spill files\n%+v\nwithout a limit\n%+v", *st, *base)
	}
	v3SetNoFile(t, uint64(20+v3FDHeadroom+1), 20)
	if _, err := runV3Trim(context.Background(), fx.opts(true), fx.db, nil); err == nil || !strings.Contains(err.Error(), "raise the hard limit") {
		t.Fatalf("validate without room for spill files: %v", err)
	}
}

// v3TrimFixtureUntouched: the trim fixture's index still holds every location it was made with
func v3TrimFixtureUntouched(t *testing.T, fx *v3TrimFixture) {
	t.Helper()
	got := v3mLookup(t, fx.hd, "<a1@t>", "<gone@t>", "<orphan@t>", "<cgone@t>")
	v3mCheck(t, got, map[string][]history.Location{
		"<a1@t>":     locs(loc(fx.a, 1), loc(fx.z, 4)),
		"<gone@t>":   locs(loc(fx.a, 5)),
		"<orphan@t>": locs(loc(fx.z, 3)),
		"<cgone@t>":  locs(loc(fx.c, 9)),
	})
}

// TestV3TrimRefusesGoneGroupsWithoutForce: group ids of the index missing from the main DB stop
// -trim before any removal unless -force is given
func TestV3TrimRefusesGoneGroupsWithoutForce(t *testing.T) {
	fx := newV3TrimFixture(t)
	h := v3mHistory(t, fx.hd)
	st, err := runV3Trim(context.Background(), fx.opts(false), fx.db, h)
	if err == nil || !strings.Contains(err.Error(), "1 of the 6 group ids") || !strings.Contains(err.Error(), "-force") ||
		!strings.Contains(err.Error(), fmt.Sprint(fx.z)) {
		t.Fatalf("trim with a gone group: %v", err)
	}
	if st.Removed != 0 {
		t.Fatalf("refused trim queued %d removals", st.Removed)
	}
	v3mClose(t, h)
	v3TrimFixtureUntouched(t, fx)

	h = v3mHistory(t, fx.hd)
	o := fx.opts(false)
	o.Force = true
	st, err = runV3Trim(context.Background(), o, fx.db, h)
	if err != nil || st.GoneGroupLocs != 2 || st.Removed == 0 {
		t.Fatalf("trim -force: %v %+v", err, st)
	}
	v3mClose(t, h)
	v3mCheck(t, v3mLookup(t, fx.hd, "<orphan@t>"), map[string][]history.Location{"<orphan@t>": nil})
}

// v3StartHolder starts a process that holds path open until the test ends and returns its pid
func v3StartHolder(t *testing.T, path string) int {
	t.Helper()
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sleep, "300")
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		f.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// TestV3TrimRefusesOtherHolder: a process holding a hist3 file stops -trim at the start, and one
// that appears during the index pass stops it before the first removal (-force given, so only
// the holder check refuses)
func TestV3TrimRefusesOtherHolder(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc")
	}
	for _, when := range []string{"start", "before removals"} {
		t.Run(when, func(t *testing.T) {
			fx := newV3TrimFixture(t)
			h := v3mHistory(t, fx.hd)
			o := fx.opts(false)
			o.Force = true
			pid := 0
			file := filepath.Join(fx.hd, history.V3FileName(3))
			if when == "start" {
				pid = v3StartHolder(t, file)
			} else {
				o.beforeRemovals = func() { pid = v3StartHolder(t, file) }
			}
			st, err := runV3Trim(context.Background(), o, fx.db, h)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("pid %d", pid)) || !strings.Contains(err.Error(), "("+when+")") {
				t.Fatalf("err %v, want a refusal (%s) naming pid %d", err, when, pid)
			}
			if st.Removed != 0 {
				t.Fatalf("refused trim queued %d removals", st.Removed)
			}
			v3mClose(t, h)
			v3TrimFixtureUntouched(t, fx)
		})
	}
}
