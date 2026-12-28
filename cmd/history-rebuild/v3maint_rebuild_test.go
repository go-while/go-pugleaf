package main

// Tests of history-rebuild -v3-rebuild (plan history-v3 sections 8-9). The fixture is the
// migration's (newV3Fixture), migrated to v3 first. Every fixture lives below t.TempDir().

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/history"
)

func (fx *v3Fixture) rebuildOpts(newSalt bool) *v3RebuildOptions {
	return &v3RebuildOptions{
		DataDir:    fx.dataDir,
		HistoryDir: fx.hd,
		TmpDir:     fx.tmp,
		MemBytes:   v3DefaultMemBytes,
		NewSalt:    newSalt,
		LoadGroups: func() ([]v3Group, error) { return v3LoadGroups(fx.dataDir) },
		now:        func() time.Time { return fx.now },
	}
}

// newV3RebuildFixture: the migration fixture as a v3 index, then group DB changes the index does
// not know: a new article, an article of a remembered reject, a renumbered article
func newV3RebuildFixture(t *testing.T) *v3Fixture {
	t.Helper()
	fx := newV3Fixture(t, false)
	v3Run(t, fx.opts())
	g := fx.g
	v3InsertArticle(t, fx, 0, 5000, "<late@t>")
	fx.gdb[0][5000] = "<late@t>"
	fx.want["<late@t>"] = v3Want{locs: []history.Location{loc(g[0], 5000)}}
	v3InsertArticle(t, fx, 2, 77, "<rej@t>")
	fx.gdb[2][77] = "<rej@t>"
	fx.want["<rej@t>"] = v3Want{locs: []history.Location{loc(g[2], 77)}} // a location replaces the reject
	db, err := sql.Open("sqlite3", groupDBFilePath(fx.dataDir, "v3mig.g00"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE articles SET article_num = 55 WHERE message_id = '<plain@t>'"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	delete(fx.gdb[0], 5)
	fx.gdb[0][55] = "<plain@t>"
	fx.want["<plain@t>"] = v3Want{locs: []history.Location{loc(g[0], 55)}} // the group DB number wins
	return fx
}

// v3RebuildCheckLayout: no MANIFEST, MANIFEST.sources, MANIFEST.publish, markers or .new files,
// no work directory
func v3RebuildCheckLayout(t *testing.T, fx *v3Fixture) {
	t.Helper()
	gone := []string{history.V3ManifestFile, history.V3SourcesFile, v3PublishFile}
	for f := 0; f < 16; f++ {
		gone = append(gone, history.V3DoneFileName(f), history.V3NewFileName(f))
		if k, _ := v3PathKind(filepath.Join(fx.hd, history.V3FileName(f))); k != 1 {
			t.Errorf("%s missing", history.V3FileName(f))
		}
	}
	for _, name := range gone {
		if _, err := os.Lstat(filepath.Join(fx.hd, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind (%v)", name, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(fx.tmp, v3RebuildWorkDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("work directory left behind (%v)", err)
	}
	fi, err := os.Stat(filepath.Join(fx.hd, history.V3VersionFile))
	if err != nil || fi.Mode().Perm() != 0600 {
		t.Errorf("VERSION: %v %v", err, fi)
	}
}

// TestV3RebuildSameSalt: the rebuild keeps rejects and expired-not-trimmed entries, adds the group
// DB locations the index lacks, lets the group DB number win; VERSION is not rewritten
func TestV3RebuildSameSalt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		twoLevel bool
		mem      int64
	}{
		{name: "default"},
		{name: "two-level-tiny-mem", twoLevel: true, mem: 2 * v3RecSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newV3RebuildFixture(t)
			verBefore, err := os.ReadFile(filepath.Join(fx.hd, history.V3VersionFile))
			if err != nil {
				t.Fatal(err)
			}
			o := fx.rebuildOpts(false)
			o.forceTwoLevel = tc.twoLevel
			if tc.mem > 0 {
				o.MemBytes = tc.mem
			}
			st, err := runV3Rebuild(context.Background(), o)
			if err != nil {
				t.Fatalf("runV3Rebuild: %v", err)
			}
			if !st.Done || st.LocsAdded != 2 || st.NumsChanged != 1 || st.RejectsDropped != 1 || st.V3BadRows != 0 || st.FilesReused != 0 {
				t.Fatalf("stats %+v", st)
			}
			if st.TotalLocRows+st.TotalRejRows != int64(len(fx.want)) {
				t.Fatalf("totals %d+%d, want %d", st.TotalLocRows, st.TotalRejRows, len(fx.want))
			}
			// expired-not-trimmed (v2 only, in no group DB) and rejects stay
			for _, mid := range []string{"<expired@t>", "<nogroupdb@t>", "<rej@t>", "<empty@t>", "<bad@t>"} {
				if _, ok := fx.want[mid]; !ok {
					t.Fatalf("fixture lost %s", mid)
				}
			}
			v3CheckAnswers(t, fx)
			v3RebuildCheckLayout(t, fx)
			verAfter, err := os.ReadFile(filepath.Join(fx.hd, history.V3VersionFile))
			if err != nil || !bytes.Equal(verBefore, verAfter) {
				t.Fatalf("VERSION rewritten by a same-salt rebuild (%v)", err)
			}
			// the published index opens with the history package
			got := v3mLookup(t, fx.hd, "<late@t>", "<plain@t>", "<expired@t>")
			v3mCheck(t, got, map[string][]history.Location{
				"<late@t>":    fx.want["<late@t>"].locs,
				"<plain@t>":   fx.want["<plain@t>"].locs,
				"<expired@t>": fx.want["<expired@t>"].locs,
			})
		})
	}
}

// TestV3RebuildNewSalt: -new-salt builds from the group DBs alone with a new salt in VERSION;
// rejects and expired-not-trimmed entries are gone
func TestV3RebuildNewSalt(t *testing.T) {
	fx := newV3RebuildFixture(t)
	old := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false)
	st, err := runV3Rebuild(context.Background(), fx.rebuildOpts(true))
	if err != nil {
		t.Fatalf("runV3Rebuild: %v", err)
	}
	if !st.Done || st.V3LocRows != 0 || st.V3RejRows != 0 {
		t.Fatalf("stats %+v", st)
	}
	if got := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false); got == old {
		t.Fatal("salt not changed")
	}
	fx.want = map[string]v3Want{}
	fx.wantFromGroupDBs()
	if _, ok := fx.want["<expired@t>"]; ok {
		t.Fatal("fixture: <expired@t> in a group DB")
	}
	v3CheckAnswers(t, fx) // also counts the rows: no reject, no expired entry left
	v3RebuildCheckLayout(t, fx)
	got := v3mLookup(t, fx.hd, "<late@t>", "<expired@t>", "<empty@t>")
	v3mCheck(t, got, map[string][]history.Location{"<late@t>": fx.want["<late@t>"].locs, "<expired@t>": nil, "<empty@t>": nil})
}

// TestV3RebuildRerunAfterCrash: a re-run after a crash in each pass reuses the salt (and the done
// files and spill before publishing) and ends with the full answers
func TestV3RebuildRerunAfterCrash(t *testing.T) {
	for _, newSalt := range []bool{false, true} {
		for _, at := range []string{"pass1", "pass2", "publish-renamed", "publish-version"} {
			t.Run(fmt.Sprintf("%s-newsalt=%t", at, newSalt), func(t *testing.T) {
				fx := newV3RebuildFixture(t)
				old := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false)
				o := fx.rebuildOpts(newSalt)
				o.crashAt, o.crashFile = at, 3
				if _, err := runV3Rebuild(context.Background(), o); !errors.Is(err, errV3SimulatedCrash) {
					t.Fatalf("crash run: %v", err)
				}
				salt := v3ReadSalt(t, filepath.Join(fx.hd, history.V3ManifestFile), true)
				if (salt != old) != newSalt {
					t.Fatalf("MANIFEST salt: new %t", salt != old)
				}
				_, perr := os.Stat(filepath.Join(fx.hd, v3PublishFile))
				if strings.HasPrefix(at, "publish") != (perr == nil) {
					t.Fatalf("%s: %v", v3PublishFile, perr)
				}
				// the v3 modes and the services refuse while the rebuild is unfinished
				if err := v3CheckNoJob(fx.hd); err == nil {
					t.Fatal("v3CheckNoJob passed with MANIFEST kind=rebuild")
				}
				v3mOpenRefused(t, fx.hd, "kind=rebuild")
				if !strings.HasPrefix(at, "publish") {
					// the -new-salt setting must match the interrupted run
					if _, err := runV3Rebuild(context.Background(), fx.rebuildOpts(!newSalt)); err == nil || !strings.Contains(err.Error(), "-new-salt") {
						t.Fatalf("mismatched -new-salt: %v", err)
					}
				}
				st, err := runV3Rebuild(context.Background(), fx.rebuildOpts(newSalt))
				if err != nil {
					t.Fatalf("re-run: %v", err)
				}
				switch at {
				case "pass1":
					if st.SpillReused || st.FilesReused != 0 {
						t.Fatalf("re-run stats %+v", st)
					}
				case "pass2":
					if !st.SpillReused || st.FilesReused != 3 {
						t.Fatalf("re-run stats %+v", st)
					}
				default:
					if !st.Finished || st.NewSalt != newSalt {
						t.Fatalf("re-run did not finish the publish (or reports the salt mode wrong): %+v", st)
					}
				}
				if got := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false); got != salt {
					t.Fatal("VERSION salt is not the salt of the interrupted run")
				}
				if newSalt {
					fx.want = map[string]v3Want{}
					fx.wantFromGroupDBs()
				}
				v3CheckAnswers(t, fx)
				v3RebuildCheckLayout(t, fx)
			})
		}
	}
}

// TestV3RebuildFingerprintChange: a group DB written after a crash discards the finished work and
// keeps the salt
func TestV3RebuildFingerprintChange(t *testing.T) {
	fx := newV3RebuildFixture(t)
	o := fx.rebuildOpts(true)
	o.crashAt, o.crashFile = "pass2", 3
	if _, err := runV3Rebuild(context.Background(), o); !errors.Is(err, errV3SimulatedCrash) {
		t.Fatalf("crash run: %v", err)
	}
	salt := v3ReadSalt(t, filepath.Join(fx.hd, history.V3ManifestFile), true)
	v3InsertArticle(t, fx, 1, 6000, "<later@t>")
	fx.gdb[1][6000] = "<later@t>"
	st, err := runV3Rebuild(context.Background(), fx.rebuildOpts(true))
	if err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if st.FilesReused != 0 || st.SpillReused {
		t.Fatalf("re-run reused stale work: %+v", st)
	}
	if got := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false); got != salt {
		t.Fatal("salt changed")
	}
	fx.want = map[string]v3Want{}
	fx.wantFromGroupDBs()
	v3CheckAnswers(t, fx)
	v3RebuildCheckLayout(t, fx)
}

// v3mOpenRefused: history.NewHistory refuses to open hd with an error naming want
func v3mOpenRefused(t *testing.T, hd, want string) {
	t.Helper()
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.HistoryDir = hd
	cfg.BatchTimeout = 50
	h, err := history.NewHistory(cfg, nil)
	if err == nil {
		_ = h.Close()
		t.Fatalf("NewHistory opened %s", hd)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("NewHistory: %v, want an error naming %q", err, want)
	}
}

// TestV3InitManifestLeftover: a MANIFEST kind=init beside VERSION with the salt of VERSION and all
// 16 files is removed (v3 modes, -v3-rebuild, -v3-migrate's cleanup); another salt or a missing
// file refuses
func TestV3InitManifestLeftover(t *testing.T) {
	fx := newV3Fixture(t, false)
	v3Run(t, fx.opts())
	salt := v3ReadSalt(t, filepath.Join(fx.hd, history.V3VersionFile), false)
	manPath := filepath.Join(fx.hd, history.V3ManifestFile)
	write := func(s [history.V3SaltSize]byte) {
		t.Helper()
		man := history.V3Manifest{Kind: history.V3ManifestInit, RunID: "init-leftover", Salt: s, Created: fx.now}
		if err := os.WriteFile(manPath, []byte(history.V3FormatManifest(man)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(what string) {
		t.Helper()
		if _, err := os.Lstat(manPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: MANIFEST kind=init left (%v)", what, err)
		}
	}
	write(salt)
	if err := v3CheckNoJob(fx.hd); err != nil {
		t.Fatalf("v3CheckNoJob: %v", err)
	}
	gone("v3CheckNoJob")

	other := salt
	other[0] ^= 0xff
	write(other)
	if err := v3CheckNoJob(fx.hd); err == nil || !strings.Contains(err.Error(), "different salts") {
		t.Fatalf("other salt: %v", err)
	}
	if _, err := runV3Rebuild(context.Background(), fx.rebuildOpts(false)); err == nil || !strings.Contains(err.Error(), "different salts") {
		t.Fatalf("rebuild with an init MANIFEST of another salt: %v", err)
	}
	write(salt)
	p := filepath.Join(fx.hd, history.V3FileName(2))
	if err := os.Rename(p, p+".away"); err != nil {
		t.Fatal(err)
	}
	if err := v3CheckNoJob(fx.hd); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing file: %v", err)
	}
	if err := os.Rename(p+".away", p); err != nil {
		t.Fatal(err)
	}

	// -v3-rebuild removes the leftover and rebuilds
	if _, err := runV3Rebuild(context.Background(), fx.rebuildOpts(false)); err != nil {
		t.Fatalf("rebuild with an init leftover: %v", err)
	}
	gone("rebuild")
	v3CheckAnswers(t, fx)

	// -v3-migrate on a v3 directory removes it in its cleanup
	write(salt)
	if st := v3Run(t, fx.opts()); !st.AlreadyV3 {
		t.Fatalf("migrate stats %+v", st)
	}
	gone("migrate")
}

// TestV3RebuildRefusals: a v2 directory, no -tmp, an unfinished migration MANIFEST, a missing
// hist3 file
func TestV3RebuildRefusals(t *testing.T) {
	fx := newV3Fixture(t, false)
	if _, err := runV3Rebuild(context.Background(), fx.rebuildOpts(false)); err == nil || !strings.Contains(err.Error(), "VERSION") {
		t.Fatalf("v2 directory: %v", err)
	}
	v3Run(t, fx.opts())
	o := fx.rebuildOpts(false)
	o.TmpDir = ""
	if _, err := runV3Rebuild(context.Background(), o); err == nil || !strings.Contains(err.Error(), "-tmp") {
		t.Fatalf("no -tmp: %v", err)
	}
	man := history.V3Manifest{Kind: history.V3ManifestMigrate, RunID: "x", Created: fx.now}
	if err := os.WriteFile(filepath.Join(fx.hd, history.V3ManifestFile), []byte(history.V3FormatManifest(man)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runV3Rebuild(context.Background(), fx.rebuildOpts(false)); err == nil || !strings.Contains(err.Error(), "kind=migrate") {
		t.Fatalf("MANIFEST kind=migrate: %v", err)
	}
	if err := os.Remove(filepath.Join(fx.hd, history.V3ManifestFile)); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(fx.hd, history.V3FileName(9))
	if err := os.Rename(p, p+".away"); err != nil {
		t.Fatal(err)
	}
	if _, err := runV3Rebuild(context.Background(), fx.rebuildOpts(false)); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing hist3 file: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(fx.hd, history.V3ManifestFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("MANIFEST written by a refused run (%v)", err)
	}
	if err := os.Rename(p+".away", p); err != nil {
		t.Fatal(err)
	}
	// still rebuilds after the refusals
	if _, err := runV3Rebuild(context.Background(), fx.rebuildOpts(false)); err != nil {
		t.Fatalf("runV3Rebuild: %v", err)
	}
	v3CheckAnswers(t, fx)
	v3RebuildCheckLayout(t, fx)
}

// TestV3StoppedBeforeStart: a signal while the sources are counted leaves no MANIFEST, with which
// the services would refuse the history directory until the job has run to its end.
func TestV3StoppedBeforeStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	check := func(job string, fx *v3Fixture, err error) {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s: err %v, want context.Canceled", job, err)
		}
		if _, err := os.Lstat(filepath.Join(fx.hd, history.V3ManifestFile)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: MANIFEST written (%v)", job, err)
		}
	}
	fx := newV3Fixture(t, false)
	_, err := runV3Migrate(ctx, fx.opts())
	check("-v3-migrate", fx, err)
	fx = newV3RebuildFixture(t)
	_, err = runV3Rebuild(ctx, fx.rebuildOpts(false))
	check("-v3-rebuild", fx, err)
}
