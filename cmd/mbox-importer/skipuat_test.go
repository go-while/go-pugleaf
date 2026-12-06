package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// suGarbage is the content of the fake UAT archives of these tests: never a valid package,
// so a run that opens one fails it (an input error), and a run with -skip-uat must not.
const suGarbage = "not a UAT package\n"

// suNoZstd is a -zstd program that does not exist: an opened UAT input fails at once,
// before anything is unpacked (importUAT), without needing zstd on the test host.
func suNoZstd(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "no-such-zstd")
}

// suRows counts the input rows of path in the tracking DB of dir.
func suRows(t *testing.T, dir, path string) int {
	t.Helper()
	var n int
	if err := mtRaw(t, dir).QueryRow(`SELECT COUNT(*) FROM inputs WHERE path = ?`, path).Scan(&n); err != nil {
		t.Fatalf("count rows of %q: %v", path, err)
	}
	return n
}

// TestMboxSkipUATDrop: dropUATInputs leaves out exactly the inputs uatSuffix calls UAT
// archives (case-insensitive, a trailing .done ignored), counts them and keeps the order of
// the rest.
func TestMboxSkipUATDrop(t *testing.T) {
	paths := []string{
		"/m/a.mbox",
		"/m/pl.test.usenet",
		"/m/b.mbox.gz",
		"/m/pl.test2.usenet.xz",
		"/m/item/rec.games.rogue.usenet.7z",
		"/m/C.USENET.XZ.done",
		"/m/c.usenet.mbox.zip", // ".usenet" in the name, but an mbox zip
		"/m/cd.iso",
	}
	var in []plannedInput
	for _, p := range paths {
		in = append(in, plannedInput{Path: p, Supported: true})
	}
	kept, n := dropUATInputs(in)
	if n != 4 {
		t.Errorf("dropped %d, want 4", n)
	}
	var got []string
	for _, k := range kept {
		got = append(got, k.Path)
	}
	want := []string{"/m/a.mbox", "/m/b.mbox.gz", "/m/c.usenet.mbox.zip", "/m/cd.iso"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("kept %q, want %q", got, want)
	}
	if len(in) != len(paths) || in[1].Path != "/m/pl.test.usenet" {
		t.Error("dropUATInputs changed its argument")
	}
	if kept, n := dropUATInputs(nil); len(kept) != 0 || n != 0 {
		t.Errorf("nil input: kept %d dropped %d", len(kept), n)
	}
}

// TestMboxSkipUATImportPlanned: with -skip-uat the UAT archives of a run are only counted,
// never opened (their garbage gives no input error) and named once in the "not imported"
// line; without the flag they are opened as before (and fail here, zstd is missing).
func TestMboxSkipUATImportPlanned(t *testing.T) {
	dir := t.TempDir()
	a := miWrite(t, dir, "a.mbox", miFixture())
	x := miWrite(t, dir, "pl.test.usenet", suGarbage)
	y := miWrite(t, dir, "pl.test2.usenet.xz", suGarbage)
	zstd := suNoZstd(t)

	t.Run("skip", func(t *testing.T) {
		opts := &runOptions{zstd: zstd, tmpDir: t.TempDir(), skipUAT: true}
		var res *runSummary
		out := uaCaptureLog(t, func() {
			res = importPlanned(plannedFromPaths([]string{x, a, y}), opts, newCountingSink(), nil, nil)
		})
		if res.Inputs != 1 || res.SkippedUAT != 2 || res.InputErrors != 0 || res.Total.Read != 3 {
			t.Errorf("inputs=%d skip-uat=%d input-errors=%d read=%d, want 1 2 0 3",
				res.Inputs, res.SkippedUAT, res.InputErrors, res.Total.Read)
		}
		if len(res.PerInput) != 1 || res.PerInput[0].File != a {
			t.Errorf("per-input summary %d entries, want only %q", len(res.PerInput), a)
		}
		want := "[MBOX-IMPORT] tracking: not imported: already-imported=0 pending=0 unsupported=0 held-by-another-run=0 skip-uat=2"
		if strings.Count(out, "skip-uat=") != 1 || !strings.Contains(out, want) {
			t.Errorf("log lacks %q once\n%s", want, out)
		}
		for _, p := range []string{x, y} {
			if strings.Contains(out, p) {
				t.Errorf("log names the skipped %q\n%s", p, out)
			}
		}
	})

	t.Run("no flag", func(t *testing.T) {
		opts := &runOptions{zstd: zstd, tmpDir: t.TempDir()}
		var res *runSummary
		out := uaCaptureLog(t, func() {
			res = importPlanned(plannedFromPaths([]string{x, a, y}), opts, newCountingSink(), nil, nil)
		})
		if res.Inputs != 3 || res.SkippedUAT != 0 || res.InputErrors != 2 || res.Total.Read != 3 {
			t.Errorf("inputs=%d skip-uat=%d input-errors=%d read=%d, want 3 0 2 3",
				res.Inputs, res.SkippedUAT, res.InputErrors, res.Total.Read)
		}
		for _, p := range []string{x, y} {
			if want := fmt.Sprintf("file=%q: zstd program", p); !strings.Contains(out, want) {
				t.Errorf("log lacks %q (the archive was not opened)\n%s", want, out)
			}
		}
		if strings.Contains(out, "skip-uat") || strings.Contains(out, "tracking: not imported") {
			t.Errorf("log changed without -skip-uat\n%s", out)
		}
	})
}

// TestMboxSkipUATTrackDB: the tracking DB gets no row for a UAT archive -skip-uat left out,
// neither for a file on disk nor for an iafetch file that is missing (it is never stat'ed,
// so it does not become pending either); the next run without the flag claims both.
func TestMboxSkipUATTrackDB(t *testing.T) {
	mtQuiet(t)
	dir := t.TempDir()
	inDir := t.TempDir()
	a := miWrite(t, inDir, "a.mbox", miFixture())
	x := miWrite(t, inDir, "pl.test.usenet", suGarbage)
	missing := filepath.Join(inDir, "mirror", "usenet-pl", "pl.test2.usenet.7z")
	ia, err := iafetchInput("usenet-pl", "pl.test2.usenet.7z", 1234, "", missing, "")
	if err != nil {
		t.Fatal(err)
	}
	if !ia.Supported || !ia.StatLater {
		t.Fatalf("iafetch UAT input: supported=%t stat-later=%t, want both", ia.Supported, ia.StatLater)
	}
	planned := func() []plannedInput { return append(plannedFromPaths([]string{x, a}), ia) }
	zstd := suNoZstd(t)

	tr := mtOpen(t, dir, false, false)
	res := importPlanned(planned(), &runOptions{tracked: true, zstd: zstd, skipUAT: true}, newCountingSink(), nil, tr)
	tr.close(res, 0)
	if res.Inputs != 1 || res.SkippedUAT != 2 || res.Pending != 0 || res.InputErrors != 0 {
		t.Errorf("-skip-uat run: inputs=%d skip-uat=%d pending=%d input-errors=%d, want 1 2 0 0",
			res.Inputs, res.SkippedUAT, res.Pending, res.InputErrors)
	}
	if n := suRows(t, dir, a); n != 1 {
		t.Errorf("rows of %q: %d, want 1", a, n)
	}
	if status, _ := mtStatusOf(t, mtRaw(t, dir), a); status != trackDone {
		t.Errorf("status of %q: %q, want %q", a, status, trackDone)
	}
	for _, p := range []string{x, missing} {
		if n := suRows(t, dir, p); n != 0 {
			t.Errorf("rows of the skipped %q: %d, want 0", p, n)
		}
	}
	var total int
	if err := mtRaw(t, dir).QueryRow(`SELECT COUNT(*) FROM inputs`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Errorf("inputs table has %d rows, want 1", total)
	}

	// without the flag the archives are inputs again: the one on disk is claimed and opened
	// (it fails, zstd is missing), the missing one becomes pending
	tr = mtOpen(t, dir, false, false)
	res = importPlanned(planned(), &runOptions{tracked: true, zstd: zstd}, newCountingSink(), nil, tr)
	tr.close(res, 0)
	if res.Inputs != 1 || res.InputErrors != 1 || res.AlreadyImported != 1 || res.Pending != 1 || res.SkippedUAT != 0 {
		t.Errorf("run without the flag: inputs=%d input-errors=%d already=%d pending=%d skip-uat=%d, want 1 1 1 1 0",
			res.Inputs, res.InputErrors, res.AlreadyImported, res.Pending, res.SkippedUAT)
	}
	for _, p := range []string{x, missing} {
		if n := suRows(t, dir, p); n != 1 {
			t.Errorf("rows of %q after a run without the flag: %d, want 1", p, n)
		}
	}
	if status, reason := mtStatusOf(t, mtRaw(t, dir), missing); status != trackPending || reason != iaReasonMissing {
		t.Errorf("status of %q: %q %q, want %q %q", missing, status, reason, trackPending, iaReasonMissing)
	}
}

// TestMboxSkipUATPlannedCounts: the planned counts of a scan list the UAT archives as
// skip-uat with the flag (not as supported), and the line is unchanged without it.
func TestMboxSkipUATPlannedCounts(t *testing.T) {
	planned := []plannedInput{
		{Path: "/m/a.mbox", Supported: true},
		{Path: "/m/pl.test.usenet.xz", Supported: true, StatLater: true},
		{Path: "/m/pl.test2.usenet", Supported: true, StatLater: true},
		{Path: "/m/x.txt", Reason: "txt"},
	}
	out := uaCaptureLog(t, func() { logPlannedCounts(1, planned, true) })
	if want := "[MBOX-IMPORT] scan 1: 4 planned input(s): supported=1 pending=0 unsupported=1 skip-uat=2\n"; !strings.Contains(out, want) {
		t.Errorf("log lacks %q\n%s", want, out)
	}
	out = uaCaptureLog(t, func() { logPlannedCounts(1, planned, false) })
	if want := "[MBOX-IMPORT] scan 1: 4 planned input(s): supported=3 pending=0 unsupported=1\n"; !strings.Contains(out, want) {
		t.Errorf("log lacks %q\n%s", want, out)
	}
}

// TestMboxSkipUATRunWith pins the flag's wiring in every input mode, as dry runs (no
// database): a directory walk, a -spool positional file and a -from-iafetch scan.
func TestMboxSkipUATRunWith(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")

	t.Run("directory", func(t *testing.T) {
		in := t.TempDir()
		miWrite(t, in, "g.mbox", miFixture())
		miWrite(t, in, "pl.test.usenet.xz", suGarbage)
		var code int
		var sum *runSummary
		out := uaCaptureLog(t, func() { code, sum = miRun(t, "-data", data, "-dry-run", "-skip-uat", in) })
		if code != 0 || sum == nil {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if sum.Inputs != 1 || sum.SkippedUAT != 1 || sum.InputErrors != 0 {
			t.Errorf("inputs=%d skip-uat=%d input-errors=%d, want 1 1 0", sum.Inputs, sum.SkippedUAT, sum.InputErrors)
		}
		if !strings.Contains(out, "held-by-another-run=0 skip-uat=1") {
			t.Errorf("log lacks skip-uat=1\n%s", out)
		}
	})

	t.Run("spool file", func(t *testing.T) {
		x := miWrite(t, t.TempDir(), "pl.test.usenet", suGarbage)
		var code int
		var sum *runSummary
		out := uaCaptureLog(t, func() { code, sum = miRun(t, "-data", data, "-dry-run", "-spool", "-skip-uat", x) })
		if code != 0 || sum == nil {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if sum.Inputs != 0 || sum.SkippedUAT != 1 || sum.InputErrors != 0 {
			t.Errorf("inputs=%d skip-uat=%d input-errors=%d, want 0 1 0", sum.Inputs, sum.SkippedUAT, sum.InputErrors)
		}
	})

	t.Run("from-iafetch", func(t *testing.T) {
		base, dbPath, db := fwSetup(t)
		iaItem(t, db, "usenet-pl", 1, "done")
		fwRecord(t, db, base, "usenet-pl", "alpha.mbox", miArticle(miID1, miAlpha, "a"))
		fwRecord(t, db, base, "usenet-pl", "pl.test.usenet.7z", suGarbage)
		var code int
		var sum *runSummary
		out := uaCaptureLog(t, func() {
			code, sum = miRun(t, "-data", data, "-dry-run", "-trackdb", trackDBOff, "-skip-uat",
				"-from-iafetch", dbPath, "-from-iafetch-base", base)
		})
		if code != 0 || sum == nil {
			t.Fatalf("exit %d\n%s", code, out)
		}
		if sum.Inputs != 1 || sum.SkippedUAT != 1 || sum.InputErrors != 0 {
			t.Errorf("inputs=%d skip-uat=%d input-errors=%d, want 1 1 0", sum.Inputs, sum.SkippedUAT, sum.InputErrors)
		}
		for _, want := range []string{
			"[MBOX-IMPORT] scan 1: 2 planned input(s): supported=1 pending=0 unsupported=0 skip-uat=1",
			"held-by-another-run=0 skip-uat=1",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("log lacks %q\n%s", want, out)
			}
		}
	})

	if miExists(data) {
		t.Errorf("a dry run created %s", data)
	}
}
