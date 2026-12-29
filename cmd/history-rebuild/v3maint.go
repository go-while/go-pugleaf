package main

// History index v3 maintenance (plan .claude/plans/wip/history-v3.md, section 9): mode detection
// and the helpers shared by the v3 modes, plus -analyze-only and -convert-pagesize in v3 mode.
// Top-up: v3maint_topup.go; -trim/-validate-only: v3maint_trim.go; -v3-rebuild:
// v3maint_rebuild.go; -v3-migrate: migrate_v3*.go.
//
// A history directory is v3 when it holds VERSION; every mode then works on the 16 hist3_X
// files and never opens hashdb_X (after a migration those names are placeholder directories).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
)

const (
	// v3PublishFile marks a -v3-rebuild that started to publish its files (beside MANIFEST): a
	// re-run then only finishes the renames, VERSION and the cleanup
	v3PublishFile = "MANIFEST.publish"

	// v3ChunkRows is the number of rows read per key range (one short read transaction each)
	v3ChunkRows = 10000

	v3MaxPrinted = 100 // -verbose: findings printed one by one
)

// v3MaintDiskFree is the free space check of the v3 modes (tests replace it)
var v3MaintDiskFree = v3DiskFree

// v3ReadVersion reads VERSION of the history directory: nil, nil when it does not exist (a v2
// or empty directory). Every other error is fatal for the caller: a VERSION this process cannot
// read must never be taken for a v2 directory. The salt is never part of an error.
func v3ReadVersion(hd string) (*history.V3Version, error) {
	v, err := readIndexVersion(hd)
	if err == nil && v != nil && v.IsV4() {
		return nil, fmt.Errorf("%s holds a v4 index, not v3", hd)
	}
	return v, err
}

// readIndexVersion is v3ReadVersion for v3 and v4 directories
func readIndexVersion(hd string) (*history.V3Version, error) {
	path := filepath.Join(hd, history.V3VersionFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	v, err := history.ParseVersionFile(string(data))
	if err != nil {
		return nil, history.V3SafeErr(path, err)
	}
	return &v, nil
}

// keyIndexFormat is the config format to open an existing v3 or v4 index with: v3 can be asked for, v4 opens by its VERSION
func keyIndexFormat(hd string) int {
	if ver, err := readIndexVersion(hd); err == nil && ver != nil && ver.IsV4() {
		return history.HistoryFormatAuto
	}
	return history.HistoryFormatV3
}

// v3ReadManifest reads MANIFEST: nil, nil when it does not exist
func v3ReadManifest(hd string) (*history.V3Manifest, error) {
	path := filepath.Join(hd, history.V3ManifestFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	m, err := history.V3ParseManifest(string(data))
	if err != nil {
		return nil, history.V3SafeErr(path, err)
	}
	return &m, nil
}

// v3CheckNoJob refuses a v3 mode while MANIFEST names an unfinished job beside VERSION (an
// interrupted -v3-rebuild, or a -v3-migrate whose cleanup did not finish). A MANIFEST kind=init
// is the leftover of an init that wrote VERSION and stopped before removing it: it is removed
// (v3RemoveInitLeftover) as the history backend does.
func v3CheckNoJob(hd string) error {
	m, err := v3ReadManifest(hd)
	if err != nil {
		return err
	}
	if m == nil {
		return nil
	}
	if m.Kind == history.V3ManifestInit {
		return v3RemoveInitLeftover(hd, false)
	}
	return v3JobError(hd, m)
}

// v3JobError is the refusal for a MANIFEST of an unfinished job beside VERSION
func v3JobError(hd string, m *history.V3Manifest) error {
	switch m.Kind {
	case history.V3ManifestRebuild:
		return fmt.Errorf("%s: MANIFEST kind=rebuild: a -v3-rebuild is in progress or was interrupted: run history-rebuild -v3-rebuild again first", hd)
	case history.V3ManifestMigrate:
		return fmt.Errorf("%s: MANIFEST kind=migrate beside VERSION: run history-rebuild -v3-migrate again to finish the migration's cleanup", hd)
	}
	return fmt.Errorf("%s: MANIFEST kind=%s beside VERSION: an unfinished %s", hd, m.Kind, m.Kind)
}

// v3RemoveInitLeftover handles a MANIFEST kind=init beside VERSION under the init lock (taken
// here unless locked): when its salt equals the salt of VERSION and all 16 hist3 files exist,
// the init finished and only its MANIFEST was left: it is removed. Otherwise it refuses. No
// MANIFEST (removed meanwhile) is fine; another kind refuses as v3CheckNoJob.
func v3RemoveInitLeftover(hd string, locked bool) error {
	if !locked {
		unlock, err := v3LockInit(filepath.Join(hd, history.V3InitLockFile))
		switch {
		case errors.Is(err, errV3LockBusy):
			return fmt.Errorf("%s: MANIFEST kind=init beside VERSION and %s is locked by another process: try again", hd, history.V3InitLockFile)
		case err != nil:
			return fmt.Errorf("%s: %s: %w", hd, history.V3InitLockFile, err)
		}
		defer unlock()
	}
	ver, err := v3ReadVersion(hd)
	if err != nil {
		return err
	}
	if ver == nil {
		return fmt.Errorf("%s: VERSION disappeared, refusing", hd)
	}
	m, err := v3ReadManifest(hd)
	if err != nil || m == nil {
		return err
	}
	if m.Kind != history.V3ManifestInit {
		return v3JobError(hd, m)
	}
	if m.Salt != ver.Salt {
		return fmt.Errorf("%s: MANIFEST kind=init and VERSION hold different salts, refusing: check both files and remove the wrong one by hand", hd)
	}
	for f := 0; f < history.V3NumFiles; f++ {
		if k, err := v3PathKind(filepath.Join(hd, history.V3FileName(f))); err != nil {
			return err
		} else if k != 1 {
			return fmt.Errorf("%s: MANIFEST kind=init beside VERSION but %s is missing or not a regular file, refusing", hd, history.V3FileName(f))
		}
	}
	log.Printf("%s removing the MANIFEST of a finished v3 init in %s (the init stopped before removing it)", v3Log, hd)
	if err := v3RemoveIfExists(filepath.Join(hd, history.V3ManifestFile)); err != nil {
		return err
	}
	return v3FsyncDir(hd)
}

// historyInitFlagUsage is the help text of -history-init (HistoryConfig.AllowInit)
const historyInitFlagUsage = "default mode only: allow creating a new empty v3 history index although group databases with articles exist; use it for one run only. The run then fills the new index from the group databases (remembered rejects and expired-not-trimmed message-ids of a lost index stay lost); convert an existing v2 index with -v3-migrate instead"

// checkV2IndexPresent refuses a directory without VERSION that holds no v2 history file:
// -trim and -validate-only never create an index (an empty directory may be an unmounted
// history dataset)
func checkV2IndexPresent(hd string) error {
	for i := 0; i < history.V3NumFiles; i++ {
		if k, err := v3PathKind(filepath.Join(hd, history.V2FileName(i))); err != nil {
			return err
		} else if k == 1 {
			return nil
		}
	}
	return fmt.Errorf("history directory %s holds no history index (no VERSION, no v2 files): nothing to trim or validate (is the history dataset mounted?)", hd)
}

// v3OpenRO opens one v3 file read-only (missing file: os.ErrNotExist)
func v3OpenRO(path string) (*sql.DB, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	db, err := sql.Open("sqlite3", v3DSN(path, "mode=ro&_busy_timeout=30000"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// v3LocRow is one loc row read by v3ScanLoc
type v3LocRow struct {
	k int64
	v []byte
}

// v3ScanLoc calls fn for every loc row of db in key order. The rows are read in key ranges of
// chunk rows, each with its own short read transaction (a reader held for hours would stop the
// WAL checkpoints of the live writers); fn runs between the reads. Rows written while the scan
// runs are seen when their key is above the current range.
func v3ScanLoc(ctx context.Context, db *sql.DB, chunk int, fn func(k int64, v []byte) error) error {
	if chunk <= 0 {
		chunk = v3ChunkRows
	}
	after := int64(math.MinInt64)
	first := true
	buf := make([]v3LocRow, 0, min(chunk, 1<<16))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		q := "SELECT k, v FROM loc WHERE k > ?1 ORDER BY k LIMIT ?2"
		if first {
			q = "SELECT k, v FROM loc WHERE k >= ?1 ORDER BY k LIMIT ?2"
		}
		// a cancellable context makes the driver start a goroutine per row: ctx is checked above
		rows, err := db.Query(q, after, chunk)
		if err != nil {
			return err
		}
		buf = buf[:0]
		for rows.Next() {
			var r v3LocRow
			if err := rows.Scan(&r.k, &r.v); err != nil {
				_ = rows.Close()
				return err
			}
			buf = append(buf, r)
		}
		err = rows.Err()
		if cerr := rows.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		for _, r := range buf {
			if err := fn(r.k, r.v); err != nil {
				return err
			}
		}
		if len(buf) < chunk {
			return nil
		}
		after, first = buf[len(buf)-1].k, false
	}
}

// v3FileAnalysis is the -analyze-only result of one v3 file
type v3FileAnalysis struct {
	Path      string
	Missing   bool
	LocRows   int64 // message-ids with locations
	RejRows   int64 // remembered rejects
	Locations int64 // (group, article number) pairs
	NoNumber  int64 // locations with article number 0 (unknown)
	BadRows   int64 // loc rows whose blob does not decode
	Bytes     int64 // file size
	WalBytes  int64 // -wal size
	PageSize  int64
	Pages     int64
	FreePages int64
}

// v3Analysis is the -analyze-only result of a v3 history directory
type v3Analysis struct {
	HistoryDir   string
	Files        [history.V3NumFiles]v3FileAnalysis
	LocRows      int64
	RejRows      int64
	Locations    int64
	NoNumber     int64
	BadRows      int64
	Bytes        int64
	MissingFiles int
	// LocsHistogram maps "locations per message-id" -> number of loc rows
	LocsHistogram map[int]int64
	MaxLocs       int
}

// analyzeV3Dir reads every v3 file read-only (key-range chunks): rows, locations, sizes, pages
// and a histogram of locations per message-id. A missing file is reported, not an error.
func analyzeV3Dir(ctx context.Context, hd string, chunk int) (*v3Analysis, error) {
	res := &v3Analysis{HistoryDir: hd, LocsHistogram: map[int]int64{}}
	for f := 0; f < history.V3NumFiles; f++ {
		fa := &res.Files[f]
		fa.Path = filepath.Join(hd, history.V3FileName(f))
		db, err := v3OpenRO(fa.Path)
		if errors.Is(err, os.ErrNotExist) {
			fa.Missing = true
			res.MissingFiles++
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", fa.Path, err)
		}
		err = analyzeV3File(ctx, db, fa, res, chunk)
		if cerr := db.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", fa.Path, err)
		}
		if fi, err := os.Stat(fa.Path); err == nil {
			fa.Bytes = fi.Size()
		}
		if fi, err := os.Stat(fa.Path + "-wal"); err == nil {
			fa.WalBytes = fi.Size()
		}
		res.LocRows += fa.LocRows
		res.RejRows += fa.RejRows
		res.Locations += fa.Locations
		res.NoNumber += fa.NoNumber
		res.BadRows += fa.BadRows
		res.Bytes += fa.Bytes + fa.WalBytes
	}
	return res, nil
}

func analyzeV3File(ctx context.Context, db *sql.DB, fa *v3FileAnalysis, res *v3Analysis, chunk int) error {
	for _, p := range []struct {
		q   string
		dst *int64
	}{
		{"PRAGMA page_size", &fa.PageSize},
		{"PRAGMA page_count", &fa.Pages},
		{"PRAGMA freelist_count", &fa.FreePages},
		{"SELECT COUNT(*) FROM rej", &fa.RejRows},
	} {
		if err := db.QueryRow(p.q).Scan(p.dst); err != nil {
			return fmt.Errorf("%s: %w", p.q, err)
		}
	}
	return v3ScanLoc(ctx, db, chunk, func(k int64, v []byte) error {
		fa.LocRows++
		locs, err := history.V3DecodeLocs(v)
		if err != nil {
			fa.BadRows++
			if fa.BadRows <= v3MaxLogged {
				log.Printf("%s %s key %016x: %v", v3Log, fa.Path, uint64(k), err)
			}
			return nil
		}
		fa.Locations += int64(len(locs))
		for _, l := range locs {
			if l.ArticleNum == 0 {
				fa.NoNumber++
			}
		}
		res.LocsHistogram[len(locs)]++
		if len(locs) > res.MaxLocs {
			res.MaxLocs = len(locs)
		}
		return nil
	})
}

// printV3Analysis prints the result of analyzeV3Dir. Load is the share of the rows a file holds
// (the key spreads them evenly: 6.25% each).
func printV3Analysis(res *v3Analysis, verbose bool) {
	fmt.Printf("History v3 Analysis: %s\n", res.HistoryDir)
	fmt.Printf("=====================================\n")
	total := res.LocRows + res.RejRows
	for f, fa := range res.Files {
		if fa.Missing {
			fmt.Printf("  %s: MISSING\n", history.V3FileName(f))
			continue
		}
		load := 0.0
		if total > 0 {
			load = float64(fa.LocRows+fa.RejRows) / float64(total) * 100
		}
		fmt.Printf("  %s: loc %11d | rej %9d | locations %11d | %9s (+wal %s) | load %5.2f%%\n",
			history.V3FileName(f), fa.LocRows, fa.RejRows, fa.Locations, formatBytes(uint64(fa.Bytes)), formatBytes(uint64(fa.WalBytes)), load)
		if verbose {
			fmt.Printf("      pages %d x %d, free %d, number 0: %d, bad rows: %d\n", fa.Pages, fa.PageSize, fa.FreePages, fa.NoNumber, fa.BadRows)
		}
	}
	fmt.Printf("\nMessage-ids with locations: %d\n", res.LocRows)
	fmt.Printf("Remembered rejects:         %d\n", res.RejRows)
	fmt.Printf("Locations:                  %d (%d without article number)\n", res.Locations, res.NoNumber)
	fmt.Printf("Size on disk:               %s (with -wal)\n", formatBytes(uint64(res.Bytes)))
	if total > 0 {
		fmt.Printf("Bytes per row:              %.1f\n", float64(res.Bytes)/float64(total))
	}
	if res.BadRows > 0 {
		fmt.Printf("Rows that do not decode:    %d\n", res.BadRows)
	}
	if res.MissingFiles > 0 {
		fmt.Printf("Missing files:              %d\n", res.MissingFiles)
	}
	fmt.Printf("\nLocations per message-id:\n")
	keys := make([]int, 0, len(res.LocsHistogram))
	for k := range res.LocsHistogram {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, k := range keys {
		pct := 0.0
		if res.LocRows > 0 {
			pct = float64(res.LocsHistogram[k]) / float64(res.LocRows) * 100
		}
		fmt.Printf("  %4d groups: %12d (%.2f%%)\n", k, res.LocsHistogram[k], pct)
	}
}

// convertV3PageSize rewrites every v3 file whose page size differs from pageSize (VACUUM,
// database.ConvertPageSize), one after the other, with every go-pugleaf process stopped (a file
// open elsewhere is skipped as busy). A file is converted only when the history filesystem has
// room for the VACUUM copy and the rollback journal (about twice the file, plus its -wal);
// otherwise it is left as it is. It returns the number of files not converted (missing, busy,
// short of space or failed): with VERSION present all 16 files must exist.
func convertV3PageSize(ctx context.Context, hd string, pageSize int) (notConverted int) {
	opt := database.ConvertOptions{PageSize: pageSize, JournalMode: "WAL"}
	converted, unchanged := 0, 0
	for f := 0; f < history.V3NumFiles; f++ {
		if ctx.Err() != nil {
			log.Printf("%s -convert-pagesize stopped before file %d/%d", v3Log, f+1, history.V3NumFiles)
			notConverted += history.V3NumFiles - f
			break
		}
		path := filepath.Join(hd, history.V3FileName(f))
		ps, ok, err := database.ReadSQLitePageSize(path)
		switch {
		case err != nil:
			log.Printf("%s %s: %v", v3Log, path, err)
			notConverted++
			continue
		case !ok:
			log.Printf("%s %s: missing or not a SQLite file (VERSION present: all 16 files must exist)", v3Log, path)
			notConverted++
			continue
		case ps == pageSize:
			unchanged++
			continue
		}
		var size, wal int64
		if fi, err := os.Stat(path); err == nil {
			size = fi.Size()
		}
		if fi, err := os.Stat(path + "-wal"); err == nil {
			wal = fi.Size()
		}
		need := uint64(2*size + wal)
		free, _, err := v3MaintDiskFree(hd)
		if err != nil || free < need {
			log.Printf("%s %s: not converted: needs ~%s free on the history filesystem (VACUUM copy and journal), free %s (%v)",
				v3Log, path, formatBytes(need), formatBytes(free), err)
			notConverted++
			continue
		}
		res, err := database.ConvertPageSize(ctx, path, opt)
		status := database.ConvertFailed
		if res != nil {
			status = res.Status
		}
		switch status {
		case database.ConvertDone:
			converted++
		case database.ConvertUnchanged:
			unchanged++
			continue
		default:
			notConverted++
		}
		database.LogConvertResult(v3Log, path, res, err)
	}
	log.Printf("%s -convert-pagesize %d (v3): %d converted, %d already, %d not converted", v3Log, pageSize, converted, unchanged, notConverted)
	return notConverted
}
