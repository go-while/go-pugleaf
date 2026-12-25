package main

import (
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// TestRRFollowReadsInputOnce: three scans of one process read each input once, also one that
// failed and, with -reimport, one that is done. A changed file is read again, and the next
// process tries the failed one again.
func TestRRFollowReadsInputOnce(t *testing.T) {
	mtQuiet(t)
	for _, reimport := range []bool{false, true} {
		dir, src := t.TempDir(), t.TempDir()
		good := miWrite(t, src, "good.mbox", miArticle(miID1, miAlpha, "a"))
		broken := miWrite(t, src, "broken.mbox.gz", "this is no gzip stream\n")
		scan := func(tr *tracker, wantInputs, wantErrors, wantAlready int) {
			t.Helper()
			res := importPlanned(plannedFromPaths([]string{good, broken}), &runOptions{tracked: true}, newCountingSink(), nil, tr)
			if res.Inputs != wantInputs || res.InputErrors != wantErrors || res.AlreadyImported != wantAlready {
				t.Errorf("reimport=%t: inputs=%d input-errors=%d already-imported=%d, want %d %d %d", reimport,
					res.Inputs, res.InputErrors, res.AlreadyImported, wantInputs, wantErrors, wantAlready)
			}
		}
		tr := mtOpen(t, dir, reimport, false)
		scan(tr, 2, 1, 0)
		scan(tr, 0, 0, 2)
		scan(tr, 0, 0, 2)
		miWrite(t, src, "broken.mbox.gz", "this is no gzip stream either\n")
		scan(tr, 1, 1, 1)
		tr.close(nil, 1)

		tr = mtOpen(t, dir, false, false)
		scan(tr, 1, 1, 1)
		tr.close(nil, 1)
	}
}

// TestRRTwoFollowersReadInputOnce: two running importers on one tracking database each read a
// broken input once, not again and again in turn.
func TestRRTwoFollowersReadInputOnce(t *testing.T) {
	mtQuiet(t)
	dir := t.TempDir()
	in := plannedFromPaths([]string{miWrite(t, t.TempDir(), "broken.mbox.gz", "this is no gzip stream\n")})
	runs := []*tracker{mtOpen(t, dir, false, false), mtOpen(t, dir, false, false)}
	read := 0
	for range 3 {
		for _, tr := range runs {
			read += importPlanned(in, &runOptions{tracked: true}, newCountingSink(), nil, tr).Inputs
		}
	}
	if read != 2 {
		t.Errorf("the input was read %d times in 3 scans of 2 importers, want 2", read)
	}
	for _, tr := range runs {
		tr.close(nil, 1)
	}
}

// TestRRTakeInputOfDeadHolder: a running importer leaves an input alone that a second one
// holds, and takes it once that one was killed.
func TestRRTakeInputOfDeadHolder(t *testing.T) {
	mtQuiet(t)
	dir := t.TempDir()
	in := plannedInput{Path: "/mirror/a.mbox", Source: sourceCLI, Size: 1, Mtime: 2, Supported: true}
	b := mtOpen(t, dir, false, false)
	a := mtOpen(t, dir, false, false)
	if _, state, err := a.claimInput(in); err != nil || state != claimTake {
		t.Fatalf("claim of A = %v, %v, want claimTake", state, err)
	}
	if _, state, err := b.claimInput(in); err != nil || state != claimHeld {
		t.Errorf("claim of B while A lives = %v, %v, want claimHeld", state, err)
	}
	// A was killed: its run has no end time and its process is gone (pid 0 is never alive)
	if _, err := database.RetryableExec(mtRaw(t, dir), `UPDATE runs SET pid = 0 WHERE id = ?`, a.runID); err != nil {
		t.Fatal(err)
	}
	if _, state, err := b.claimInput(in); err != nil || state != claimTake {
		t.Errorf("claim of B after A was killed = %v, %v, want claimTake", state, err)
	}
	a.close(nil, 1)
	b.close(nil, 0)
}
