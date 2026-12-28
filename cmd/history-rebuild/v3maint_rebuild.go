package main

// history-rebuild -v3-rebuild [-new-salt]: offline full rebuild of a v3 index (plan history-v3
// sections 8-9). It follows the migration's protocol and reuses its spill, merge and file
// writer (migrate_v3*.go):
//
//   - MANIFEST kind=rebuild (salt, run id, source fingerprint hash) is written first, under the
//     init lock, which the tool holds for the whole run. While a MANIFEST kind=rebuild or
//     kind=migrate exists beside VERSION, the history backend refuses to open the index, so no
//     service, cron job or importer starts meanwhile; processes that were already running are
//     found by the holder checks (Linux /proc: at the start, after MANIFEST and before the
//     publish), which stop the run.
//   - Sources: the v3 rows (same salt) and every group DB; with -new-salt the group DBs only
//     (a new salt needs message-ids: remembered rejects and expired-not-trimmed "seen" entries are
//     lost). The tool holds an exclusive transaction on every hist3 file until it publishes.
//   - Pass 1 spills the records by key (as -v3-migrate pass 1, the v3 locations in the place of
//     the v2 tokens: their order kept, rejects as reject records, a row that does not decode as a
//     reject of today so its message-id stays "seen"); pass 2 merges with the rules of section 8
//     (index locations first in their order, the group DB number wins and fills 0, then the group
//     DB locations of groups the index lacks sorted by group id, a key with locations drops its
//     reject) into hist3_X.sqlite3.new with a done marker per file.
//   - Publish: MANIFEST.publish, then every .new renamed over its hist3 file (the old -wal/-shm
//     removed first), the directory fsynced, VERSION rewritten only for a new salt, then the
//     markers, MANIFEST and MANIFEST.publish removed.
//
// A re-run continues an interrupted rebuild: before publishing it reuses the done files and the
// spill while the sources still match (else it starts over with the same salt); after
// MANIFEST.publish it only finishes the publish.
//
// With the same salt, records carry no second hash (the index has no message-ids), so keys
// shared by different message-ids are not reported (the migration logged them already).
//
// The new files get the v3 page size (16 KiB, history.V3PageSize), also when -convert-pagesize
// gave the old ones another.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
)

const v3RebuildWorkDir = "pugleaf-v3-rebuild" // our directory inside -tmp

// v3RebuildOptions are the settings of runV3Rebuild
type v3RebuildOptions struct {
	DataDir    string
	HistoryDir string
	TmpDir     string
	MemBytes   int64
	NewSalt    bool
	Force      bool // -new-salt: build even when group DBs of groups with articles are missing
	Verbose    bool
	LoadGroups func() ([]v3Group, error)

	// tests
	now           func() time.Time
	forceTwoLevel bool
	crashAt       string // "pass1", "pass2", "publish-renamed", "publish-version"
	crashFile     int    // pass2: stop after the first bucket of this file
}

// v3RebuildStats are the counters of one -v3-rebuild run (pass 2 and group DB counters in the
// embedded migration stats)
type v3RebuildStats struct {
	v3MigrateStats
	V3LocRows int64 // loc rows read
	V3RejRows int64 // rej rows read
	V3Locs    int64 // locations spilled
	V3BadRows int64 // loc rows that do not decode: kept as a reject of today
	V3BadLocs int64 // locations with a group id above 2^32-1: dropped
	NewSalt   bool
	Finished  bool // an interrupted publish was finished
}

func (s *v3RebuildStats) pass1Counters() []struct {
	name string
	p    *int64
} {
	return []struct {
		name string
		p    *int64
	}{
		{"v3-loc-rows", &s.V3LocRows}, {"v3-rej-rows", &s.V3RejRows}, {"v3-locs", &s.V3Locs},
		{"v3-bad-rows", &s.V3BadRows}, {"v3-bad-locs", &s.V3BadLocs}, {"groups-scanned", &s.GroupsScanned},
		{"groups-missing", &s.GroupsMissing}, {"group-rows", &s.GroupRows}, {"group-empty-ids", &s.GroupEmptyIDs},
		{"records", &s.SpillRecords},
	}
}

// v3Rebuild is the state of one run; mig carries the migration machinery (pass 2, done markers,
// spill levels) with the rebuild's run id, salt and sources
type v3Rebuild struct {
	o     *v3RebuildOptions
	st    *v3RebuildStats
	hd    string
	ver   *history.V3Version
	man   *history.V3Manifest // of an interrupted run
	mig   *v3Migration
	salt  [history.V3SaltSize]byte
	reuse bool
	locks [history.V3NumFiles]*v3V2Lock
	v3Sz  int64 // bytes of the hist3 files (estimate)
}

// v3NoH2Sink drops the second hash: the v3 rows have none, so a group DB record of the same key
// must not look like another message-id
type v3NoH2Sink struct{ out v3RecSink }

func (s v3NoH2Sink) add(r v3Rec) error {
	r.h2 = 0
	return s.out.add(r)
}

// v3RebuildMain runs -v3-rebuild for main() and returns the exit code
func v3RebuildMain(ctx context.Context, dataDir, historyDir, tmpDir, memStr string, newSalt, force, verbose bool) int {
	mem, err := v3ParseBytes(memStr)
	if err != nil || mem < 1<<20 {
		log.Printf("%s -mem %q: want a size of at least 1M (e.g. 512M, 1G)", v3Log, memStr)
		return 1
	}
	if tmpDir != "" {
		if err := v3CheckTmpDir(tmpDir, dataDir, historyDir); err != nil {
			log.Printf("%s %v", v3Log, err)
			return 1
		}
		// SQLite's temp files (index sorts of the bulk build) go to -tmp
		if err := database.SetSQLiteTempDir(tmpDir); err != nil {
			log.Printf("%s SQLite temp directory: %v", v3Log, err)
			return 1
		}
	}
	o := &v3RebuildOptions{
		DataDir:    dataDir,
		HistoryDir: historyDir,
		TmpDir:     tmpDir,
		MemBytes:   mem,
		NewSalt:    newSalt,
		Force:      force,
		Verbose:    verbose,
		LoadGroups: func() ([]v3Group, error) { return v3LoadGroups(dataDir) },
	}
	fmt.Println("Before -v3-rebuild: stop every go-pugleaf service, cron job and importer (also ones running with")
	fmt.Println("-history=false); start them again when this is done.")
	if newSalt {
		fmt.Println("WARNING: -new-salt builds the index from the group DBs alone: remembered rejects and expired-not-trimmed")
		fmt.Println("message-ids are lost (peers can offer them again and they are accepted). Back up the history directory")
		fmt.Println("with its VERSION file first if you may need the old index.")
	}
	fmt.Println()
	st, err := runV3Rebuild(ctx, o)
	st.print(err)
	if err != nil {
		log.Printf("%s -v3-rebuild: %v", v3Log, err)
		if ctx.Err() != nil {
			return 130
		}
		return 1
	}
	return 0
}

// runV3Rebuild rebuilds the v3 index or continues an interrupted rebuild
func runV3Rebuild(ctx context.Context, o *v3RebuildOptions) (*v3RebuildStats, error) {
	if o.now == nil {
		o.now = time.Now
	}
	st := &v3RebuildStats{NewSalt: o.NewSalt}
	st.Start = o.now()
	if !v3Supported {
		return st, errors.New("-v3-rebuild is supported on linux, darwin and freebsd")
	}
	hd := o.HistoryDir
	fi, err := os.Stat(hd)
	if err != nil {
		return st, fmt.Errorf("history directory: %w", err)
	}
	if !fi.IsDir() {
		return st, fmt.Errorf("history directory %s is not a directory", hd)
	}
	ver, err := v3ReadVersion(hd)
	if err != nil {
		return st, err
	}
	if ver == nil {
		return st, fmt.Errorf("%s holds no VERSION: not a v3 history directory (a v2 index is migrated with -v3-migrate)", hd)
	}
	if o.TmpDir == "" {
		return st, errors.New("-v3-rebuild needs -tmp DIR (a scratch directory outside the history dataset)")
	}
	if err := v3CheckTmpDir(o.TmpDir, o.DataDir, hd); err != nil {
		return st, err
	}
	if o.MemBytes < v3RecSize {
		return st, fmt.Errorf("-mem %d: too small", o.MemBytes)
	}
	// the work directory in -tmp belongs to this job until it ends (as for -v3-migrate)
	unlockTmp, err := v3LockWorkDir(o.TmpDir, v3RebuildWorkDir)
	if err != nil {
		return st, err
	}
	defer unlockTmp()
	root, err := v3HistoryRoot(hd)
	if err != nil {
		return st, err
	}
	workDir := filepath.Join(o.TmpDir, v3RebuildWorkDir)
	if err := v3CheckWorkDir(workDir, root); err != nil {
		return st, err
	}
	unlock, err := v3LockInit(filepath.Join(hd, history.V3InitLockFile))
	switch {
	case errors.Is(err, errV3LockBusy):
		return st, fmt.Errorf("%s is locked: another process works on the history directory", history.V3InitLockFile)
	case err != nil:
		return st, fmt.Errorf("%s: %w (run the tool as the owner of the history directory)", history.V3InitLockFile, err)
	}
	defer unlock()
	v3WarnOwner(hd)
	if err := v3CheckHolders(o.DataDir, hd, "start"); err != nil {
		return st, err
	}
	r := &v3Rebuild{o: o, st: st, hd: hd, ver: ver}
	r.mig = &v3Migration{
		o: &v3MigrateOptions{
			DataDir:       o.DataDir,
			HistoryDir:    hd,
			TmpDir:        o.TmpDir,
			MemBytes:      o.MemBytes,
			Verbose:       o.Verbose,
			now:           o.now,
			forceTwoLevel: o.forceTwoLevel,
			crashAt:       o.crashAt, // pass2File stops on "pass2"
			crashFile:     o.crashFile,
		},
		st:      &st.v3MigrateStats,
		hd:      hd,
		memRecs: o.MemBytes / v3RecSize,
		workDir: workDir,
		root:    root,
	}
	st.MigrationDay = history.UnixDay(o.now())
	defer r.closeLocks()
	if err := r.run(ctx); err != nil {
		return st, err
	}
	st.Done = true
	return st, nil
}

func (r *v3Rebuild) run(ctx context.Context) error {
	hd := r.hd
	man, err := v3ReadManifest(hd)
	if err != nil {
		return err
	}
	if man != nil && man.Kind == history.V3ManifestInit {
		// a finished init's leftover (same salt, all files): removed, else refused
		if err := v3RemoveInitLeftover(hd, true); err != nil {
			return err
		}
		man = nil
	}
	pub, pubNewSalt, err := r.readPublish()
	if err != nil {
		return err
	}
	if man == nil {
		if pub != "" {
			log.Printf("%s removing a stale %s (no MANIFEST)", v3Log, v3PublishFile)
			if err := v3RemoveIfExists(filepath.Join(hd, v3PublishFile)); err != nil {
				return err
			}
		}
		if err := r.removeStray(); err != nil {
			return err
		}
	} else {
		if man.Kind != history.V3ManifestRebuild {
			return fmt.Errorf("MANIFEST kind=%s: an unfinished %s, not a rebuild (history-rebuild -v3-migrate finishes a migration)", man.Kind, man.Kind)
		}
		r.man = man
		r.setRun(man.RunID, man.Salt, man.SourcesHash)
		switch pub {
		case "":
		case man.RunID:
			log.Printf("%s finishing the publish of the interrupted rebuild %s", v3Log, man.RunID)
			r.st.Finished = true
			r.st.NewSalt = pubNewSalt // VERSION may already hold the new salt
			return r.finishPublish()
		default:
			return fmt.Errorf("%s belongs to another run than MANIFEST: not touching anything", v3PublishFile)
		}
		// before publishing VERSION still holds the old salt
		if newSalt := man.Salt != r.ver.Salt; newSalt != r.o.NewSalt {
			if newSalt {
				return errors.New("the interrupted rebuild uses a new salt: run again with -new-salt")
			}
			return errors.New("the interrupted rebuild keeps the salt: run again without -new-salt")
		}
		log.Printf("%s continuing the interrupted rebuild %s", v3Log, man.RunID)
	}

	if r.man == nil {
		salt := r.ver.Salt
		if r.o.NewSalt {
			if _, err := rand.Read(salt[:]); err != nil {
				return fmt.Errorf("salt: %w", err)
			}
		}
		var rb [3]byte
		if _, err := rand.Read(rb[:]); err != nil {
			return fmt.Errorf("run id: %w", err)
		}
		r.setRun("rebuild-"+r.o.now().UTC().Format("20060102T150405Z")+"-"+hex.EncodeToString(rb[:]), salt, "")
	}
	groups, err := r.o.LoadGroups()
	if err != nil {
		return err
	}
	if err := r.mig.setGroups(groups); err != nil {
		return err
	}
	if !r.o.NewSalt {
		if err := r.normalize(); err != nil {
			return err
		}
	}
	text, hash, err := r.buildSources()
	if err != nil {
		return err
	}
	if err := r.checkGroupDBsPresent(); err != nil {
		return err
	}
	r.mig.srcHash = hash
	if r.man != nil {
		r.reuse = r.man.SourcesHash == hash
		if !r.reuse {
			log.Printf("%s the sources changed since the interrupted run: discarding its finished work (same salt)", v3Log)
			old, rerr := os.ReadFile(filepath.Join(hd, history.V3SourcesFile))
			if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return fmt.Errorf("read %s: %w", history.V3SourcesFile, rerr)
			}
			v3LogSourceDiff(string(old), text)
		}
	}
	if err := r.checkSpace(); err != nil {
		return err
	}
	if err := r.mig.spillPlan(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil { // stopped before the start: no MANIFEST, as in -v3-migrate
		return err
	}
	if err := r.writeManifest(text, hash); err != nil {
		return err
	}
	if err := v3CheckHolders(r.o.DataDir, hd, "after MANIFEST"); err != nil {
		return err
	}
	if err := r.prepareOutputs(); err != nil {
		return err
	}
	if err := r.lockFiles(ctx); err != nil {
		return err
	}
	if !r.mig.allDone() {
		log.Printf("%s the new files get %d-byte pages (the v3 page size; a page size set with -convert-pagesize is not kept)", v3Log, history.V3PageSize)
		if err := r.preparePass1(ctx); err != nil {
			return err
		}
		for f := 0; f < history.V3NumFiles; f++ {
			if r.mig.done[f] {
				continue
			}
			if err := r.mig.pass2File(ctx, f); err != nil {
				return err
			}
		}
	}
	if err := v3CheckHolders(r.o.DataDir, hd, "publish"); err != nil {
		return err
	}
	if _, cur, err := r.buildSources(); err != nil {
		return err
	} else if cur != hash {
		return errors.New("the hist3 files or group DBs changed during the rebuild (a process wrote them): stop every writer " +
			"and run -v3-rebuild again (the finished work is discarded)")
	}
	return r.publish()
}

// setRun sets run id, salt and sources hash (also on the migration machinery)
func (r *v3Rebuild) setRun(runID string, salt [history.V3SaltSize]byte, srcHash string) {
	r.salt = salt
	sum := sha256.Sum256(salt[:])
	r.mig.salt = salt
	r.mig.runID = runID
	r.mig.saltHash = hex.EncodeToString(sum[:])
	r.mig.srcHash = srcHash
}

// readPublish returns the run id and the salt mode of MANIFEST.publish ("" when absent)
func (r *v3Rebuild) readPublish() (runID string, newSalt bool, err error) {
	data, err := os.ReadFile(filepath.Join(r.hd, v3PublishFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", v3PublishFile, err)
	}
	kv, err := v3ParseKV(string(data), "pugleaf-history v3 publish")
	if err != nil || kv["run-id"] == "" || (kv["new-salt"] != "true" && kv["new-salt"] != "false") {
		return "", false, fmt.Errorf("%s: unreadable (%v): not touching anything", v3PublishFile, err)
	}
	return kv["run-id"], kv["new-salt"] == "true", nil
}

// removeStray removes rebuild leftovers without MANIFEST (nothing references them)
func (r *v3Rebuild) removeStray() error {
	names := []string{history.V3SourcesFile}
	for f := 0; f < history.V3NumFiles; f++ {
		names = append(names, history.V3DoneFileName(f))
	}
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(r.hd, name)); err == nil {
			log.Printf("%s removing a stale %s (no MANIFEST)", v3Log, name)
			if err := v3RemoveIfExists(filepath.Join(r.hd, name)); err != nil {
				return err
			}
		}
	}
	for f := 0; f < history.V3NumFiles; f++ {
		p := filepath.Join(r.hd, history.V3NewFileName(f))
		if _, err := os.Lstat(p); err == nil {
			log.Printf("%s removing a stale %s (no MANIFEST)", v3Log, history.V3NewFileName(f))
		}
		if err := v3RemoveDBFiles(p); err != nil {
			return err
		}
	}
	return nil
}

// normalize checkpoints every hist3 file once (its WAL goes into the file and is removed on
// close), so the fingerprints do not change when the tool opens the files again
func (r *v3Rebuild) normalize() error {
	for f := 0; f < history.V3NumFiles; f++ {
		p := filepath.Join(r.hd, history.V3FileName(f))
		if k, err := v3PathKind(p); err != nil {
			return err
		} else if k != 1 {
			return fmt.Errorf("VERSION present but %s is missing or not a regular file", p)
		}
		db, err := sql.Open("sqlite3", v3DSN(p, "mode=rw&_busy_timeout=30000"))
		if err != nil {
			return fmt.Errorf("open %s: %w", p, err)
		}
		_, err = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		if cerr := db.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("checkpoint %s: %w", p, err)
		}
	}
	return nil
}

// buildSources is the fingerprint list: the mode, the hist3 files (same salt: size and mtime of
// each file and its -wal/-journal) and the group DBs (as the migration)
func (r *v3Rebuild) buildSources() (text, hash string, err error) {
	var b strings.Builder
	b.WriteString("pugleaf-history v3 rebuild sources\n")
	r.v3Sz = 0
	if r.o.NewSalt {
		b.WriteString("salt new\n")
	} else {
		b.WriteString("salt same\n")
		for f := 0; f < history.V3NumFiles; f++ {
			name := history.V3FileName(f)
			p := filepath.Join(r.hd, name)
			for _, suf := range []string{"", "-wal", "-journal"} {
				fi, err := os.Lstat(p + suf)
				if errors.Is(err, os.ErrNotExist) && suf != "" {
					continue
				}
				if err != nil {
					return "", "", err
				}
				if suf != "" && fi.Size() == 0 {
					continue // an empty sidecar holds nothing
				}
				fmt.Fprintf(&b, "v3 %s%s size=%d mtime=%d\n", name, suf, fi.Size(), fi.ModTime().UnixNano())
				r.v3Sz += fi.Size()
			}
		}
	}
	src, err := r.mig.buildSources() // no v2 files: group DB lines (and "v2 ... missing")
	if err != nil {
		return "", "", err
	}
	r.mig.groupFP, r.mig.grpRecs = src.groupFP, src.grpRecs
	b.WriteString(src.text)
	text = b.String()
	sum := sha256.Sum256([]byte(text))
	return text, hex.EncodeToString(sum[:]), nil
}

// checkGroupDBsPresent: -new-salt builds the index from the group DBs alone and replaces the old
// one, so a group the main DB counts articles for whose group DB is missing, has no articles
// table or no article (an unmounted dataset, or an empty DB a service created meanwhile) would
// lose all its locations. Refused unless -force (then every such group is logged).
func (r *v3Rebuild) checkGroupDBsPresent() error {
	if !r.o.NewSalt {
		return nil // the index rows stay the first source: a missing group DB loses nothing
	}
	var missing []string
	for i, g := range r.mig.groups {
		if i >= len(r.mig.groupFP) || g.Articles <= 0 {
			continue
		}
		if fp := r.mig.groupFP[i]; fp.missing || fp.noArticles || fp.max <= 0 {
			missing = append(missing, g.Name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if r.o.Force {
		log.Printf("%s WARNING: -force: %d groups with articles in the main DB have no group DB file or no article in it: their locations are not in the new index:",
			v3Log, len(missing))
		for _, name := range missing {
			log.Printf("%s   no group DB articles: %s", v3Log, name)
		}
		return nil
	}
	shown := missing[:min(len(missing), 5)]
	return fmt.Errorf("-new-salt: %d groups with articles in the main DB have no group DB file or no article in it (%s): is the group DB dataset mounted? "+
		"The new index is built from the group DBs alone and would lose their locations; -force builds it anyway (and logs every such group)", len(missing), strings.Join(shown, ", "))
}

// checkSpace refuses when the history or -tmp filesystem lacks the space the remaining work needs
func (r *v3Rebuild) checkSpace() error {
	remaining := int64(0)
	for f := 0; f < history.V3NumFiles; f++ {
		if !(r.reuse && r.doneValid(f)) {
			remaining++
		}
	}
	// a loc row is ~22 bytes with ~1.3 locations: one record per 16 bytes is on the safe side
	v3Recs := r.v3Sz / 16
	newNeed := max(r.v3Sz, r.mig.grpRecs*v3NewBytesPerKey) * remaining / history.V3NumFiles
	spill := (v3Recs + r.mig.grpRecs) * v3RecSize * remaining / history.V3NumFiles
	spillNeed := spill + spill/256 // plus the largest sub-split
	spillOK := r.reuse && r.mig.spillDoneValid()
	if spillOK {
		spillNeed = spill / 256
	}
	log.Printf("%s estimate: ~%d index records, ~%d group DB records; %d of 16 files to write: new files ~%s, spill ~%s",
		v3Log, v3Recs, r.mig.grpRecs, remaining, formatBytes(uint64(newNeed)), formatBytes(uint64(spillNeed)))
	hFree, hDev, err := v3MaintDiskFree(r.hd)
	if err != nil {
		return fmt.Errorf("free space of %s: %w", r.hd, err)
	}
	tFree, tDev, err := v3MaintDiskFree(r.o.TmpDir)
	if err != nil {
		return fmt.Errorf("free space of %s: %w", r.o.TmpDir, err)
	}
	if !spillOK {
		stale, err := v3DirSize(r.mig.workDir) // removed before pass 1
		if err != nil {
			return err
		}
		tFree += uint64(stale)
		if hDev == tDev {
			hFree += uint64(stale)
		}
	}
	if hDev == tDev {
		if uint64(newNeed+spillNeed) > hFree {
			return fmt.Errorf("not enough free space: the history directory and -tmp share one filesystem: need ~%s (new files %s + spill %s), free %s",
				formatBytes(uint64(newNeed+spillNeed)), formatBytes(uint64(newNeed)), formatBytes(uint64(spillNeed)), formatBytes(hFree))
		}
		return nil
	}
	if uint64(newNeed) > hFree {
		return fmt.Errorf("not enough free space on the history filesystem (%s): need ~%s for the new files (the old ones stay until the publish), free %s",
			r.hd, formatBytes(uint64(newNeed)), formatBytes(hFree))
	}
	if uint64(spillNeed) > tFree {
		return fmt.Errorf("not enough free space on -tmp (%s): need ~%s for the spill files, free %s",
			r.o.TmpDir, formatBytes(uint64(spillNeed)), formatBytes(tFree))
	}
	return nil
}

// writeManifest writes MANIFEST (new run or changed sources) and MANIFEST.sources (the init lock
// is held by the caller)
func (r *v3Rebuild) writeManifest(text, hash string) error {
	created := r.o.now()
	if r.man != nil {
		created = r.man.Created
	}
	if r.man == nil || r.man.SourcesHash != hash {
		man := history.V3Manifest{Kind: history.V3ManifestRebuild, RunID: r.mig.runID, Salt: r.salt, SourcesHash: hash, Created: created}
		if err := v3WriteFileAtomic(r.hd, history.V3ManifestFile, history.V3FormatManifest(man), 0600); err != nil {
			return fmt.Errorf("write MANIFEST: %w", err)
		}
		if r.man == nil {
			log.Printf("%s rebuild %s started (MANIFEST written)", v3Log, r.mig.runID)
		}
	}
	if err := v3WriteFileAtomic(r.hd, history.V3SourcesFile, text, 0600); err != nil {
		return fmt.Errorf("write %s: %w", history.V3SourcesFile, err)
	}
	return nil
}

// doneValid: the done marker of file f belongs to this run and sources, and its .new exists
// without a -wal (the old hist3 file stays beside it until the publish)
func (r *v3Rebuild) doneValid(f int) bool {
	if _, _, ok := r.mig.readDone(f); !ok {
		return false
	}
	newp := filepath.Join(r.hd, history.V3NewFileName(f))
	nk, err := v3PathKind(newp)
	if err != nil || nk != 1 {
		return false
	}
	wk, err := v3PathKind(newp + "-wal")
	return err == nil && wk == 0
}

// prepareOutputs keeps the files of a valid done marker and removes every other .new and marker
// (never a hist3 file: those are the live index until the publish)
func (r *v3Rebuild) prepareOutputs() error {
	for f := 0; f < history.V3NumFiles; f++ {
		if r.reuse && r.doneValid(f) {
			r.mig.done[f] = true
			r.st.FilesReused++
			continue
		}
		if err := v3RemoveIfExists(filepath.Join(r.hd, history.V3DoneFileName(f))); err != nil {
			return err
		}
		if err := v3RemoveDBFiles(filepath.Join(r.hd, history.V3NewFileName(f))); err != nil {
			return err
		}
	}
	if r.st.FilesReused > 0 {
		log.Printf("%s reusing %d finished file(s) of the interrupted run", v3Log, r.st.FilesReused)
	}
	return v3FsyncDir(r.hd)
}

// lockFiles takes an exclusive transaction on every hist3 file (held until the publish): no
// other process can write the index while the tool reads and replaces it
func (r *v3Rebuild) lockFiles(ctx context.Context) error {
	for f := 0; f < history.V3NumFiles; f++ {
		p := filepath.Join(r.hd, history.V3FileName(f))
		db, err := sql.Open("sqlite3", v3DSN(p, "mode=rw&_busy_timeout=30000"))
		if err != nil {
			return fmt.Errorf("open %s: %w", p, err)
		}
		db.SetMaxOpenConns(1)
		conn, err := db.Conn(ctx)
		if err != nil {
			_ = db.Close()
			return fmt.Errorf("open %s: %w", p, err)
		}
		if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
			_ = conn.Close()
			_ = db.Close()
			return fmt.Errorf("lock %s: %w", p, err)
		}
		r.locks[f] = &v3V2Lock{path: p, db: db, conn: conn}
	}
	return nil
}

func (r *v3Rebuild) closeLocks() error {
	var first error
	for f, l := range r.locks {
		if l == nil {
			continue
		}
		if err := l.close(); err != nil && first == nil {
			first = fmt.Errorf("close %s: %w", l.path, err)
		}
		r.locks[f] = nil
	}
	return first
}

// preparePass1 reuses a finished spill of this run and sources, or runs pass 1
func (r *v3Rebuild) preparePass1(ctx context.Context) error {
	m := r.mig
	if kv, ok := m.readSpillDone(); r.reuse && ok {
		levels, _ := strconv.Atoi(kv["levels"])
		complete := true
		for f := 0; f < history.V3NumFiles && complete; f++ {
			if m.done[f] {
				continue
			}
			idxs, _ := v3SpillBuckets(levels, f)
			for _, idx := range idxs {
				if k, err := v3PathKind(filepath.Join(m.workDir, v3SpillName(levels, idx))); err != nil || k != 1 {
					complete = false
					break
				}
			}
		}
		if complete {
			for _, c := range r.st.pass1Counters() {
				*c.p, _ = strconv.ParseInt(kv["c."+c.name], 10, 64)
			}
			m.levels = levels
			r.st.Levels = levels
			r.st.SpillReused = true
			log.Printf("%s reusing the spill files of the interrupted run (%d records)", v3Log, r.st.SpillRecords)
			return nil
		}
		log.Printf("%s spill files of the interrupted run are incomplete: running pass 1 again", v3Log)
	}
	if err := v3NewWorkDir(m.workDir, m.root); err != nil {
		return err
	}
	if m.planLevels == 0 {
		if err := m.spillPlan(); err != nil {
			return err
		}
	}
	m.levels = m.planLevels
	r.st.Levels = m.levels
	return r.pass1(ctx)
}

// pass1 spills the v3 rows (same salt, read inside the exclusive transactions) and every group DB
func (r *v3Rebuild) pass1(ctx context.Context) error {
	m := r.mig
	start := time.Now()
	sp, err := newV3Spill(m.workDir, m.levels, m.done, m.maxOpen)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			sp.abort()
		}
	}()
	var sink v3RecSink = sp
	if !r.o.NewSalt {
		sink = v3NoH2Sink{out: sp}
	}
	p := &v3Pass1{st: &r.st.v3MigrateStats, out: sink, hx: newV3Hasher(r.salt[:]), migDay: r.st.MigrationDay, last: time.Now()}
	log.Printf("%s pass 1: spilling %s%d group DBs into %s (%d level(s))", v3Log,
		map[bool]string{true: "", false: "the 16 hist3 files and "}[r.o.NewSalt], len(m.groups), m.workDir, m.levels)
	if !r.o.NewSalt {
		for _, l := range r.locks {
			if err := r.v3File(ctx, l, sink); err != nil {
				return err
			}
		}
	}
	if r.o.crashAt == "pass1" {
		return errV3SimulatedCrash
	}
	for i, g := range m.groups {
		if fp := m.groupFP[i]; fp.missing || fp.noArticles {
			r.st.GroupsMissing++
			if r.o.Verbose {
				log.Printf("%s group %q (id %d): no group DB file or articles table", v3Log, g.Name, g.ID)
			}
			continue
		}
		if err := p.group(ctx, g); err != nil {
			return fmt.Errorf("group %q (%s): %w", g.Name, g.Path, err)
		}
		r.st.GroupsScanned++
	}
	if err := sp.close(); err != nil {
		return err
	}
	r.st.SpillRecords, r.st.SpillOpenMax = sp.records, sp.maxOpen()
	if err := v3FsyncDir(m.workDir); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "pugleaf-history v3 spill\nrun-id %s\nsalt-sha256 %s\nsources %s\nhistory %s\nlevels %d\n", m.runID, m.saltHash, m.srcHash, m.root, m.levels)
	for _, c := range r.st.pass1Counters() {
		fmt.Fprintf(&b, "c.%s %d\n", c.name, *c.p)
	}
	if err := v3WriteFileAtomic(m.workDir, v3SpillDoneFile, b.String(), 0600); err != nil {
		return err
	}
	ok = true
	log.Printf("%s pass 1 done: %d loc rows, %d rej rows, %d group rows, %d records in %v", v3Log, r.st.V3LocRows, r.st.V3RejRows,
		r.st.GroupRows, sp.records, time.Since(start).Truncate(time.Second))
	return nil
}

// v3File spills the loc and rej rows of one hist3 file through its locked connection
func (r *v3Rebuild) v3File(ctx context.Context, l *v3V2Lock, out v3RecSink) error {
	// a cancellable context makes the driver start a goroutine per row: ctx is checked below
	rows, err := l.conn.QueryContext(context.Background(), "SELECT k, v FROM loc")
	if err != nil {
		return fmt.Errorf("%s: %w", l.path, err)
	}
	n := 0
	for rows.Next() {
		var k int64
		var v sql.RawBytes
		if err := rows.Scan(&k, &v); err != nil {
			_ = rows.Close()
			return fmt.Errorf("%s: %w", l.path, err)
		}
		if err := r.locRow(l.path, k, v, out); err != nil {
			_ = rows.Close()
			return err
		}
		if n++; n&4095 == 0 {
			if err := ctx.Err(); err != nil {
				_ = rows.Close()
				return err
			}
		}
	}
	err = rows.Err()
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("%s: %w", l.path, err)
	}
	rows, err = l.conn.QueryContext(context.Background(), "SELECT k, day FROM rej")
	if err != nil {
		return fmt.Errorf("%s: %w", l.path, err)
	}
	defer rows.Close()
	for rows.Next() {
		var k, day int64
		if err := rows.Scan(&k, &day); err != nil {
			return fmt.Errorf("%s: %w", l.path, err)
		}
		r.st.V3RejRows++
		if err := out.add(v3Rec{k: uint64(k), num: day, order: v3OrderReject}); err != nil {
			return err
		}
		if n++; n&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s: %w", l.path, err)
	}
	return nil
}

// locRow spills one loc row: its locations in blob order; a row that does not decode (or holds
// no usable location) becomes a reject of today, so its message-id stays "seen"
func (r *v3Rebuild) locRow(path string, k int64, v []byte, out v3RecSink) error {
	r.st.V3LocRows++
	locs, err := history.V3DecodeLocs(v)
	if err != nil {
		r.st.V3BadRows++
		if r.st.V3BadRows <= v3MaxLogged {
			log.Printf("%s %s key %016x: %v: kept as a reject of day %d", v3Log, path, uint64(k), err, r.st.MigrationDay)
		}
		return out.add(v3Rec{k: uint64(k), num: r.st.MigrationDay, order: v3OrderReject})
	}
	usable := false
	for i, l := range locs {
		if l.GroupID > math.MaxUint32 {
			r.st.V3BadLocs++
			if r.st.V3BadLocs <= v3MaxLogged {
				log.Printf("%s %s key %016x: group id %d above %d: location dropped", v3Log, path, uint64(k), l.GroupID, uint32(math.MaxUint32))
			}
			continue
		}
		if err := out.add(v3Rec{k: uint64(k), num: l.ArticleNum, gid: uint32(l.GroupID), order: uint32(i)}); err != nil {
			return err
		}
		r.st.V3Locs++
		usable = true
	}
	if !usable {
		return out.add(v3Rec{k: uint64(k), num: r.st.MigrationDay, order: v3OrderReject})
	}
	return nil
}

// publish writes MANIFEST.publish once every file is finished, ends the exclusive transactions
// and replaces the hist3 files
func (r *v3Rebuild) publish() error {
	for f := 0; f < history.V3NumFiles; f++ {
		if !r.doneValid(f) {
			return fmt.Errorf("%s: done marker or file missing before publishing", history.V3NewFileName(f))
		}
	}
	content := fmt.Sprintf("pugleaf-history v3 publish\nrun-id %s\nnew-salt %t\n", r.mig.runID, r.o.NewSalt)
	if err := v3WriteFileAtomic(r.hd, v3PublishFile, content, 0600); err != nil {
		return fmt.Errorf("write %s: %w", v3PublishFile, err)
	}
	if err := r.closeLocks(); err != nil {
		return err
	}
	if r.man == nil {
		r.man = &history.V3Manifest{Kind: history.V3ManifestRebuild, RunID: r.mig.runID, Salt: r.salt, SourcesHash: r.mig.srcHash}
	}
	return r.finishPublish()
}

// finishPublish renames every remaining .new over its hist3 file, rewrites VERSION for a new
// salt and removes the markers, MANIFEST (then MANIFEST.publish) and the work directory
func (r *v3Rebuild) finishPublish() error {
	hd := r.hd
	if err := v3CheckHolders(r.o.DataDir, hd, "publish"); err != nil {
		return err
	}
	r.st.TotalLocRows, r.st.TotalRejRows, r.st.BytesV3 = 0, 0, 0
	for f := 0; f < history.V3NumFiles; f++ {
		newp := filepath.Join(hd, history.V3NewFileName(f))
		final := filepath.Join(hd, history.V3FileName(f))
		nk, err := v3PathKind(newp)
		if err != nil {
			return err
		}
		switch nk {
		case 1:
			loc, rej, ok := r.mig.readDone(f)
			if !ok {
				return fmt.Errorf("%s exists without a valid done marker: not touching anything", history.V3NewFileName(f))
			}
			r.st.TotalLocRows += loc
			r.st.TotalRejRows += rej
			// the old file's sidecars must not be applied to the new file
			for _, suf := range []string{"-wal", "-shm", "-journal"} {
				if err := v3RemoveIfExists(final + suf); err != nil {
					return err
				}
			}
			if err := os.Rename(newp, final); err != nil {
				return err
			}
		case 0:
			if loc, rej, ok := r.mig.readDone(f); ok {
				r.st.TotalLocRows += loc
				r.st.TotalRejRows += rej
			}
			if k, err := v3PathKind(final); err != nil {
				return err
			} else if k != 1 {
				return fmt.Errorf("%s and %s missing", history.V3NewFileName(f), history.V3FileName(f))
			}
		default:
			return fmt.Errorf("%s is not a regular file", newp)
		}
		if fi, err := os.Stat(final); err == nil {
			r.st.BytesV3 += fi.Size()
		}
	}
	if err := v3FsyncDir(hd); err != nil {
		return err
	}
	if r.o.crashAt == "publish-renamed" {
		return errV3SimulatedCrash
	}
	if r.man.Salt != r.ver.Salt {
		v := history.V3Version{Format: history.V3FormatVersion, Files: history.V3NumFiles, Salt: r.man.Salt, Created: r.o.now()}
		if err := v3WriteFileAtomic(hd, history.V3VersionFile, history.V3FormatVersionFile(v), 0600); err != nil {
			return fmt.Errorf("write VERSION: %w", err)
		}
		log.Printf("%s VERSION rewritten with the new salt (back it up with the files: without it the index is unusable)", v3Log)
	}
	if r.o.crashAt == "publish-version" {
		return errV3SimulatedCrash
	}
	if err := v3RemoveLeftovers(hd); err != nil { // MANIFEST.sources, markers, .new, MANIFEST
		return err
	}
	if err := v3RemoveIfExists(filepath.Join(hd, v3PublishFile)); err != nil {
		return err
	}
	if err := v3FsyncDir(hd); err != nil {
		return err
	}
	// the -tmp lock is held; a work directory of another history directory (made while this
	// rebuild was interrupted) is left alone
	if err := v3CheckWorkDir(r.mig.workDir, r.mig.root); err != nil {
		log.Printf("%s leaving %s: %v", v3Log, r.mig.workDir, err)
	} else if err := os.RemoveAll(r.mig.workDir); err != nil {
		return fmt.Errorf("remove %s: %w", r.mig.workDir, err)
	}
	log.Printf("%s rebuild %s published", v3Log, r.man.RunID)
	return nil
}

// print writes the final summary (the salt is never printed)
func (s *v3RebuildStats) print(err error) {
	if s == nil {
		return
	}
	state := "Complete"
	if err != nil {
		state = "Stopped"
	}
	salt := "same salt"
	if s.NewSalt {
		salt = "new salt"
	}
	fmt.Printf("\nHistory v3 rebuild (%s) %s\n", salt, state)
	fmt.Printf("=====================================\n")
	if s.Finished {
		fmt.Printf("finished the publish of the interrupted rebuild\n")
	} else {
		reused := ""
		if s.SpillReused {
			reused = " (spill of the interrupted run)"
		}
		if !s.NewSalt {
			fmt.Printf("index rows:          %d loc, %d rej%s; %d locations, %d rows that do not decode (kept as rejects), %d locations dropped\n",
				s.V3LocRows, s.V3RejRows, reused, s.V3Locs, s.V3BadRows, s.V3BadLocs)
		}
		fmt.Printf("group DBs:           %d scanned, %d without file or articles table\n", s.GroupsScanned, s.GroupsMissing)
		fmt.Printf("  rows:              %d, %d empty message-ids skipped\n", s.GroupRows, s.GroupEmptyIDs)
		fmt.Printf("spill records:       %d (levels %d)\n", s.SpillRecords, s.Levels)
		if s.SpillOpenMax > 0 {
			fmt.Printf("  open at once:      at most %d spill files (RLIMIT_NOFILE)\n", s.SpillOpenMax)
		}
		fmt.Printf("files reused:       %d of %d\n", s.FilesReused, history.V3NumFiles)
		fmt.Printf("written by this run: %d loc rows, %d rej rows (%d rejects dropped: key has locations)\n",
			s.LocRows, s.RejRows, s.RejectsDropped)
		fmt.Printf("  from group DBs:    %d locations added, %d numbers filled, %d numbers changed, %d number conflicts (larger kept)\n",
			s.LocsAdded, s.NumsFilled, s.NumsChanged, s.NumConflicts)
		fmt.Printf("  sub-splits:        %d, streamed keys: %d\n", s.SubSplits, s.StreamedKeys)
	}
	if s.Done {
		fmt.Printf("v3 index:            %d loc rows, %d rej rows, %s in %d files\n",
			s.TotalLocRows, s.TotalRejRows, formatBytes(uint64(s.BytesV3)), history.V3NumFiles)
	}
	fmt.Printf("time:                %v\n", time.Since(s.Start).Truncate(time.Second))
	if err != nil {
		fmt.Println("Re-run history-rebuild -v3-rebuild with the same -data, -tmp and -new-salt setting to continue.")
	}
}
