package main

// history-rebuild -v3-migrate: offline migration of the v2 history index to v3 (plan
// .claude/plans/wip/history-v3.md, section 8).
//
// Pass 1 spills every v2 row and every group DB row into 4096 bucket files (top 12 key bits) in
// -tmp, pass 2 sorts each bucket and appends the v3 rows in key order to hist3_X.sqlite3.new (one
// done marker per finished file), pass 3 moves the v2 files to v2-pre-migration/, leaves a
// directory under each old name, publishes the new files and writes VERSION. MANIFEST (written
// first) keeps the salt and run id, so a re-run continues an interrupted migration.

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
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
)

const (
	v3Log             = "[HISTORY-REBUILD]"
	v3WorkDirName     = "pugleaf-v3-migrate" // our directory inside -tmp
	v3SpillDoneFile   = "spill.done"
	v3WorkOwnerFile   = "owner" // in a work directory: the history directory of the job that made it
	v3DefaultMemBytes = 1 << 30
	v3ProgressEvery   = 10 * time.Second
	v3MaxLogged       = 20 // rows/keys of one kind logged one by one, the rest only counted

	// Space estimates (prechecks). A v2 row is ~60-65 bytes on disk; 50 leaves room for
	// crossposts (more than one token per row). A sorted v3 loc row is ~22 bytes (plan section 3),
	// 24 with margin.
	v3V2BytesPerRecord = 50
	v3NewBytesPerKey   = 24
)

var (
	errV3SimulatedCrash = errors.New("simulated crash (test hook)")
	errV3NoProc         = errors.New("no /proc")
	errV3LockBusy       = errors.New("lock held by another process")
)

// v2 sidecar files moved together with their database
var v3V2Sidecars = []string{"-wal", "-shm", "-journal"}

// v3Group is one newsgroup of the main DB and the path of its group DB file
type v3Group struct {
	ID       int64
	Name     string
	Path     string
	Articles int64 // message_count of the main DB
}

type v3MigrateOptions struct {
	DataDir    string
	HistoryDir string
	TmpDir     string
	MemBytes   int64
	Verbose    bool
	LoadGroups func() ([]v3Group, error)
	// FromGroupDBs allows a build from the group DBs alone when no v2 files exist (else refused:
	// an empty history directory beside group DBs with articles is likely an unmounted dataset)
	FromGroupDBs bool

	// tests
	now           func() time.Time
	forceTwoLevel bool
	crashAt       string // "pass1", "pass2", "pass3-moved", "pass3-renamed", "pass3-version"
	crashFile     int    // pass2: stop after the first bucket of this file (earlier files are done)
	beforePass3   func() // called before the last checks of pass 3
}

// v3MigrateStats are the counters of one run
type v3MigrateStats struct {
	// pass 1 (stored in spill.done: a run that reuses the spill reports them too)
	V2Rows        int64 // v2 rows with a message-id
	V2Tokens      int64 // location tokens spilled
	V2Rejects     int64 // reject tokens spilled
	V2EmptyRows   int64 // rows without a usable token: kept as a reject of the migration day
	V2EmptyIDs    int64 // rows with an empty message_id: skipped
	V2BadTokens   int64 // tokens that are neither "gid[:num]" nor "r<day>"
	V2DupTokens   int64 // a group listed twice in one row: the first token is kept
	GroupsScanned int64
	GroupsMissing int64 // groups of the main DB without a group DB file or articles table
	GroupRows     int64
	GroupEmptyIDs int64
	SpillRecords  int64

	// pass 2 (files written by this run)
	LocRows        int64
	RejRows        int64
	RejectsDropped int64 // reject records of keys that have locations
	LocsAdded      int64 // locations only the group DBs had
	NumsFilled     int64 // v2 location without number, group DB has it
	NumsChanged    int64 // v2 location with another number than the group DB
	NumConflicts   int64 // two group DB numbers for one (key, group): the larger is kept
	SharedKeys     int64 // keys shared by different message-ids
	SubSplits      int64
	StreamedKeys   int64

	// all 16 files (from the done markers, set by pass 3)
	TotalLocRows int64
	TotalRejRows int64
	BytesV3      int64

	FilesReused  int
	SpillReused  bool
	Levels       int
	SpillOpenMax int // pass 1: most spill files open at once (bounded by RLIMIT_NOFILE)
	MigrationDay int64
	Start        time.Time
	Done         bool
	AlreadyV3    bool
}

// v3Pass1Counters names the pass 1 counters for spill.done
func (s *v3MigrateStats) v3Pass1Counters() []struct {
	name string
	p    *int64
} {
	return []struct {
		name string
		p    *int64
	}{
		{"v2-rows", &s.V2Rows}, {"v2-tokens", &s.V2Tokens}, {"v2-rejects", &s.V2Rejects},
		{"v2-empty-rows", &s.V2EmptyRows}, {"v2-empty-ids", &s.V2EmptyIDs}, {"v2-bad-tokens", &s.V2BadTokens},
		{"v2-dup-tokens", &s.V2DupTokens}, {"groups-scanned", &s.GroupsScanned}, {"groups-missing", &s.GroupsMissing},
		{"group-rows", &s.GroupRows}, {"group-empty-ids", &s.GroupEmptyIDs}, {"records", &s.SpillRecords},
	}
}

// v3GroupFP is the fingerprint of one group DB
type v3GroupFP struct {
	missing    bool
	noArticles bool
	size       int64
	mtime      int64  // ns; also catches a row added below max(article_num)
	wal        string // "size/mtime" of a non-empty -wal file, else ""
	min, max   int64
}

// v3Migration is the state of one -v3-migrate run
type v3Migration struct {
	o       *v3MigrateOptions
	st      *v3MigrateStats
	hd      string
	memRecs int64

	manifest      *history.V3Manifest // of an interrupted run
	archiveExists bool
	v2            [history.V3NumFiles]string // path of each v2 file ("" = none)
	v2Count       int

	groups   []v3Group
	groupFP  []v3GroupFP
	v2Bytes  int64 // v2 files and -wal (estimate)
	grpRecs  int64 // group DB rows (estimate: max-min+1 per group)
	sources  string
	srcHash  string
	salt     [history.V3SaltSize]byte
	saltHash string
	runID    string
	reuse    bool // sources unchanged since the interrupted run

	done    [history.V3NumFiles]bool
	locks   [history.V3NumFiles]*v3V2Lock
	workDir string
	root    string // the history directory as recorded in the work directory (v3HistoryRoot)
	levels  int

	planLevels int // spill levels and open spill files for a new pass 1 (spillPlan)
	maxOpen    int
}

// v3MigrateMain runs -v3-migrate for main() and returns the exit code
func v3MigrateMain(ctx context.Context, dataDir, historyDir, tmpDir, memStr string, fromGroupDBs, verbose bool) int {
	mem, err := v3ParseBytes(memStr)
	if err != nil || mem < 1<<20 {
		log.Printf("%s -mem %q: want a size of at least 1M (e.g. 512M, 1G)", v3Log, memStr)
		return 1
	}
	if tmpDir != "" {
		// SQLite's temp files (index sorts of the bulk build) go to -tmp, set before the first
		// connection of this process
		if err := v3CheckTmpDir(tmpDir, dataDir, historyDir); err != nil {
			log.Printf("%s %v", v3Log, err)
			return 1
		}
		if err := database.SetSQLiteTempDir(tmpDir); err != nil {
			log.Printf("%s SQLite temp directory: %v", v3Log, err)
			return 1
		}
	}
	o := &v3MigrateOptions{
		DataDir:      dataDir,
		HistoryDir:   historyDir,
		TmpDir:       tmpDir,
		MemBytes:     mem,
		Verbose:      verbose,
		LoadGroups:   func() ([]v3Group, error) { return v3LoadGroups(dataDir) },
		FromGroupDBs: fromGroupDBs,
	}
	fmt.Println("Before -v3-migrate: stop every go-pugleaf service, cron job and importer (also ones running with")
	fmt.Println("-history=false), install binaries with v3 support; start the services again when this is done.")
	fmt.Println()
	st, err := runV3Migrate(ctx, o)
	st.print(err)
	if err != nil {
		log.Printf("%s -v3-migrate: %v", v3Log, err)
		if ctx.Err() != nil {
			return 130
		}
		return 1
	}
	return 0
}

// v3LoadGroups lists the newsgroups of the main DB (which must exist)
func v3LoadGroups(dataDir string) ([]v3Group, error) {
	database.NO_CACHE_BOOT = true
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dataDir
	cfg.RequireExistingMainDB = true
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		return nil, fmt.Errorf("open main DB: %w", err)
	}
	groups, err := db.MainDBGetAllNewsgroups()
	if !shutdownDatabase(db) && err == nil {
		err = errors.New("main DB shutdown failed")
	}
	if err != nil {
		return nil, fmt.Errorf("list newsgroups: %w", err)
	}
	out := make([]v3Group, 0, len(groups))
	for _, g := range groups {
		out = append(out, v3Group{ID: g.ID, Name: g.Name, Path: groupDBFilePath(dataDir, g.Name), Articles: g.MessageCount})
	}
	return out, nil
}

// runV3Migrate migrates the history directory to v3 or continues an interrupted migration. With
// VERSION present it only completes the fence and removes leftovers.
func runV3Migrate(ctx context.Context, o *v3MigrateOptions) (*v3MigrateStats, error) {
	if o.now == nil {
		o.now = time.Now
	}
	st := &v3MigrateStats{Start: o.now()}
	if !v3Supported {
		return st, errors.New("-v3-migrate is supported on linux, darwin and freebsd")
	}
	fi, err := os.Stat(o.HistoryDir)
	if err != nil {
		return st, fmt.Errorf("history directory: %w", err)
	}
	if !fi.IsDir() {
		return st, fmt.Errorf("history directory %s is not a directory", o.HistoryDir)
	}
	_, err = os.Lstat(filepath.Join(o.HistoryDir, history.V3VersionFile))
	switch {
	case err == nil:
		st.AlreadyV3 = true
		return st, v3FinishAfterVersion(o)
	case !errors.Is(err, os.ErrNotExist):
		return st, fmt.Errorf("VERSION: %w", err)
	}
	m := &v3Migration{o: o, st: st, hd: o.HistoryDir}
	defer m.closeV2()
	if err := m.run(ctx); err != nil {
		return st, err
	}
	st.Done = true
	return st, nil
}

func (m *v3Migration) run(ctx context.Context) error {
	o := m.o
	if o.TmpDir == "" {
		return errors.New("-v3-migrate needs -tmp DIR (a scratch directory outside the history dataset)")
	}
	if err := v3CheckTmpDir(o.TmpDir, o.DataDir, m.hd); err != nil {
		return err
	}
	if o.MemBytes < v3RecSize {
		return fmt.Errorf("-mem %d: too small", o.MemBytes)
	}
	// the work directory in -tmp belongs to this job until it ends: a second migration with the
	// same -tmp refuses, and a work directory left by a migration of another history directory
	// is neither reused nor removed
	unlock, err := v3LockWorkDir(o.TmpDir, v3WorkDirName)
	if err != nil {
		return err
	}
	defer unlock()
	if m.root, err = v3HistoryRoot(m.hd); err != nil {
		return err
	}
	m.workDir = filepath.Join(o.TmpDir, v3WorkDirName)
	if err := v3CheckWorkDir(m.workDir, m.root); err != nil {
		return err
	}
	m.memRecs = o.MemBytes / v3RecSize
	m.st.MigrationDay = history.UnixDay(o.now())

	v3WarnOwner(m.hd)
	if err := m.checkHolders("start"); err != nil {
		return err
	}
	if err := m.scanState(); err != nil {
		return err
	}
	groups, err := o.LoadGroups()
	if err != nil {
		return err
	}
	if err := m.setGroups(groups); err != nil {
		return err
	}
	if err := m.normalizeV2(); err != nil {
		return err
	}
	if err := m.fingerprint(); err != nil {
		return err
	}
	if m.v2Count == 0 { // a resumed run too: it would start over with the groups that are left
		if err := m.checkGroupDBsPresent(); err != nil {
			return err
		}
	}
	if m.v2Count == 0 && m.manifest == nil && m.groupsHaveArticles() {
		if !o.FromGroupDBs {
			return fmt.Errorf("no v2 history files in %s, but group DBs with articles exist: is the history dataset mounted? "+
				"Mount it and run again. A build from the group DBs alone (rejects and expired-not-trimmed ids are lost) "+
				"needs -v3-migrate-from-groupdbs", m.hd)
		}
		log.Printf("%s no v2 history files in %s: building the index from the group DBs only (-v3-migrate-from-groupdbs)", v3Log, m.hd)
	}
	if err := m.decideReuse(); err != nil {
		return err
	}
	if err := m.checkSpace(); err != nil {
		return err
	}
	if err := m.spillPlan(); err != nil {
		return err
	}
	// A stop while the sources were counted (a minute for 5 million articles): with MANIFEST
	// written, the services refuse the history directory until the migration has run to its end.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.writeManifest(); err != nil {
		return err
	}
	// again: a process that classified the directory as v2 just before MANIFEST existed
	if err := m.checkHolders("after MANIFEST"); err != nil {
		return err
	}
	if err := m.prepareOutputs(); err != nil {
		return err
	}
	if err := m.lockV2(ctx); err != nil {
		return err
	}
	if !m.allDone() {
		if err := m.preparePass1(ctx); err != nil {
			return err
		}
		for f := 0; f < history.V3NumFiles; f++ {
			if m.done[f] {
				continue
			}
			if err := m.pass2File(ctx, f); err != nil {
				return err
			}
		}
	}
	if o.beforePass3 != nil {
		o.beforePass3()
	}
	if err := m.checkHolders("pass 3"); err != nil {
		return err
	}
	if err := m.recheckSources(); err != nil {
		return err
	}
	return m.pass3()
}

// checkGroupDBsPresent: without v2 files the group DBs are the only source, so a group the main DB
// counts articles for whose group DB is missing, has no articles table or no article (an unmounted
// dataset, or an empty DB a service created meanwhile) would be missing from the new index
func (m *v3Migration) checkGroupDBsPresent() error {
	var missing []string
	for i, g := range m.groups {
		if fp := m.groupFP[i]; g.Articles > 0 && (fp.missing || fp.noArticles || fp.max <= 0) {
			missing = append(missing, g.Name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("no v2 history files in %s, and %d groups with articles in the main DB have no group DB file or no article in it (%s): "+
		"are the history and the group DB datasets mounted? The new index would lack their articles", m.hd, len(missing),
		strings.Join(missing[:min(len(missing), 5)], ", "))
}

// groupsHaveArticles: a group DB with at least one article exists
func (m *v3Migration) groupsHaveArticles() bool {
	for _, fp := range m.groupFP {
		if !fp.missing && !fp.noArticles && fp.max > 0 {
			return true
		}
	}
	return false
}

func (m *v3Migration) checkHolders(when string) error { return v3CheckHolders(m.o.DataDir, m.hd, when) }

// v3CheckHolders refuses while another process holds a history, group DB or main DB file
func v3CheckHolders(dataDir, hd, when string) error {
	targets, err := v3HolderTargets(dataDir, hd)
	if err != nil {
		return err
	}
	holders, unreadable, err := v3FindHolders(targets)
	switch {
	case errors.Is(err, errV3NoProc):
		log.Printf("%s cannot look for other processes (no /proc): make sure every go-pugleaf process is stopped", v3Log)
		return nil
	case err != nil:
		return fmt.Errorf("look for other processes: %w", err)
	}
	if unreadable > 0 {
		log.Printf("%s could not inspect the open files of %d process(es) of other users", v3Log, unreadable)
	}
	if len(holders) > 0 {
		return fmt.Errorf("%d other process(es) hold history, group DB or main DB files (%s): stop them first:\n  %s",
			len(holders), when, strings.Join(holders, "\n  "))
	}
	return nil
}

// v3PathKind is what a path is: 0 none, 1 regular file, 2 directory, 3 something else
func v3PathKind(path string) (int, error) {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return 0, nil
	case err != nil:
		return 0, err
	case fi.Mode().IsRegular():
		return 1, nil
	case fi.IsDir():
		return 2, nil
	}
	return 3, nil
}

// scanState reads MANIFEST, finds the v2 files (old place or archive) and refuses unknown states
func (m *v3Migration) scanState() error {
	hd := m.hd
	data, err := os.ReadFile(filepath.Join(hd, history.V3ManifestFile))
	switch {
	case err == nil:
		man, err := history.V3ParseManifest(string(data))
		if err != nil {
			return history.V3SafeErr("MANIFEST", err)
		}
		if man.Kind != history.V3ManifestMigrate {
			return fmt.Errorf("MANIFEST kind=%s: an unfinished %s, not a migration: finish it first", man.Kind, man.Kind)
		}
		m.manifest = &man
		log.Printf("%s continuing the interrupted migration %s", v3Log, man.RunID)
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("read MANIFEST: %w", err)
	}

	archive := filepath.Join(hd, history.V3V2ArchiveDir)
	kind, err := v3PathKind(archive)
	if err != nil {
		return err
	}
	switch kind {
	case 2:
		m.archiveExists = true
	case 1, 3:
		return fmt.Errorf("%s is not a directory", archive)
	}
	placeholders := 0
	for i := 0; i < history.V3NumFiles; i++ {
		old := filepath.Join(hd, history.V2FileName(i))
		arc := filepath.Join(archive, history.V2FileName(i))
		oldKind, err := v3PathKind(old)
		if err != nil {
			return err
		}
		arcKind, err := v3PathKind(arc)
		if err != nil {
			return err
		}
		if oldKind == 3 || arcKind >= 2 {
			return fmt.Errorf("unexpected file type at %s or %s", old, arc)
		}
		switch {
		case oldKind == 1 && arcKind == 1:
			return fmt.Errorf("v2 file %s exists in the history directory and in %s/", history.V2FileName(i), history.V3V2ArchiveDir)
		case oldKind == 1:
			m.v2[i] = old
		case arcKind == 1:
			m.v2[i] = arc
		}
		if oldKind == 2 {
			placeholders++
		}
		if m.v2[i] != "" {
			m.v2Count++
		}
	}
	if m.v2Count != 0 && m.v2Count != history.V3NumFiles {
		return fmt.Errorf("found %d of %d v2 history files (hashdb_X.sqlite3, also looked in %s/): refusing a partial migration",
			m.v2Count, history.V3NumFiles, history.V3V2ArchiveDir)
	}
	if m.manifest == nil {
		var stray []string
		if m.archiveExists {
			stray = append(stray, history.V3V2ArchiveDir+"/")
		}
		if placeholders > 0 {
			stray = append(stray, fmt.Sprintf("%d placeholder directories hashdb_X.sqlite3/", placeholders))
		}
		for i := 0; i < history.V3NumFiles; i++ {
			for _, name := range []string{history.V3FileName(i), history.V3NewFileName(i), history.V3DoneFileName(i)} {
				if _, err := os.Lstat(filepath.Join(hd, name)); err == nil {
					stray = append(stray, name)
				} else if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
		if len(stray) > 0 {
			return fmt.Errorf("v3 or migration files without MANIFEST and VERSION: %s (not touching them)", strings.Join(stray, ", "))
		}
		return nil
	}
	// an interrupted move can leave sidecars in the old place
	moved := false
	for i, p := range m.v2 {
		if p == "" || filepath.Dir(p) != archive {
			continue
		}
		old := filepath.Join(hd, history.V2FileName(i))
		for _, suf := range v3V2Sidecars {
			ok, err := v3MoveIfExists(old+suf, p+suf)
			if err != nil {
				return err
			}
			moved = moved || ok
		}
	}
	if moved {
		if err := v3FsyncDir(archive); err != nil {
			return err
		}
		return v3FsyncDir(hd)
	}
	return nil
}

// v3MoveIfExists renames src to dst when src exists; dst must not exist
func v3MoveIfExists(src, dst string) (bool, error) {
	kind, err := v3PathKind(src)
	if err != nil || kind == 0 {
		return false, err
	}
	if kind != 1 {
		return false, fmt.Errorf("%s is not a regular file", src)
	}
	if k, err := v3PathKind(dst); err != nil {
		return false, err
	} else if k != 0 {
		return false, fmt.Errorf("cannot move %s: %s exists", src, dst)
	}
	if err := os.Rename(src, dst); err != nil {
		return false, err
	}
	return true, nil
}

// setGroups checks and sorts the group list
func (m *v3Migration) setGroups(groups []v3Group) error {
	gs := append([]v3Group(nil), groups...)
	sort.Slice(gs, func(i, j int) bool { return gs[i].ID < gs[j].ID })
	for i, g := range gs {
		if g.ID <= 0 || g.ID > math.MaxUint32 {
			return fmt.Errorf("group %q has id %d: outside 1..%d", g.Name, g.ID, uint32(math.MaxUint32))
		}
		if i > 0 && gs[i-1].ID == g.ID {
			return fmt.Errorf("group id %d listed twice", g.ID)
		}
	}
	m.groups = gs
	return nil
}

// normalizeV2 checkpoints every v2 file once (its WAL goes into the file and is removed on close),
// so the fingerprints do not change when this tool opens the files again
func (m *v3Migration) normalizeV2() error {
	for _, p := range m.v2 {
		if p == "" {
			continue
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

// fingerprint builds the source list: size and mtime of every v2 file and its -wal/-journal (by
// name, wherever it is), and per group DB its path, size, mtime, -wal and max(article_num). -shm
// holds no data and changes on every open, so it is left out.
func (m *v3Migration) fingerprint() error {
	src, err := m.buildSources()
	if err != nil {
		return err
	}
	m.sources, m.srcHash, m.groupFP, m.v2Bytes, m.grpRecs = src.text, src.hash, src.groupFP, src.v2Bytes, src.grpRecs
	return nil
}

// recheckSources refuses to publish when a source changed since pass 1 (a writer that ended
// before the holder check would otherwise be missing from the index)
func (m *v3Migration) recheckSources() error {
	src, err := m.buildSources()
	if err != nil {
		return err
	}
	if src.hash != m.srcHash {
		log.Printf("%s sources changed during the migration:", v3Log)
		v3LogSourceDiff(m.sources, src.text)
		return errors.New("v2 files or group DBs changed during the migration (a process wrote them): stop every writer " +
			"and run -v3-migrate again (the finished work is discarded)")
	}
	return nil
}

// v3Sources is the fingerprint list of the sources
type v3Sources struct {
	text    string
	hash    string
	groupFP []v3GroupFP
	v2Bytes int64
	grpRecs int64
}

func (m *v3Migration) buildSources() (v3Sources, error) {
	var src v3Sources
	var b strings.Builder
	b.WriteString("pugleaf-history v3 migration sources\n")
	for i, p := range m.v2 {
		name := history.V2FileName(i)
		if p == "" {
			fmt.Fprintf(&b, "v2 %s missing\n", name)
			continue
		}
		for _, suf := range []string{"", "-wal", "-journal"} {
			fi, err := os.Lstat(p + suf)
			if errors.Is(err, os.ErrNotExist) && suf != "" {
				continue
			}
			if err != nil {
				return src, err
			}
			if suf != "" && fi.Size() == 0 {
				continue // an empty sidecar holds nothing
			}
			fmt.Fprintf(&b, "v2 %s%s size=%d mtime=%d\n", name, suf, fi.Size(), fi.ModTime().UnixNano())
			src.v2Bytes += fi.Size()
		}
	}
	src.groupFP = make([]v3GroupFP, len(m.groups))
	for i, g := range m.groups {
		rel := g.Path
		if r, err := filepath.Rel(m.o.DataDir, g.Path); err == nil {
			rel = r
		}
		fp, err := v3GroupFingerprint(g.Path)
		if err != nil {
			return src, fmt.Errorf("group %q (%s): %w", g.Name, g.Path, err)
		}
		src.groupFP[i] = fp
		switch {
		case fp.missing:
			fmt.Fprintf(&b, "group %d %s missing\n", g.ID, rel)
		case fp.noArticles:
			fmt.Fprintf(&b, "group %d %s size=%d mtime=%d no-articles\n", g.ID, rel, fp.size, fp.mtime)
		default:
			fmt.Fprintf(&b, "group %d %s size=%d mtime=%d max=%d wal=%s\n", g.ID, rel, fp.size, fp.mtime, fp.max, fp.wal)
			if fp.max >= fp.min && fp.max > 0 {
				src.grpRecs += fp.max - fp.min + 1
			}
		}
	}
	src.text = b.String()
	sum := sha256.Sum256([]byte(src.text))
	src.hash = hex.EncodeToString(sum[:])
	return src, nil
}

// v3DSN is a SQLite URI for path (url.URL, so '?' or '%' in a path is not read as a parameter)
func v3DSN(path, query string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: query}
	return u.String()
}

// v3OpenGroupDB opens a group DB read-only
func v3OpenGroupDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", v3DSN(path, "mode=ro&_busy_timeout=30000"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func v3GroupFingerprint(path string) (v3GroupFP, error) {
	var fp v3GroupFP
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		fp.missing = true
		return fp, nil
	}
	if err != nil {
		return fp, err
	}
	if !fi.Mode().IsRegular() {
		return fp, errors.New("not a regular file")
	}
	fp.size, fp.mtime = fi.Size(), fi.ModTime().UnixNano()
	wfi, err := os.Lstat(path + "-wal")
	switch {
	case err == nil && wfi.Size() > 0: // an empty -wal (also made by a read-only open) holds nothing
		fp.wal = fmt.Sprintf("%d/%d", wfi.Size(), wfi.ModTime().UnixNano())
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return fp, err
	}
	db, err := v3OpenGroupDB(path)
	if err != nil {
		return fp, err
	}
	defer db.Close()
	var n int
	if err := database.RetryableQueryRowScan(db, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='articles'", nil, &n); err != nil {
		return fp, err
	}
	if n == 0 {
		fp.noArticles = true
		return fp, nil
	}
	var mn, mx sql.NullInt64
	if err := database.RetryableQueryRowScan(db, "SELECT MIN(article_num), MAX(article_num) FROM articles", nil, &mn, &mx); err != nil {
		return fp, err
	}
	fp.min, fp.max = mn.Int64, mx.Int64
	return fp, nil
}

// decideReuse takes salt and run id from MANIFEST (or makes new ones) and decides whether the
// finished work of the interrupted run is still valid
func (m *v3Migration) decideReuse() error {
	if m.manifest == nil {
		if _, err := rand.Read(m.salt[:]); err != nil {
			return fmt.Errorf("salt: %w", err)
		}
		var rb [3]byte
		if _, err := rand.Read(rb[:]); err != nil {
			return fmt.Errorf("run id: %w", err)
		}
		m.runID = m.o.now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(rb[:])
	} else {
		m.salt = m.manifest.Salt
		m.runID = m.manifest.RunID
		m.reuse = m.manifest.SourcesHash == m.srcHash
		old, err := os.ReadFile(filepath.Join(m.hd, history.V3SourcesFile))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read %s: %w", history.V3SourcesFile, err)
		}
		if err := m.checkV2NotLost(string(old)); err != nil {
			return err
		}
		if !m.reuse {
			log.Printf("%s the sources changed since the interrupted run: discarding its finished work (same salt)", v3Log)
			v3LogSourceDiff(string(old), m.sources)
		}
	}
	sum := sha256.Sum256(m.salt[:])
	m.saltHash = hex.EncodeToString(sum[:])
	return nil
}

// checkV2NotLost refuses when a v2 file the interrupted run listed is gone
func (m *v3Migration) checkV2NotLost(oldSources string) error {
	for _, line := range strings.Split(oldSources, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[0] != "v2" || !strings.HasPrefix(f[2], "size=") {
			continue
		}
		for i := 0; i < history.V3NumFiles; i++ {
			if f[1] == history.V2FileName(i) && m.v2[i] == "" {
				return fmt.Errorf("v2 file %s listed by the interrupted run is gone (looked in the history directory and %s/)",
					f[1], history.V3V2ArchiveDir)
			}
		}
	}
	return nil
}

// v3LogSourceDiff logs the first lines that differ between two source lists
func v3LogSourceDiff(old, cur string) {
	oldSet := map[string]bool{}
	for _, l := range strings.Split(old, "\n") {
		oldSet[l] = true
	}
	curSet := map[string]bool{}
	n := 0
	for _, l := range strings.Split(cur, "\n") {
		curSet[l] = true
		if !oldSet[l] && n < 10 {
			log.Printf("%s   now:    %s", v3Log, l)
			n++
		}
	}
	n = 0
	for _, l := range strings.Split(old, "\n") {
		if !curSet[l] && n < 10 {
			log.Printf("%s   before: %s", v3Log, l)
			n++
		}
	}
}

// v3CheckTmpDir creates -tmp if needed and refuses one that equals, contains or is inside the data
// root, the history directory or the cfg and db directories: the jobs remove their work directory
// in -tmp recursively, which must never reach the data. dataDir may be empty (tests without one).
func v3CheckTmpDir(tmp, dataDir, hd string) error {
	absT, err := filepath.Abs(tmp)
	if err != nil {
		return err
	}
	var protected []string // absolute paths, plus their resolved form where they exist
	add := func(p string) error {
		abs, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		protected = append(protected, abs)
		resolved, err := filepath.EvalSymlinks(abs)
		switch {
		case err == nil:
			protected = append(protected, resolved)
		case !errors.Is(err, os.ErrNotExist):
			return err
		}
		return nil
	}
	if err := add(hd); err != nil {
		return err
	}
	if _, err := filepath.EvalSymlinks(protected[0]); err != nil {
		return err // the history directory must exist
	}
	if dataDir != "" {
		for _, p := range []string{dataDir, filepath.Join(dataDir, "cfg"), filepath.Join(dataDir, "db")} {
			if err := add(p); err != nil {
				return err
			}
		}
	}
	within := func(p, dir string) bool {
		prefix := dir
		if !strings.HasSuffix(prefix, string(filepath.Separator)) { // "/" stays "/"
			prefix += string(filepath.Separator)
		}
		return p == dir || strings.HasPrefix(p, prefix)
	}
	check := func(t string) error {
		for _, d := range protected {
			if within(t, d) || within(d, t) {
				return fmt.Errorf("-tmp %s overlaps %s (the data root, history, cfg or db directory): use a scratch directory outside the data root and the history dataset", tmp, d)
			}
		}
		return nil
	}
	if err := check(absT); err != nil {
		return err
	}
	// the resolved path (symbolic links of the existing part) is checked before anything is
	// created, and again once -tmp exists
	partT, err := v3ResolveExisting(absT)
	if err != nil {
		return err
	}
	if err := check(partT); err != nil {
		return err
	}
	if err := os.MkdirAll(absT, 0700); err != nil {
		return fmt.Errorf("-tmp: %w", err)
	}
	realT, err := filepath.EvalSymlinks(absT)
	if err != nil {
		return err
	}
	return check(realT)
}

// v3ResolveExisting resolves the symbolic links of the longest existing ancestor of the absolute
// path p and appends the missing rest
func v3ResolveExisting(p string) (string, error) {
	rest := ""
	for {
		r, err := filepath.EvalSymlinks(p)
		if err == nil {
			return filepath.Join(r, rest), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(p, rest), nil
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// checkSpace refuses when the history or -tmp filesystem lacks the space the remaining work needs
func (m *v3Migration) checkSpace() error {
	remaining := int64(0)
	for f := 0; f < history.V3NumFiles; f++ {
		if !(m.reuse && m.doneValid(f)) {
			remaining++
		}
	}
	v2Recs := m.v2Bytes / v3V2BytesPerRecord
	newNeed := max(v2Recs, m.grpRecs) * v3NewBytesPerKey * remaining / history.V3NumFiles
	spill := (v2Recs + m.grpRecs) * v3RecSize * remaining / history.V3NumFiles
	spillNeed := spill + spill/256 // plus the largest sub-split
	if m.reuse && m.spillDoneValid() {
		spillNeed = spill / 256
	}
	log.Printf("%s estimate: ~%d v2 records, ~%d group DB records; %d of 16 files to write: new files ~%s, spill ~%s",
		v3Log, v2Recs, m.grpRecs, remaining, formatBytes(uint64(newNeed)), formatBytes(uint64(spillNeed)))
	hFree, hDev, err := v3DiskFree(m.hd)
	if err != nil {
		return fmt.Errorf("free space of %s: %w", m.hd, err)
	}
	tFree, tDev, err := v3DiskFree(m.o.TmpDir)
	if err != nil {
		return fmt.Errorf("free space of %s: %w", m.o.TmpDir, err)
	}
	if !(m.reuse && m.spillDoneValid()) {
		// a stale spill in our work directory is removed before pass 1
		stale, err := v3DirSize(m.workDir)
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
		return fmt.Errorf("not enough free space on the history filesystem (%s): need ~%s for the new files (the v2 files stay), free %s",
			m.hd, formatBytes(uint64(newNeed)), formatBytes(hFree))
	}
	if uint64(spillNeed) > tFree {
		return fmt.Errorf("not enough free space on -tmp (%s): need ~%s for the spill files, free %s",
			m.o.TmpDir, formatBytes(uint64(spillNeed)), formatBytes(tFree))
	}
	return nil
}

// writeManifest writes MANIFEST (first) and MANIFEST.sources under the init lock
func (m *v3Migration) writeManifest() error {
	unlock, err := v3LockInit(filepath.Join(m.hd, history.V3InitLockFile))
	switch {
	case errors.Is(err, errV3LockBusy):
		return fmt.Errorf("%s is locked: another process is opening the history directory", history.V3InitLockFile)
	case err != nil:
		return fmt.Errorf("%s: %w (run the tool as the owner of the history directory)", history.V3InitLockFile, err)
	}
	defer unlock()
	if _, err := os.Lstat(filepath.Join(m.hd, history.V3VersionFile)); err == nil {
		return errors.New("VERSION appeared while starting: another process initialized the directory")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := os.ReadFile(filepath.Join(m.hd, history.V3ManifestFile))
	switch {
	case err == nil && m.manifest == nil:
		return errors.New("MANIFEST appeared while starting: another process is working on the directory")
	case err == nil:
		cur, perr := history.V3ParseManifest(string(data))
		if perr != nil || cur.RunID != m.manifest.RunID || cur.Salt != m.manifest.Salt {
			return errors.New("MANIFEST changed while starting: another process is working on the directory")
		}
	case errors.Is(err, os.ErrNotExist) && m.manifest != nil:
		return errors.New("MANIFEST vanished while starting: another process is working on the directory")
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	created := m.o.now()
	if m.manifest != nil {
		created = m.manifest.Created
	}
	man := history.V3Manifest{Kind: history.V3ManifestMigrate, RunID: m.runID, Salt: m.salt, SourcesHash: m.srcHash, Created: created}
	if m.manifest == nil || m.manifest.SourcesHash != m.srcHash {
		if err := v3WriteFileAtomic(m.hd, history.V3ManifestFile, history.V3FormatManifest(man), 0600); err != nil {
			return fmt.Errorf("write MANIFEST: %w", err)
		}
	}
	if err := v3WriteFileAtomic(m.hd, history.V3SourcesFile, m.sources, 0600); err != nil {
		return fmt.Errorf("write %s: %w", history.V3SourcesFile, err)
	}
	if m.manifest == nil {
		log.Printf("%s migration %s started (MANIFEST written)", v3Log, m.runID)
	}
	return nil
}

// doneMarker is the content of hist3_X.done
func (m *v3Migration) doneMarker(f int, loc, rej int64) string {
	return fmt.Sprintf("pugleaf-history v3 done\nfile %x\nrun-id %s\nsalt-sha256 %s\nsources %s\nloc %d\nrej %d\n",
		f, m.runID, m.saltHash, m.srcHash, loc, rej)
}

// readDone parses the done marker of file f; ok only when it belongs to this run and sources
func (m *v3Migration) readDone(f int) (loc, rej int64, ok bool) {
	data, err := os.ReadFile(filepath.Join(m.hd, history.V3DoneFileName(f)))
	if err != nil {
		return 0, 0, false
	}
	kv, err := v3ParseKV(string(data), "pugleaf-history v3 done")
	if err != nil || kv["file"] != strconv.FormatInt(int64(f), 16) || kv["run-id"] != m.runID ||
		kv["salt-sha256"] != m.saltHash || kv["sources"] != m.srcHash {
		return 0, 0, false
	}
	loc, err1 := strconv.ParseInt(kv["loc"], 10, 64)
	rej, err2 := strconv.ParseInt(kv["rej"], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return loc, rej, true
}

// doneValid: the marker of file f matches and exactly one of .new / final exists without a -wal
func (m *v3Migration) doneValid(f int) bool {
	if _, _, ok := m.readDone(f); !ok {
		return false
	}
	newp := filepath.Join(m.hd, history.V3NewFileName(f))
	final := filepath.Join(m.hd, history.V3FileName(f))
	nk, err1 := v3PathKind(newp)
	fk, err2 := v3PathKind(final)
	if err1 != nil || err2 != nil {
		return false
	}
	var p string
	switch {
	case nk == 1 && fk == 0:
		p = newp
	case nk == 0 && fk == 1:
		p = final
	default:
		return false
	}
	wk, err := v3PathKind(p + "-wal")
	return err == nil && wk == 0
}

// v3ParseKV parses "header\nkey value\n..." (every key once)
func v3ParseKV(text, header string) (map[string]string, error) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if lines[0] != header {
		return nil, fmt.Errorf("not a %q file", header)
	}
	kv := map[string]string{}
	for _, l := range lines[1:] {
		k, v, _ := strings.Cut(l, " ")
		if _, dup := kv[k]; dup || k == "" {
			return nil, fmt.Errorf("line %q", l)
		}
		kv[k] = v
	}
	return kv, nil
}

// prepareOutputs keeps files with a valid done marker and removes everything else of earlier runs
func (m *v3Migration) prepareOutputs() error {
	for f := 0; f < history.V3NumFiles; f++ {
		if m.reuse && m.doneValid(f) {
			m.done[f] = true
			m.st.FilesReused++
			continue
		}
		if err := v3RemoveIfExists(filepath.Join(m.hd, history.V3DoneFileName(f))); err != nil {
			return err
		}
		if err := v3RemoveDBFiles(filepath.Join(m.hd, history.V3NewFileName(f))); err != nil {
			return err
		}
		if err := v3RemoveDBFiles(filepath.Join(m.hd, history.V3FileName(f))); err != nil {
			return err
		}
	}
	if m.st.FilesReused > 0 {
		log.Printf("%s reusing %d finished file(s) of the interrupted run", v3Log, m.st.FilesReused)
	}
	return v3FsyncDir(m.hd)
}

func (m *v3Migration) allDone() bool {
	for _, d := range m.done {
		if !d {
			return false
		}
	}
	return true
}

// v3V2Lock is an exclusive transaction on one v2 file (held until pass 3 moves it)
type v3V2Lock struct {
	path string
	db   *sql.DB
	conn *sql.Conn
}

func (m *v3Migration) lockV2(ctx context.Context) error {
	for i, p := range m.v2 {
		if p == "" {
			continue
		}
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
		m.locks[i] = &v3V2Lock{path: p, db: db, conn: conn}
	}
	return nil
}

func (l *v3V2Lock) close() error {
	_, err := l.conn.ExecContext(context.Background(), "ROLLBACK")
	if cerr := l.conn.Close(); err == nil {
		err = cerr
	}
	if cerr := l.db.Close(); err == nil {
		err = cerr
	}
	return err
}

// closeV2 ends the v2 transactions and closes the files (SQLite checkpoints on the last close)
func (m *v3Migration) closeV2() error {
	var first error
	for i, l := range m.locks {
		if l == nil {
			continue
		}
		if err := l.close(); err != nil && first == nil {
			first = fmt.Errorf("close %s: %w", l.path, err)
		}
		m.locks[i] = nil
	}
	return first
}

// spillDoneValid reports whether spill.done belongs to this run and sources
func (m *v3Migration) spillDoneValid() bool {
	kv, ok := m.readSpillDone()
	return ok && kv != nil
}

func (m *v3Migration) readSpillDone() (map[string]string, bool) {
	if m.workDir == "" {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(m.workDir, v3SpillDoneFile))
	if err != nil {
		return nil, false
	}
	kv, err := v3ParseKV(string(data), "pugleaf-history v3 spill")
	if err != nil || kv["run-id"] != m.runID || kv["salt-sha256"] != m.saltHash || kv["sources"] != m.srcHash ||
		kv["history"] != m.root || (kv["levels"] != "1" && kv["levels"] != "2") {
		return nil, false
	}
	return kv, true
}

// preparePass1 reuses a finished spill of this run and sources, or runs pass 1
func (m *v3Migration) preparePass1(ctx context.Context) error {
	if kv, ok := m.readSpillDone(); m.reuse && ok {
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
			for _, c := range m.st.v3Pass1Counters() {
				*c.p, _ = strconv.ParseInt(kv["c."+c.name], 10, 64)
			}
			m.levels = levels
			m.st.Levels = levels
			m.st.SpillReused = true
			log.Printf("%s reusing the spill files of the interrupted run (%d records)", v3Log, m.st.SpillRecords)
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
	m.st.Levels = m.levels
	return m.pass1(ctx)
}

// spillPlan decides the spill of a new pass 1 before MANIFEST is written: 4096 spill files in
// one level when RLIMIT_NOFILE allows them all open (raising the soft limit), else 256 files split
// into 16 each in pass 2, with as many of them open at once as the limit leaves room for; a limit
// that leaves no room refuses here (v3SpillOpenBudget)
func (m *v3Migration) spillPlan() error {
	if !m.o.forceTwoLevel {
		if avail, _, _, _ := v3SpillRoom(4096); avail >= 4096 {
			m.planLevels, m.maxOpen = 1, 4096
			return nil
		}
		log.Printf("%s RLIMIT_NOFILE does not allow 4096 open spill files: spilling in two levels (256 files, then 16 each)", v3Log)
	}
	n, err := v3SpillOpenBudget(256)
	if err != nil {
		return err
	}
	m.planLevels, m.maxOpen = 2, n
	return nil
}

// v3LockWorkDir takes the non-blocking exclusive flock on <tmp>/<name>.lock for a whole job, so
// two jobs of one kind (on different history directories) never share a work directory
func v3LockWorkDir(tmpDir, name string) (unlock func(), err error) {
	path := filepath.Join(tmpDir, name+".lock")
	unlock, err = v3LockInit(path)
	switch {
	case errors.Is(err, errV3LockBusy):
		return nil, fmt.Errorf("-tmp %s is in use by another history-rebuild job (%s is locked): wait for it to end or give another -tmp", tmpDir, path)
	case err != nil:
		return nil, fmt.Errorf("-tmp lock %s: %w", path, err)
	}
	return unlock, nil
}

// v3HistoryRoot is the identity of a history directory in a work directory: its absolute path
// with symbolic links resolved
func v3HistoryRoot(hd string) (string, error) {
	abs, err := filepath.Abs(hd)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("history directory: %w", err)
	}
	return resolved, nil
}

// v3CheckWorkDir refuses a work directory that a job on another history directory made (its
// owner file names that directory): it may hold the spill of that job's interrupted run, which
// is neither read nor removed. A non-empty directory without an owner file was not made by this
// tool (or by a version without owner files) and is refused too: the jobs remove their work
// directory recursively. An empty one (a job stopped between mkdir and the owner file) may go.
func v3CheckWorkDir(workDir, root string) error {
	k, err := v3PathKind(workDir)
	switch {
	case err != nil:
		return err
	case k == 0:
		return nil
	case k != 2:
		return fmt.Errorf("%s exists and is not a directory", workDir)
	}
	data, err := os.ReadFile(filepath.Join(workDir, v3WorkOwnerFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		ents, rerr := os.ReadDir(workDir)
		if rerr != nil {
			return fmt.Errorf("work directory %s: %w", workDir, rerr)
		}
		if len(ents) == 0 {
			return nil
		}
		return fmt.Errorf("%s exists without the owner file %s of history-rebuild: not removing it; give another -tmp, or remove the directory by hand when nothing in it is needed", workDir, v3WorkOwnerFile)
	case err != nil:
		return fmt.Errorf("work directory %s: %w", workDir, err)
	}
	kv, err := v3ParseKV(string(data), "pugleaf-history v3 work")
	if err != nil {
		return fmt.Errorf("work directory %s: unreadable %s (%v): remove the directory by hand when no job uses it", workDir, v3WorkOwnerFile, err)
	}
	if kv["history"] != root {
		return fmt.Errorf("work directory %s belongs to a job on another history directory (%s), perhaps an interrupted one that can still continue: "+
			"give another -tmp, or remove the directory by hand when that job is abandoned", workDir, kv["history"])
	}
	return nil
}

// v3NewWorkDir replaces the work directory (an earlier one of this history directory is removed,
// one of another is refused, v3CheckWorkDir) by an empty one with the owner file
func v3NewWorkDir(workDir, root string) error {
	if err := v3CheckWorkDir(workDir, root); err != nil {
		return err
	}
	if err := os.RemoveAll(workDir); err != nil {
		return err
	}
	if err := os.MkdirAll(workDir, 0700); err != nil {
		return err
	}
	return v3WriteFileAtomic(workDir, v3WorkOwnerFile, "pugleaf-history v3 work\nhistory "+root+"\n", 0600)
}

// pass3 moves the v2 files away, leaves placeholders, publishes the new files and writes VERSION
func (m *v3Migration) pass3() error {
	hd := m.hd
	if err := m.closeV2(); err != nil {
		return err
	}
	archive := filepath.Join(hd, history.V3V2ArchiveDir)
	if err := os.MkdirAll(archive, 0755); err != nil {
		return err
	}
	if err := v3Fence(hd); err != nil {
		return err
	}
	if m.o.crashAt == "pass3-moved" {
		return errV3SimulatedCrash
	}
	if err := v3Placeholders(hd); err != nil {
		return err
	}
	if err := v3FsyncDir(archive); err != nil {
		return err
	}
	if err := v3FsyncDir(hd); err != nil {
		return err
	}
	for f := 0; f < history.V3NumFiles; f++ {
		loc, rej, ok := m.readDone(f)
		if !ok {
			return fmt.Errorf("done marker of %s missing or stale before publishing", history.V3FileName(f))
		}
		m.st.TotalLocRows += loc
		m.st.TotalRejRows += rej
		newp := filepath.Join(hd, history.V3NewFileName(f))
		final := filepath.Join(hd, history.V3FileName(f))
		nk, err := v3PathKind(newp)
		if err != nil {
			return err
		}
		fk, err := v3PathKind(final)
		if err != nil {
			return err
		}
		switch {
		case nk == 1 && fk == 0:
			if err := os.Rename(newp, final); err != nil {
				return err
			}
		case nk == 0 && fk == 1:
		default:
			return fmt.Errorf("%s: want exactly one of %s and %s", history.V3FileName(f), history.V3NewFileName(f), history.V3FileName(f))
		}
		fi, err := os.Stat(final)
		if err != nil {
			return err
		}
		m.st.BytesV3 += fi.Size()
	}
	if err := v3FsyncDir(hd); err != nil {
		return err
	}
	if m.o.crashAt == "pass3-renamed" {
		return errV3SimulatedCrash
	}
	// a v2 rebuild.committed would make the first v3 top-up skip groups up to its name; the
	// migration merged every group DB row, so the top-up starts with the first group
	if err := removeRebuildProgress(hd); err != nil {
		return err
	}
	v := history.V3Version{Format: history.V3FormatVersion, Files: history.V3NumFiles, Salt: m.salt, Created: m.o.now()}
	if err := v3WriteFileAtomic(hd, history.V3VersionFile, history.V3FormatVersionFile(v), 0600); err != nil {
		return fmt.Errorf("write VERSION: %w", err)
	}
	log.Printf("%s VERSION written: the history directory is v3", v3Log)
	if m.o.crashAt == "pass3-version" {
		return errV3SimulatedCrash
	}
	if err := v3RemoveLeftovers(hd); err != nil {
		return err
	}
	if err := os.RemoveAll(m.workDir); err != nil {
		return fmt.Errorf("remove %s: %w", m.workDir, err)
	}
	return nil
}

// v3Fence moves every v2 file (and sidecar) still in the old place into v2-pre-migration/
func v3Fence(hd string) error {
	archive := filepath.Join(hd, history.V3V2ArchiveDir)
	for i := 0; i < history.V3NumFiles; i++ {
		old := filepath.Join(hd, history.V2FileName(i))
		dst := filepath.Join(archive, history.V2FileName(i))
		kind, err := v3PathKind(old)
		if err != nil {
			return err
		}
		if kind == 1 {
			if _, err := v3MoveIfExists(old, dst); err != nil {
				return err
			}
		}
		for _, suf := range v3V2Sidecars {
			if _, err := v3MoveIfExists(old+suf, dst+suf); err != nil {
				return err
			}
		}
	}
	return nil
}

// v3Placeholders creates a directory under every old v2 file name, so an old binary fails loudly
func v3Placeholders(hd string) error {
	for i := 0; i < history.V3NumFiles; i++ {
		old := filepath.Join(hd, history.V2FileName(i))
		kind, err := v3PathKind(old)
		if err != nil {
			return err
		}
		switch kind {
		case 0:
			if err := os.Mkdir(old, 0755); err != nil {
				return err
			}
		case 2:
		default:
			return fmt.Errorf("%s exists and is not a placeholder directory", old)
		}
	}
	return nil
}

// v3RemoveLeftovers removes MANIFEST.sources, done markers, .new leftovers and MANIFEST (last)
func v3RemoveLeftovers(hd string) error {
	if err := v3RemoveIfExists(filepath.Join(hd, history.V3SourcesFile)); err != nil {
		return err
	}
	for f := 0; f < history.V3NumFiles; f++ {
		if err := v3RemoveIfExists(filepath.Join(hd, history.V3DoneFileName(f))); err != nil {
			return err
		}
		if err := v3RemoveDBFiles(filepath.Join(hd, history.V3NewFileName(f))); err != nil {
			return err
		}
	}
	if err := v3RemoveIfExists(filepath.Join(hd, history.V3ManifestFile)); err != nil {
		return err
	}
	return v3FsyncDir(hd)
}

// v3FinishAfterVersion: VERSION exists. Complete a missing fence, remove leftovers, report done.
func v3FinishAfterVersion(o *v3MigrateOptions) error {
	hd := o.HistoryDir
	data, err := os.ReadFile(filepath.Join(hd, history.V3VersionFile))
	if err != nil {
		return fmt.Errorf("read VERSION: %w", err)
	}
	if _, err := history.V3ParseVersionFile(string(data)); err != nil {
		return history.V3SafeErr("VERSION", err)
	}
	// a MANIFEST next to VERSION may belong to another job (kind=rebuild): touch nothing then
	mdata, err := os.ReadFile(filepath.Join(hd, history.V3ManifestFile))
	switch {
	case err == nil:
		man, perr := history.V3ParseManifest(string(mdata))
		if perr != nil {
			return fmt.Errorf("VERSION present and MANIFEST unreadable (%v): not touching anything", history.V3SafeErr("MANIFEST", perr))
		}
		switch man.Kind {
		case history.V3ManifestMigrate:
		case history.V3ManifestInit:
			// an init that wrote VERSION and stopped before removing MANIFEST: removed when its
			// salt is the salt of VERSION and all 16 files exist, else refused
			if err := v3RemoveInitLeftover(hd, false); err != nil {
				return err
			}
		default:
			return fmt.Errorf("VERSION present and MANIFEST kind=%s: an unfinished %s, not touching anything", man.Kind, man.Kind)
		}
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("read MANIFEST: %w", err)
	}
	if err := v3CheckHolders(o.DataDir, hd, "cleanup"); err != nil {
		return err
	}
	for f := 0; f < history.V3NumFiles; f++ {
		if k, err := v3PathKind(filepath.Join(hd, history.V3FileName(f))); err != nil {
			return err
		} else if k != 1 {
			return fmt.Errorf("VERSION present but %s is missing: not touching anything", history.V3FileName(f))
		}
	}
	archive := filepath.Join(hd, history.V3V2ArchiveDir)
	fence := false
	if k, err := v3PathKind(archive); err != nil {
		return err
	} else if k == 2 {
		fence = true
	}
	for i := 0; i < history.V3NumFiles && !fence; i++ {
		old := filepath.Join(hd, history.V2FileName(i))
		for _, suf := range append([]string{""}, v3V2Sidecars...) {
			if k, err := v3PathKind(old + suf); err != nil {
				return err
			} else if k != 0 {
				fence = true
			}
		}
	}
	if fence {
		if err := os.MkdirAll(archive, 0755); err != nil {
			return err
		}
		if err := v3Fence(hd); err != nil {
			return err
		}
		if err := v3Placeholders(hd); err != nil {
			return err
		}
		if err := v3FsyncDir(archive); err != nil {
			return err
		}
		if err := v3FsyncDir(hd); err != nil {
			return err
		}
	}
	if err := v3RemoveLeftovers(hd); err != nil {
		return err
	}
	if o.TmpDir != "" {
		if err := v3RemoveOwnWorkDir(o.TmpDir, v3WorkDirName, hd); err != nil {
			return err
		}
	}
	log.Printf("%s VERSION present: the history directory is already v3 (fence checked, leftovers removed)", v3Log)
	return nil
}

// v3RemoveOwnWorkDir removes the work directory <tmp>/<name> of a finished job on history
// directory hd, under the -tmp lock; one that another job uses or that belongs to another history
// directory is left alone (logged)
func v3RemoveOwnWorkDir(tmpDir, name, hd string) error {
	workDir := filepath.Join(tmpDir, name)
	if k, err := v3PathKind(workDir); err != nil || k == 0 {
		return err
	}
	unlock, err := v3LockWorkDir(tmpDir, name)
	if err != nil {
		log.Printf("%s leaving %s: %v", v3Log, workDir, err)
		return nil
	}
	defer unlock()
	root, err := v3HistoryRoot(hd)
	if err != nil {
		return err
	}
	if err := v3CheckWorkDir(workDir, root); err != nil {
		log.Printf("%s leaving %s: %v", v3Log, workDir, err)
		return nil
	}
	return os.RemoveAll(workDir)
}

// v3WriteFileAtomic writes dir/name with mode perm: temp file, fsync, rename, directory fsync
func v3WriteFileAtomic(dir, name, content string, perm os.FileMode) error {
	final := filepath.Join(dir, name)
	tmp := final + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	err = f.Chmod(perm) // before the write: an old temp file keeps its mode through O_TRUNC
	if err == nil {
		_, err = f.WriteString(content)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, final)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return v3FsyncDir(dir)
}

func v3FsyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("fsync %s: %w", dir, err)
	}
	return nil
}

func v3FsyncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func v3RemoveIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// v3RemoveDBFiles removes a SQLite file and its sidecars
func v3RemoveDBFiles(path string) error {
	for _, suf := range []string{"", "-wal", "-shm", "-journal"} {
		if err := v3RemoveIfExists(path + suf); err != nil {
			return err
		}
	}
	return nil
}

// v3ParseBytes parses a size like 1073741824, 512M, 1G or 1GiB (binary units)
func v3ParseBytes(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	s = strings.TrimSuffix(strings.TrimSuffix(s, "IB"), "B")
	mult := int64(1)
	if n := len(s); n > 0 {
		switch s[n-1] {
		case 'K':
			mult = 1 << 10
		case 'M':
			mult = 1 << 20
		case 'G':
			mult = 1 << 30
		case 'T':
			mult = 1 << 40
		}
		if mult > 1 {
			s = s[:n-1]
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 || v > math.MaxInt64/mult {
		return 0, fmt.Errorf("bad size %q", s)
	}
	return v * mult, nil
}

// print writes the final summary (the salt is never printed)
func (s *v3MigrateStats) print(err error) {
	if s == nil {
		return
	}
	state := "Complete"
	switch {
	case s.AlreadyV3 && err == nil:
		state = "Already v3"
	case err != nil:
		state = "Stopped"
	}
	fmt.Printf("\nHistory v3 migration %s\n", state)
	fmt.Printf("=====================================\n")
	if s.AlreadyV3 {
		return
	}
	reused := ""
	if s.SpillReused {
		reused = " (spill of the interrupted run)"
	}
	fmt.Printf("v2 rows:             %d%s\n", s.V2Rows, reused)
	fmt.Printf("  tokens:            %d locations, %d rejects, %d bad tokens, %d duplicate group tokens (first kept)\n",
		s.V2Tokens, s.V2Rejects, s.V2BadTokens, s.V2DupTokens)
	fmt.Printf("  without token:     %d (kept as rejects of day %d), %d empty message-ids skipped\n",
		s.V2EmptyRows, s.MigrationDay, s.V2EmptyIDs)
	fmt.Printf("group DBs:           %d scanned, %d without file or articles table\n", s.GroupsScanned, s.GroupsMissing)
	fmt.Printf("  rows:              %d, %d empty message-ids skipped\n", s.GroupRows, s.GroupEmptyIDs)
	fmt.Printf("spill records:       %d (levels %d)\n", s.SpillRecords, s.Levels)
	if s.SpillOpenMax > 0 {
		fmt.Printf("  open at once:      at most %d spill files (RLIMIT_NOFILE)\n", s.SpillOpenMax)
	}
	fmt.Printf("files reused:        %d of %d\n", s.FilesReused, history.V3NumFiles)
	fmt.Printf("written by this run: %d loc rows, %d rej rows (%d rejects dropped: key has locations)\n",
		s.LocRows, s.RejRows, s.RejectsDropped)
	fmt.Printf("  from group DBs:    %d locations added, %d numbers filled, %d numbers changed, %d number conflicts (larger kept)\n",
		s.LocsAdded, s.NumsFilled, s.NumsChanged, s.NumConflicts)
	fmt.Printf("  shared keys:       %d (different message-ids with one key: locations merged)\n", s.SharedKeys)
	fmt.Printf("  sub-splits:        %d, streamed keys: %d\n", s.SubSplits, s.StreamedKeys)
	if s.Done {
		fmt.Printf("v3 index:            %d loc rows, %d rej rows, %s in %d files\n",
			s.TotalLocRows, s.TotalRejRows, formatBytes(uint64(s.BytesV3)), history.V3NumFiles)
	}
	fmt.Printf("time:                %v\n", time.Since(s.Start).Truncate(time.Second))
	if err != nil {
		fmt.Println("Re-run history-rebuild -v3-migrate with the same -data and -tmp to continue.")
	}
}

// v3DirSize is the size of the regular files below dir (0 when dir does not exist)
func v3DirSize(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type().IsRegular() {
			fi, err := d.Info()
			if err != nil {
				return err
			}
			n += fi.Size()
		}
		return nil
	})
	return n, err
}
