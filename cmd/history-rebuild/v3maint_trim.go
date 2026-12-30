package main

// -trim and -validate-only in v3 mode (plan history-v3 section 9). The index holds keys, not
// message-ids, so both work on key sets, never on article numbers alone:
//
//  1. One pass over all loc rows of the 16 files, read in key ranges with short read
//     transactions, writes every location as a (group, key, number) record into one of 256
//     spill files by group id (several groups per file, not one file per group).
//  2. Per spill file the records are sorted by (group, key) (externally when the file is larger
//     than -mem); per group the group DB is read in full (message_id -> salted key) and sorted
//     the same way; then both sorted lists are merged.
//
// Group handling as v2 (resolveTrimGroup, checkTrimPaths): a group whose group DB file is
// missing or unreadable, or holds no article although the main DB counts some, is skipped (its
// locations are kept, reported); a group DB scan that fails
// midway aborts that group (locations kept, counted as an error); the locations of a group id
// missing from the main DB are removed. -trim removes a location only when its key is absent from
// a fully read group DB (History.RemoveLocationByKey through the writer); number-0 and
// stale-number locations of articles the group DB still holds are kept. -validate-only reports
// missing, wrong-number and unknown-number locations and writes nothing.
//
// A v4 index works the same way. It holds fewer key bits, so the keys of the group DB rows are
// cut to those bits (mask) before the comparison.
//
// -trim is offline (round-0 review finding D): it refuses while another process holds a history,
// group DB or main DB file (Linux /proc, at the start and again after the index pass, before the
// first removal is queued), and it refuses without -force when group ids of the index are missing
// from the main DB (a wrong or older main DB would make it remove every location of those groups).
//
// Caveat (as expire-news history_trim.go): an importer can store a message-id again (a restore,
// a re-import after renumbering) without consulting the history. When that happens in a group
// after its group DB scan and before the removal is committed, the location the importer relies
// on is removed. The holder checks refuse while such a process runs (where /proc is available);
// a top-up (history-rebuild without a mode flag) re-adds such locations.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
)

const (
	v3TrimWorkDir = "pugleaf-v3-trim" // our directory inside -tmp
	v3TrimBuckets = 256
)

// v3KeyRemover is the part of *history.History -trim uses in v3 mode (tests pass a recorder)
type v3KeyRemover interface {
	RemoveLocationByKey(k, groupID, articleNum int64) error
}

// v3TrimOptions are the settings of runV3Trim
type v3TrimOptions struct {
	Remote     *history.RemoteReader
	DataDir    string
	HistoryDir string
	TmpDir     string
	MemBytes   int64
	Validate   bool
	Verbose    bool
	ChunkRows  int // rows per key range / group DB range (0 = v3ChunkRows)
	// Force: -trim removes the locations of group ids missing from the main DB also when there
	// are any (checkGoneGroups); without it such a run refuses
	Force bool

	scanHook       func(gid, row int64) error // tests: called for every group DB row
	beforeRemovals func()                     // tests: called after the index pass, before the second holder check
}

// v3TrimStats are the counters of one -trim or -validate-only run in v3 mode
type v3TrimStats struct {
	Validate      bool
	V4            bool  // a v4 index
	RowsScanned   int64 // loc rows of the index
	LocsScanned   int64 // locations of the index
	RejRows       int64 // remembered rejects (no location: left to the reject prune)
	BadRows       int64 // loc rows whose blob does not decode (kept)
	GroupsChecked int64 // group DBs read in full
	GroupsSkipped int64 // in the main DB, group DB missing, unreadable or unexpectedly empty: locations kept
	GroupsAborted int64 // group DB scan failed midway: locations kept
	GroupsMissing int64 // group id not in the main DB: locations removed
	GroupsNoFile  int64 // validate: group without locations in the index and without a group DB file
	KeptLocs      int64 // locations of skipped or aborted groups
	GroupArticles int64 // group DB rows read
	Found         int64 // index location whose article the group DB holds
	NoNumber      int64 // ... with article number 0 in the index
	WrongNumber   int64 // ... with another article number in the index
	Stale         int64 // index location whose article is gone from a fully read group DB
	GoneGroupLocs int64 // locations of group ids missing from the main DB
	Missing       int64 // validate: group DB article whose key is not in the index
	NotInEntry    int64 // validate: key in the index, but not with this group (or only as a reject)
	Removed       int64 // trim: removals queued
	Errors        int64
	StartTime     time.Time
	EndTime       time.Time
}

// v3Trim is the state of one run
type v3Trim struct {
	o       *v3TrimOptions
	ctx     context.Context
	db      *database.Database
	rm      v3KeyRemover
	st      *v3TrimStats
	hx      *v3Hasher
	workDir string
	runDir  string
	seq     int
	memRecs int
	cache   map[int64]*trimGroupInfo
	lookup  [history.V3NumFiles]*sql.Stmt // validate: point lookups
	ro      [history.V3NumFiles]*sql.DB
	printed int
	logged  int
	gids    map[int64]struct{} // group ids of the index (index pass)
	v4      interface {
		Close() error
		KeyMask(int) int64
		LookupLocations(int64) ([]history.Location, bool, error)
		Locations(int, func(int64, int64, int64) error) (int64, error)
	} // v4 index (nil = v3); as lookup and ro, open until the removals start
	isV4 bool
	mask [history.V3NumFiles]int64 // key bits the index holds
}

// v3KeyChecker is implemented by *history.History: the salt of the open index
type v3KeyChecker interface {
	KeyOf(messageID string) (int64, bool)
}

// runV3Trim runs -trim (rm != nil) or -validate-only (o.Validate) on a v3 history directory.
// db is the main DB (groups are resolved there). The removals are queued on rm; the caller
// closes it to commit them.
func runV3Trim(ctx context.Context, o *v3TrimOptions, db *database.Database, rm v3KeyRemover) (*v3TrimStats, error) {
	st := &v3TrimStats{Validate: o.Validate, StartTime: time.Now()}
	if !o.Validate && rm == nil {
		return st, errors.New("-trim without a history index to remove from")
	}
	var ver *history.V3Version
	var err error
	if o.Remote != nil {
		ver = &history.V3Version{Salt: [history.V3SaltSize]byte(o.Remote.Salt), BucketSize: history.V4DefaultBucketSize}
	} else {
		ver, err = readIndexVersion(o.HistoryDir)
	}
	if err != nil {
		return st, err
	}
	if ver == nil {
		return st, fmt.Errorf("%s holds no VERSION: not a v3 or v4 history directory", o.HistoryDir)
	}
	if kc, ok := rm.(v3KeyChecker); ok && rm != nil {
		const probe = "<history-rebuild.salt-check@invalid>"
		if k, ok := kc.KeyOf(probe); !ok || k != history.V3Key(ver.Salt[:], probe) {
			return st, errors.New("the open history index is not the index of VERSION (other salt or v2)")
		}
	}
	if !o.Validate {
		if err := v3CheckHolders(o.DataDir, o.HistoryDir, "start"); err != nil {
			return st, err
		}
	}
	if o.TmpDir == "" {
		return st, errors.New("-trim and -validate-only in v3 mode need -tmp DIR (a scratch directory outside the history dataset for the spill files)")
	}
	if err := v3CheckTmpDir(o.TmpDir, o.DataDir, o.HistoryDir); err != nil {
		return st, err
	}
	st.V4 = ver.IsV4()
	unlock, err := v3LockInit(filepath.Join(o.TmpDir, v3TrimWorkDir+".lock"))
	switch {
	case errors.Is(err, errV3LockBusy):
		return st, fmt.Errorf("another -trim or -validate-only uses -tmp %s", o.TmpDir)
	case err != nil:
		return st, fmt.Errorf("-tmp lock: %w", err)
	}
	defer unlock()
	t := &v3Trim{
		o:       o,
		ctx:     ctx,
		db:      db,
		rm:      rm,
		st:      st,
		hx:      newV3Hasher(ver.Salt[:]),
		workDir: filepath.Join(o.TmpDir, v3TrimWorkDir),
		cache:   map[int64]*trimGroupInfo{},
		gids:    map[int64]struct{}{},
		isV4:    ver.IsV4(),
	}
	// two sorts can hold records at once (a spill file and a group DB)
	t.memRecs = int(max(o.MemBytes/2/v3TrimRecSize, 1))
	if err := t.checkSpace(); err != nil {
		return st, err
	}
	// the work directory is replaced only when it is one of this tool's (owner file) for this
	// history directory, or empty: never an unidentified directory (v3CheckWorkDir)
	root := ""
	if o.Remote != nil {
		root = "v5-" + o.Remote.ID
	} else {
		root, err = v3HistoryRoot(o.HistoryDir)
	}
	if err != nil {
		return st, err
	}
	if err := v3NewWorkDir(t.workDir, root); err != nil {
		return st, err
	}
	t.runDir = filepath.Join(t.workDir, "runs")
	if err := os.MkdirAll(t.runDir, 0700); err != nil {
		return st, err
	}
	defer func() {
		t.closeRO()
		if err := os.RemoveAll(t.workDir); err != nil {
			log.Printf("%s remove %s: %v", v3Log, t.workDir, err)
		}
	}()
	for f := range t.mask {
		t.mask[f] = -1
	}
	if t.isV4 {
		if o.Remote != nil {
			t.v4 = o.Remote
		} else if t.v4, err = history.OpenV4Reader(o.HistoryDir); err != nil {
			return st, err
		}
		for f := range t.mask {
			t.mask[f] = t.v4.KeyMask(f)
		}
	}
	if err := t.spillIndex(); err != nil {
		return st, err
	}
	if err := t.checkSortSpace(); err != nil {
		return st, err
	}
	if !o.Validate {
		t.closeRO() // trim needs no point lookups
		if o.beforeRemovals != nil {
			o.beforeRemovals()
		}
		// again: a process that started during the index pass would write beside the removals
		if err := v3CheckHolders(o.DataDir, o.HistoryDir, "before removals"); err != nil {
			return st, err
		}
		if err := t.checkGoneGroups(); err != nil {
			return st, err
		}
	}
	if err := t.groups(); err != nil {
		return st, err
	}
	return st, nil
}

func (t *v3Trim) prefix() string {
	if t.o.Validate {
		return "[VALIDATE]"
	}
	return "[TRIM]"
}

func (t *v3Trim) closeRO() {
	if t.v4 != nil {
		if err := t.v4.Close(); err != nil {
			log.Printf("%s close the v4 index: %v", t.prefix(), err)
		}
		t.v4 = nil
	}
	for i := range t.ro {
		if t.lookup[i] != nil {
			_ = t.lookup[i].Close()
			t.lookup[i] = nil
		}
		if t.ro[i] != nil {
			_ = t.ro[i].Close()
			t.ro[i] = nil
		}
	}
}

// checkGoneGroups refuses -trim (unless -force) when group ids of the index are missing from the
// main DB: every location of such a group would be removed, which is right after the group was
// deleted but wrong with a wrong or older main DB (-data of another instance, a restored backup).
// The count and the first ids are printed either way.
func (t *v3Trim) checkGoneGroups() error {
	groups, err := t.db.MainDBGetAllNewsgroups()
	if err != nil {
		return fmt.Errorf("list newsgroups: %w", err)
	}
	known := make(map[int64]struct{}, len(groups))
	for _, g := range groups {
		known[g.ID] = struct{}{}
	}
	var missing []int64
	for gid := range t.gids {
		if _, ok := known[gid]; !ok {
			missing = append(missing, gid)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	shown := fmt.Sprint(missing[:min(len(missing), 20)])
	if len(missing) > 20 {
		shown += fmt.Sprintf(" and %d more", len(missing)-20)
	}
	if t.o.Force {
		log.Printf("%s %d of the %d group ids of the index are not in the main DB (%s): -force given, their locations are removed",
			t.prefix(), len(missing), len(t.gids), shown)
		return nil
	}
	return fmt.Errorf("%d of the %d group ids of the index are not in the main DB (%s): -trim would remove every location of these groups. "+
		"Check that -data names the main DB of this history index; when these groups were deleted on purpose, run again with -force",
		len(missing), len(t.gids), shown)
}

func v3TrimSpillName(b int) string { return fmt.Sprintf("g%02x.spill", b) }

// v3TrimBytesPerLoc estimates the locations from the size of the hist3 files: a loc row is
// ~22 bytes with ~1.3 locations, so one location per 16 bytes is on the safe side
const v3TrimBytesPerLoc = 16

// checkSpace refuses when -tmp lacks the room for the spill files (24 bytes per location,
// estimated from the hist3 file sizes minus their free pages) plus an eighth for the sorted runs of the largest spill
// file and of a group DB; it warns when -tmp shares a filesystem with the group DBs or the
// history (the services write there)
func (t *v3Trim) checkSpace() error {
	bytes, spill, need := trimEstimate(t.o.HistoryDir, t.o.Remote)
	free, tdev, err := v3MaintDiskFree(t.o.TmpDir)
	if err != nil {
		return fmt.Errorf("free space of -tmp %s: %w", t.o.TmpDir, err)
	}
	stale, err := v3DirSize(t.workDir) // a stale work directory is removed first
	if err != nil {
		return err
	}
	free += uint64(stale)
	log.Printf("%s estimate: ~%d locations in %s of index files: spill ~%s, -tmp free %s", t.prefix(), bytes/v3TrimBytesPerLoc,
		formatBytes(uint64(bytes)), formatBytes(need), formatBytes(free))
	if need > free {
		return fmt.Errorf("not enough free space on -tmp (%s): need ~%s (spill %s + sorted runs), free %s",
			t.o.TmpDir, formatBytes(need), formatBytes(uint64(spill)), formatBytes(free))
	}
	for _, d := range []struct{ what, path string }{
		{"the group DBs", filepath.Join(t.o.DataDir, "db")},
		{"the history directory", t.o.HistoryDir},
	} {
		if _, dev, err := v3MaintDiskFree(d.path); err == nil && dev == tdev {
			log.Printf("%s WARNING: -tmp %s is on the filesystem of %s (%s): the spill competes with the services for its space; a scratch filesystem of its own is better",
				t.prefix(), t.o.TmpDir, d.what, d.path)
		}
	}
	return nil
}

func trimEstimate(hd string, r *history.RemoteReader) (int64, int64, uint64) {
	if r == nil {
		return v3TrimSpillEstimate(hd)
	}
	spill := r.Entries * v3TrimRecSize
	return r.Entries * v3TrimBytesPerLoc, spill, uint64(spill + spill/8)
}

// v3TrimSpillEstimate estimates the -tmp space of a v3 -trim/-validate-only: the bytes of
// rows in the hist3 files (sizes and -wal minus their free pages), the spill (24 bytes per
// location, one location per 16 bytes) and the need (spill plus an eighth for the sorted
// runs). A variable: tests fake it.
var v3TrimSpillEstimate = func(hd string) (bytes, spill int64, need uint64) {
	if ver, err := readIndexVersion(hd); err == nil && ver != nil && ver.IsV4() {
		if r, err := history.OpenV4Reader(hd); err == nil { // an error comes again when the index is read
			n := r.Entries()
			_ = r.Close()
			bytes, spill = n*v3TrimBytesPerLoc, n*v3TrimRecSize
		}
		return bytes, spill, uint64(spill + spill/8)
	}
	for f := 0; f < history.V3NumFiles; f++ {
		p := filepath.Join(hd, history.V3FileName(f))
		for _, suf := range []string{"", "-wal"} {
			if fi, err := os.Stat(p + suf); err == nil {
				bytes += fi.Size()
			}
		}
		bytes -= v3FreeBytes(p) // pages freed by expiry or trims hold no rows
	}
	bytes = max(bytes, 0)
	spill = bytes / v3TrimBytesPerLoc * v3TrimRecSize
	return bytes, spill, uint64(spill + spill/8)
}

// v3TrimRAMTmpMax is the largest spill estimate a v3 -trim/-validate-only puts into the default
// temp directory ($TMPDIR, often a tmpfs in RAM) or into a -tmp on a tmpfs; above it -tmp must
// name a directory on a disk filesystem
const v3TrimRAMTmpMax = 1 << 30

// v3IsTmpfsFn tells whether path is on a tmpfs (tests fake it)
var v3IsTmpfsFn = v3IsTmpfs

// v3TrimTmpDir picks the spill directory: -tmp when given (refused when it is a tmpfs and the
// estimate is above v3TrimRAMTmpMax), else a new private directory in $TMPDIR, only when the
// estimate is at most v3TrimRAMTmpMax. cleanup removes a directory made here.
func v3TrimTmpDir(tmpDir, dataDir, hd string) (dir string, cleanup func(), err error) {
	return trimTmp(tmpDir, dataDir, hd, nil)
}
func trimTmp(tmpDir, dataDir, hd string, r *history.RemoteReader) (dir string, cleanup func(), err error) {
	_, _, need := trimEstimate(hd, r)
	advice := "give -tmp DIR outside the history dataset (not a tmpfs)"
	if tmpDir == "" {
		if need > v3TrimRAMTmpMax {
			return "", nil, fmt.Errorf("no -tmp given and the spill needs ~%s, more than the %s allowed in the default temp directory (often a tmpfs in RAM): %s",
				formatBytes(need), formatBytes(v3TrimRAMTmpMax), advice)
		}
		d, err := os.MkdirTemp("", "history-rebuild-")
		if err != nil {
			return "", nil, fmt.Errorf("no -tmp given and no temp directory: %w", err)
		}
		log.Printf("%s no -tmp given: spill files (~%s) go to %s", v3Log, formatBytes(need), d)
		return d, func() {
			if err := os.RemoveAll(d); err != nil {
				log.Printf("%s remove %s: %v", v3Log, d, err)
			}
		}, nil
	}
	if err := v3CheckTmpDir(tmpDir, dataDir, hd); err != nil {
		return "", nil, err
	}
	if need > v3TrimRAMTmpMax {
		tmpfs, err := v3IsTmpfsFn(tmpDir)
		if err != nil {
			return "", nil, fmt.Errorf("-tmp %s: %w", tmpDir, err)
		}
		if tmpfs {
			return "", nil, fmt.Errorf("-tmp %s is a tmpfs (RAM) and the spill needs ~%s, more than %s: %s",
				tmpDir, formatBytes(need), formatBytes(v3TrimRAMTmpMax), advice)
		}
	}
	return tmpDir, func() {}, nil
}

// v3FreeBytes is the size of the free pages of a v3 file (freelist_count x page_size, read-only;
// 0 when the file cannot be read: the index pass reports that)
func v3FreeBytes(path string) int64 {
	db, err := v3OpenRO(path)
	if err != nil {
		return 0
	}
	defer db.Close()
	var free, ps int64
	if db.QueryRow("PRAGMA freelist_count").Scan(&free) != nil || db.QueryRow("PRAGMA page_size").Scan(&ps) != nil {
		return 0
	}
	return free * ps
}

// checkSortSpace refuses after the index pass when -tmp cannot hold the sorted runs of the
// largest spill file next to it
func (t *v3Trim) checkSortSpace() error {
	var largest int64
	for b := 0; b < v3TrimBuckets; b++ {
		if fi, err := os.Stat(filepath.Join(t.workDir, v3TrimSpillName(b))); err == nil && fi.Size() > largest {
			largest = fi.Size()
		}
	}
	if largest <= t.o.MemBytes/2 {
		return nil // sorted in RAM
	}
	free, _, err := v3MaintDiskFree(t.o.TmpDir)
	if err != nil {
		return fmt.Errorf("free space of -tmp %s: %w", t.o.TmpDir, err)
	}
	if uint64(largest) > free {
		return fmt.Errorf("not enough free space on -tmp (%s) to sort the largest spill file: need ~%s, free %s",
			t.o.TmpDir, formatBytes(uint64(largest)), formatBytes(free))
	}
	return nil
}

// spillIndex writes every location of the index into the group spill files (at most as many of
// them open at once as RLIMIT_NOFILE leaves room for, v3SpillOpenBudget) and collects the group
// ids of the index
func (t *v3Trim) spillIndex() error {
	maxOpen, err := v3SpillOpenBudget(v3TrimBuckets)
	if err != nil {
		return err
	}
	paths := make([]string, v3TrimBuckets)
	for b := range paths {
		paths[b] = filepath.Join(t.workDir, v3TrimSpillName(b))
	}
	bf, err := newV3BucketFiles(paths, 64<<10, maxOpen)
	if err != nil {
		return err
	}
	var rb [v3TrimRecSize]byte
	add := func(r v3TrimRec) error {
		r.put(rb[:])
		return bf.write(int(uint64(r.gid)%v3TrimBuckets), rb[:])
	}
	last := time.Now()
	for f := 0; f < history.V3NumFiles; f++ {
		if t.isV4 {
			rejects, err := t.v4.Locations(f, func(k, gid, num int64) error {
				if t.st.LocsScanned&0xffff == 0 && t.ctx.Err() != nil {
					return t.ctx.Err()
				}
				t.st.RowsScanned++
				t.st.LocsScanned++
				t.gids[gid] = struct{}{}
				return add(v3TrimRec{gid: gid, k: k, num: num})
			})
			t.st.RejRows += rejects
			if err != nil {
				bf.abort()
				return fmt.Errorf("%s: %w", history.V4FileName(f), err)
			}
			continue
		}
		path := filepath.Join(t.o.HistoryDir, history.V3FileName(f))
		db, err := v3OpenRO(path)
		if err != nil {
			bf.abort()
			return fmt.Errorf("open %s (VERSION present: all 16 files must exist): %w", path, err)
		}
		t.ro[f] = db
		var rej int64
		if err := db.QueryRow("SELECT COUNT(*) FROM rej").Scan(&rej); err != nil {
			bf.abort()
			return fmt.Errorf("%s: count rejects: %w", path, err)
		}
		t.st.RejRows += rej
		err = v3ScanLoc(t.ctx, db, t.o.ChunkRows, func(k int64, v []byte) error {
			t.st.RowsScanned++
			locs, err := history.V3DecodeLocs(v)
			if err != nil {
				t.st.BadRows++
				t.st.Errors++
				if t.st.BadRows <= v3MaxLogged {
					log.Printf("%s %s key %016x: %v: kept", t.prefix(), path, uint64(k), err)
				}
				return nil
			}
			for _, l := range locs {
				t.st.LocsScanned++
				t.gids[l.GroupID] = struct{}{}
				if err := add(v3TrimRec{gid: l.GroupID, k: k, num: l.ArticleNum}); err != nil {
					return err
				}
			}
			if time.Since(last) >= v3ProgressEvery {
				last = time.Now()
				log.Printf("%s index pass: file %x, %d rows, %d locations (%v elapsed)", t.prefix(), f, t.st.RowsScanned, t.st.LocsScanned,
					time.Since(t.st.StartTime).Truncate(time.Second))
			}
			return nil
		})
		if err != nil {
			bf.abort()
			return fmt.Errorf("%s: %w", path, err)
		}
		if t.o.Validate {
			if t.lookup[f], err = db.Prepare(`SELECT 1, v FROM loc WHERE k=?1 UNION ALL SELECT 0, NULL FROM rej WHERE k=?1 LIMIT 1`); err != nil {
				bf.abort()
				return fmt.Errorf("%s: prepare: %w", path, err)
			}
		}
	}
	if err := bf.close(false); err != nil {
		return err
	}
	log.Printf("%s index pass done: %d rows, %d locations, %d rejects", t.prefix(), t.st.RowsScanned, t.st.LocsScanned, t.st.RejRows)
	return nil
}

// groups merges every spill file with the group DBs of its groups. -validate-only also reads the
// group DBs of groups without a location in the index.
func (t *v3Trim) groups() error {
	var extra [v3TrimBuckets][]int64
	if t.o.Validate {
		groups, err := t.db.MainDBGetAllNewsgroups()
		if err != nil {
			return fmt.Errorf("list newsgroups: %w", err)
		}
		for _, g := range groups {
			if g.ID > 0 {
				extra[uint64(g.ID)%v3TrimBuckets] = append(extra[uint64(g.ID)%v3TrimBuckets], g.ID)
			}
		}
		for b := range extra {
			slices.Sort(extra[b])
			extra[b] = slices.Compact(extra[b])
		}
	}
	for b := 0; b < v3TrimBuckets; b++ {
		if err := t.ctx.Err(); err != nil {
			return err
		}
		if err := t.bucket(b, extra[b]); err != nil {
			return err
		}
	}
	return nil
}

// bucket sorts one spill file and handles its groups in id order
func (t *v3Trim) bucket(b int, extra []int64) error {
	path := filepath.Join(t.workDir, v3TrimSpillName(b))
	s := newV3Sorter(t.runDir, &t.seq, t.memRecs)
	in, err := openV3FileIter(path)
	if err != nil {
		return err
	}
	for {
		r, ok, err := in.next()
		if err != nil {
			_ = in.close()
			s.abort()
			return err
		}
		if !ok {
			break
		}
		if err := s.add(r); err != nil {
			_ = in.close()
			s.abort()
			return err
		}
	}
	if err := in.close(); err != nil {
		s.abort()
		return err
	}
	if err := os.Remove(path); err != nil {
		s.abort()
		return err
	}
	it, err := s.finish()
	if err != nil {
		return err
	}
	p := newV3PeekIter(it)
	err = t.bucketGroups(p, extra)
	if cerr := it.close(); err == nil {
		err = cerr
	}
	return err
}

func (t *v3Trim) bucketGroups(p *v3PeekIter, extra []int64) error {
	for {
		if p.err != nil {
			return p.err
		}
		if err := t.ctx.Err(); err != nil {
			return err
		}
		var gid int64
		switch {
		case p.ok && len(extra) > 0:
			gid = min(p.cur.gid, extra[0])
		case p.ok:
			gid = p.cur.gid
		case len(extra) > 0:
			gid = extra[0]
		default:
			return nil
		}
		for len(extra) > 0 && extra[0] == gid {
			extra = extra[1:]
		}
		if err := t.group(gid, p); err != nil {
			return err
		}
		// records the group did not consume (skipped or aborted group)
		for p.ok && p.cur.gid == gid {
			p.advance()
		}
	}
}

// v3GroupIter yields the records of one group from the bucket stream
type v3GroupIter struct {
	p   *v3PeekIter
	gid int64
}

func (g *v3GroupIter) next() (v3TrimRec, bool, error) {
	if g.p.err != nil {
		return v3TrimRec{}, false, g.p.err
	}
	if !g.p.ok || g.p.cur.gid != g.gid {
		return v3TrimRec{}, false, nil
	}
	r := g.p.cur
	g.p.advance()
	for g.p.ok && g.p.cur.gid == r.gid && g.p.cur.k == r.k { // V4Reader.Locations can give one twice
		g.p.advance()
	}
	return r, true, g.p.err
}

// keep counts the remaining records of a group whose locations stay
func (g *v3GroupIter) keep(st *v3TrimStats) error {
	for {
		_, ok, err := g.next()
		if err != nil || !ok {
			return err
		}
		st.KeptLocs++
	}
}

// group handles one group id: resolve, read its group DB, merge
func (t *v3Trim) group(gid int64, p *v3PeekIter) error {
	idx := &v3GroupIter{p: p, gid: gid}
	if !p.ok || p.cur.gid != gid {
		return t.groupWithoutLocs(gid, idx)
	}
	info, err := resolveGroupFor(t.db, t.o.DataDir, gid, t.cache, t.o.Validate)
	switch {
	case err != nil:
		log.Printf("%s failed to resolve group id %d: %v: keeping its locations", t.prefix(), gid, err)
		t.st.Errors++
		return idx.keep(t.st)
	case info.skip:
		t.st.GroupsSkipped++
		return idx.keep(t.st)
	case !info.usable:
		t.st.GroupsMissing++
		for {
			r, ok, err := idx.next()
			if err != nil || !ok {
				return err
			}
			t.st.GoneGroupLocs++
			if !t.o.Validate {
				t.remove(r, "group gone from the main DB")
			}
		}
	}
	gdb, err := t.scanGroup(gid, info.name)
	if err != nil {
		if t.ctx.Err() != nil {
			return t.ctx.Err()
		}
		log.Printf("%s group '%s' (id=%d): group DB scan failed (%v): keeping its locations", t.prefix(), info.name, gid, err)
		t.st.GroupsAborted++
		t.st.Errors++
		return idx.keep(t.st)
	}
	t.st.GroupsChecked++
	err = t.merge(info.name, idx, gdb)
	if cerr := gdb.close(); err == nil {
		err = cerr
	}
	return err
}

// groupWithoutLocs: -validate-only reads the group DB of a group without locations in the index
// (all its articles are missing); a group without a group DB file is only counted
func (t *v3Trim) groupWithoutLocs(gid int64, idx *v3GroupIter) error {
	ng, err := t.db.MainDBGetNewsgroupByID(gid)
	if err != nil {
		log.Printf("%s group id %d: %v", t.prefix(), gid, err)
		t.st.Errors++
		return nil
	}
	if err := checkGroupDBFile(groupDBFilePath(t.o.DataDir, ng.Name)); err != nil {
		t.st.GroupsNoFile++
		if t.o.Verbose {
			log.Printf("%s group '%s' (id=%d): no readable group DB file (%v)", t.prefix(), ng.Name, gid, err)
		}
		return nil
	}
	gdb, err := t.scanGroup(gid, ng.Name)
	if err != nil {
		if t.ctx.Err() != nil {
			return t.ctx.Err()
		}
		log.Printf("%s group '%s' (id=%d): group DB scan failed (%v)", t.prefix(), ng.Name, gid, err)
		t.st.GroupsAborted++
		t.st.Errors++
		return nil
	}
	t.st.GroupsChecked++
	err = t.merge(ng.Name, idx, gdb)
	if cerr := gdb.close(); err == nil {
		err = cerr
	}
	return err
}

// scanGroup reads the whole group DB (article_num ranges, short read transactions) and returns
// its (group, key, number) records sorted by key. An error anywhere means the group DB was not
// read in full.
func (t *v3Trim) scanGroup(gid int64, name string) (v3RecIter, error) {
	path := groupDBFilePath(t.o.DataDir, name)
	db, err := v3OpenGroupDB(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	chunk := t.o.ChunkRows
	if chunk <= 0 {
		chunk = v3ChunkRows
	}
	s := newV3Sorter(t.runDir, &t.seq, t.memRecs)
	type art struct {
		k, num int64
	}
	buf := make([]art, 0, min(chunk, 1<<16))
	after := int64(math.MinInt64)
	first := true
	var row int64
	for {
		if err := t.ctx.Err(); err != nil {
			s.abort()
			return nil, err
		}
		q := "SELECT article_num, message_id FROM articles WHERE article_num > ? ORDER BY article_num LIMIT ?"
		if first {
			q = "SELECT article_num, message_id FROM articles WHERE article_num >= ? ORDER BY article_num LIMIT ?"
		}
		rows, err := database.RetryableQuery(db, q, after, chunk)
		if err != nil {
			s.abort()
			return nil, err
		}
		buf = buf[:0]
		n := 0
		for rows.Next() {
			var num int64
			var mid sql.RawBytes
			if err := rows.Scan(&num, &mid); err != nil {
				_ = rows.Close()
				s.abort()
				return nil, err
			}
			n++
			after = num
			row++
			if t.o.scanHook != nil {
				if err := t.o.scanHook(gid, row); err != nil {
					_ = rows.Close()
					s.abort()
					return nil, err
				}
			}
			if len(mid) == 0 {
				continue
			}
			h, _ := t.hx.key(mid)
			k := int64(h)
			buf = append(buf, art{k: k & t.mask[history.V3File(k)], num: max(num, 0)})
		}
		err = rows.Err()
		if cerr := rows.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			s.abort()
			return nil, err
		}
		for _, a := range buf {
			t.st.GroupArticles++
			if err := s.add(v3TrimRec{gid: gid, k: a.k, num: a.num}); err != nil {
				s.abort()
				return nil, err
			}
		}
		if n < chunk {
			break
		}
		first = false
	}
	return s.finish()
}

// merge walks the index locations (idx) and the group DB records (gdb) of one group in key order
func (t *v3Trim) merge(name string, idx *v3GroupIter, gdb v3RecIter) error {
	g := newV3PeekIter(gdb)
	var nums []int64
	for {
		r, ok, err := idx.next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		// group DB keys below this location: articles the index lacks for this group
		for g.ok && g.cur.k < r.k {
			if err := t.groupOnly(name, g); err != nil {
				return err
			}
		}
		if g.err != nil {
			return g.err
		}
		if !g.ok || g.cur.k != r.k {
			t.st.Stale++
			if t.o.Validate {
				t.print("stale: key %016x group '%s' (id=%d) article %d: not in the group DB", uint64(r.k), name, r.gid, r.num)
			} else {
				t.remove(r, "article gone from the group DB")
			}
			continue
		}
		nums = nums[:0]
		for k := r.k; g.ok && g.cur.k == k; g.advance() {
			nums = append(nums, g.cur.num)
		}
		if g.err != nil {
			return g.err
		}
		t.st.Found++
		switch {
		case r.num == 0:
			t.st.NoNumber++
		case !slices.Contains(nums, r.num):
			t.st.WrongNumber++
			if t.o.Validate {
				t.print("wrong number: key %016x group '%s' (id=%d): index %d, group DB %v", uint64(r.k), name, r.gid, r.num, nums)
			}
		}
	}
	for g.ok {
		if err := t.groupOnly(name, g); err != nil {
			return err
		}
	}
	return g.err
}

// groupOnly handles the group DB records of one key the index has no location for in this group
// (validate: missing or not in the entry; trim: nothing, a top-up adds them) and advances past them
func (t *v3Trim) groupOnly(name string, g *v3PeekIter) error {
	r := g.cur
	for k := r.k; g.ok && g.cur.k == k; {
		g.advance()
	}
	if !t.o.Validate {
		return g.err
	}
	locs, known, err := t.locsOf(r.k)
	switch {
	case err != nil:
		return fmt.Errorf("lookup key %016x: %w", uint64(r.k), err)
	case !known:
		t.st.Missing++
		t.print("missing: key %016x group '%s' (id=%d) article %d: not in the index", uint64(r.k), name, r.gid, r.num)
		return g.err
	}
	if l, ok := findLocation(locs, r.gid); ok {
		// written by a live process after the index pass
		t.st.Found++
		switch {
		case l.ArticleNum == 0:
			t.st.NoNumber++
		case l.ArticleNum != r.num:
			t.st.WrongNumber++
		}
		return g.err
	}
	t.st.NotInEntry++
	t.print("not in entry: key %016x group '%s' (id=%d) article %d: the index holds the key without this group", uint64(r.k), name, r.gid, r.num)
	return g.err
}

// locsOf looks up key k; known is also true for a remembered reject and for a row that does not decode
func (t *v3Trim) locsOf(k int64) (locs []history.Location, known bool, err error) {
	if t.isV4 {
		return t.v4.LookupLocations(k)
	}
	var kind int
	var blob []byte
	err = t.lookup[history.V3File(k)].QueryRow(k).Scan(&kind, &blob)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	if kind == 1 {
		locs, _ = history.V3DecodeLocs(blob)
	}
	return locs, true, nil
}

// remove queues the removal of one location
func (t *v3Trim) remove(r v3TrimRec, why string) {
	if err := t.rm.RemoveLocationByKey(r.k, r.gid, r.num); err != nil {
		t.st.Errors++
		if t.logged < v3MaxLogged {
			t.logged++
			log.Printf("%s remove key %016x group %d: %v", t.prefix(), uint64(r.k), r.gid, err)
		}
		return
	}
	t.st.Removed++
	if t.o.Verbose && t.printed < v3MaxPrinted {
		t.printed++
		log.Printf("%s remove key %016x group %d article %d: %s", t.prefix(), uint64(r.k), r.gid, r.num, why)
	}
}

func (t *v3Trim) print(format string, args ...any) {
	if !t.o.Verbose || t.printed >= v3MaxPrinted {
		return
	}
	t.printed++
	log.Printf(t.prefix()+" "+format, args...)
}

// PrintFinal prints the summary of a v3 -trim or -validate-only run
func (s *v3TrimStats) PrintFinal(interrupted bool, err error) {
	what := "Trim"
	if s.Validate {
		what = "Validation"
	}
	state := finalState(interrupted)
	if err != nil && !interrupted {
		state = "Stopped"
	}
	fmt.Printf("\n%s (%s) %s\n", what, map[bool]string{false: "v3", true: "v4"}[s.V4], state)
	fmt.Printf("=====================================\n")
	fmt.Printf("Index rows scanned:   %d (%d locations, %d remembered rejects, %d rows that do not decode)\n",
		s.RowsScanned, s.LocsScanned, s.RejRows, s.BadRows)
	fmt.Printf("Group DBs read:       %d (%d articles)\n", s.GroupsChecked, s.GroupArticles)
	fmt.Printf("Groups skipped:       %d (group DB missing, unreadable or unexpectedly empty, locations kept)\n", s.GroupsSkipped)
	fmt.Printf("Groups aborted:       %d (group DB scan failed, locations kept)\n", s.GroupsAborted)
	fmt.Printf("Locations kept:       %d (of skipped or aborted groups)\n", s.KeptLocs)
	fmt.Printf("Groups gone:          %d (not in the main DB: %d locations)\n", s.GroupsMissing, s.GoneGroupLocs)
	if s.Validate {
		fmt.Printf("Groups without file:  %d (no locations in the index, no group DB file)\n", s.GroupsNoFile)
	}
	// the labels of the v2 summary (main.go PrintFinal), so scripts read both
	fmt.Printf("Found in History:     %d\n", s.Found)

	fmt.Printf("Without number:       %d (found, but no article number in the index)\n", s.NoNumber)
	fmt.Printf("Wrong number:         %d (found, but the index holds another article number)\n", s.WrongNumber)
	fmt.Printf("Stale:                %d (index location, article gone from the group DB)\n", s.Stale)
	if s.Validate {
		fmt.Printf("Missing:              %d\n", s.Missing)
		fmt.Printf("Group not in entry:   %d\n", s.NotInEntry) // in the index without this group, or only as a reject
		if s.Missing+s.NotInEntry+s.NoNumber+s.WrongNumber > 0 {
			fmt.Printf("                      a top-up (history-rebuild without a mode flag) adds missing locations and fixes numbers\n")
		}
		if s.Stale+s.GoneGroupLocs > 0 {
			fmt.Printf("                      -trim removes stale locations and those of gone groups\n")
		}
	} else {
		fmt.Printf("Removed:              %d (stale %d + gone groups %d)\n", s.Removed, s.Stale, s.GoneGroupLocs)
	}
	fmt.Printf("Errors:               %d\n", s.Errors)
	fmt.Printf("Scan Time:            %v (without final flush)\n", s.EndTime.Sub(s.StartTime).Truncate(time.Millisecond))
}

// checkV3ValidatePaths: -validate-only on a v3 index needs the main DB file (opened read-write
// by the database layer, never created here); the group DB directory may be missing or empty
func checkV3ValidatePaths(dataDir string) error {
	catalog := filepath.Join(dataDir, "cfg", "pugleaf.sq3")
	info, err := os.Stat(catalog)
	if err != nil {
		return fmt.Errorf("[VALIDATE] cannot access the main DB (group catalog): %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("[VALIDATE] %s must be a non-empty main DB file", catalog)
	}
	return nil
}

// v3TrimMain runs -trim or -validate-only on a v3 history directory for main() and returns the
// exit code
func v3TrimMain(dataDir, historyDir, tmpDir, memStr string, validate, verbose, force bool) int {
	mem, err := v3ParseBytes(memStr)
	if err != nil || mem < 1<<20 {
		log.Printf("%s -mem %q: want a size of at least 1M (e.g. 512M, 1G)", v3Log, memStr)
		return 1
	}
	remote, err := rebuildRemote(dataDir)
	if err != nil {
		log.Print(err)
		return 1
	}
	if remote.Address == "" {
		if err := v3CheckNoJob(historyDir); err != nil {
			log.Print(err)
			return 1
		}
	} else {
		historyDir = filepath.Join(dataDir, "cfg", "remote-history")
	}
	// -trim needs the unmounted-dataset protection of checkTrimPaths (non-empty catalog and
	// group DB directory); -validate-only is read-only: it needs the main DB file only and
	// reports an empty catalog or group DB directory in its counts
	if validate {
		if err := checkV3ValidatePaths(dataDir); err != nil {
			log.Print(err)
			return 1
		}
	} else if err := checkTrimPaths(dataDir); err != nil {
		log.Print(err)
		return 1
	}
	database.NO_CACHE_BOOT = true
	dbConfig := database.DefaultDBConfig()
	dbConfig.DataDir = dataDir
	dbConfig.RequireExistingMainDB = true
	db, err := database.OpenDatabase(dbConfig)
	if err != nil {
		log.Printf("Failed to initialize database: %v", err)
		return 1
	}
	if validate && db.MainDBGetAllNewsgroupsCount() == 0 {
		log.Print("[VALIDATE] the group catalog is empty: every location of the index counts as a location of a gone group")
	}
	if !validate && db.MainDBGetAllNewsgroupsCount() == 0 {
		shutdownDatabase(db)
		log.Print("[TRIM] refusing to trim without a readable, non-empty group catalog")
		return 1
	}
	var h *history.History
	var rm v3KeyRemover
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if !validate || remote.Address != "" {
		fmt.Println("NOTE: -trim removes a location only when its key is absent from a fully read group DB. Stop every go-pugleaf")
		fmt.Println("process first (services, importers, fetchers, cron jobs): the tool refuses while another process holds a history,")
		fmt.Println("group DB or main DB file.")
		history.ENABLE_HISTORY = true
		hcfg := history.DefaultConfig()
		hcfg.HistoryDir = historyDir
		if remote.Address != "" {
			remote.RejectDays = db.HistoryRejectDays()
			remote.Stop = ctx.Done()
			hcfg.Remote = remote
		} else {
			hcfg.Format = keyIndexFormat(historyDir)
		}
		h, err = history.NewHistory(hcfg, db.WG)
		if err != nil {
			log.Printf("Failed to open history: %v", err)
			shutdownDatabase(db)
			return 1
		}
		if !validate {
			rm = h
		}
	}
	reader, err := h.RemoteReader(ctx)
	var cleanup func()
	if err == nil {
		tmpDir, cleanup, err = trimTmp(tmpDir, dataDir, historyDir, reader)
	}
	if err != nil {
		log.Print(err)
		h.Close()
		shutdownDatabase(db)
		return 1
	}
	defer cleanup()
	o := &v3TrimOptions{Remote: reader, DataDir: dataDir, HistoryDir: historyDir, TmpDir: tmpDir, MemBytes: mem, Validate: validate, Verbose: verbose, Force: force}
	st, runErr := runV3Trim(ctx, o, db, rm)
	st.EndTime = time.Now()
	errCount := st.Errors
	if runErr != nil && ctx.Err() == nil {
		log.Printf("%s %s: %v", v3Log, map[bool]string{true: "-validate-only", false: "-trim"}[validate], runErr)
		errCount++
	}
	if h != nil {
		log.Printf("[HISTORY-REBUILD]: Closing history (pending=%d)...", h.GetStats().Pending)
		if err := h.Close(); err != nil {
			log.Printf("[HISTORY-REBUILD]: Failed to close history: %v", err)
			errCount++
		}
		hs := h.GetStats()
		log.Printf("[HISTORY-REBUILD]: History closed: removes=%d committed=%d errors=%d", hs.TotalRemoves, hs.TotalCommitted, hs.Errors)
		errCount += hs.Errors
	}
	if !shutdownDatabase(db) {
		errCount++
	}
	st.PrintFinal(ctx.Err() != nil, runErr)
	switch {
	case errCount > 0:
		fmt.Printf("\nCompleted with %d errors. Check logs for details.\n", errCount)
		return 1
	case ctx.Err() != nil:
		if validate {
			fmt.Println("\nInterrupted.")
		} else {
			fmt.Println("\nInterrupted. Queued removals were flushed; re-run to continue.")
		}
		return 130
	}
	return 0
}
