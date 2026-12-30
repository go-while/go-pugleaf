package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// maxPrintedMisses limits the misses printed with -validate-only -verbose
const maxPrintedMisses = 100

// trimChunkSize is the number of history rows read per query during -trim
const trimChunkSize = 10000

type RebuildStats struct {
	GroupsTotal        int64
	GroupsProcessed    int64
	GroupsSkipped      int64 // resumed or without group DB file
	ArticlesProcessed  int64
	HistoryQueued      int64 // AddArticle calls (rebuild); v3 top-up: key-level adds
	HistoryPresent     int64 // v3 top-up: location already in the index with this number (not written)
	HistoryFound       int64 // validate: message-id found with this group
	HistoryMissing     int64 // validate: message-id not in history
	HistoryWrongGroup  int64 // validate: message-id in history, but without this group
	HistoryNoNumber    int64 // validate: found with this group, but its token has no article number (old row format)
	HistoryWrongNumber int64 // validate: found with this group, but its token holds another article number
	Errors             int64
	StartTime          time.Time
	EndTime            time.Time // set when scanning is done (before flush/shutdown)
	lastProgress       int64
}

type TrimStats struct {
	RowsScanned    int64
	GroupRefs      int64
	Removed        int64
	GroupsMissing  int64 // refs to a group ID not in the main DB
	GroupsSkipped  int64 // groups in the main DB whose group DB is missing, unreadable or empty against the main DB's count: their refs are kept
	ArticleMissing int64 // refs where the group DB does not have the article
	RejectsSkipped int64 // remembered rejects ("r<unixday>"): no location, left to the reject prune
	Errors         int64
	StartTime      time.Time
	EndTime        time.Time
}

// errTrimRejectToken is returned by parseTrimToken for a remembered reject token
var errTrimRejectToken = errors.New("reject token, not a group")

var appVersion = "-unset-"

// historyIndex is the part of *history.History used by the rebuild, validate and trim code
// (tests pass a recording implementation)
type historyIndex interface {
	AddArticleAt(messageID string, groupID, articleNum int64)
	RemoveArticleAt(messageID string, groupID, articleNum int64)
	LookupLocations(messageID string) ([]history.Location, error)
	GetStats() history.HistoryStats
}

// Standalone build hosts can have only the index. On a client select remote mode
// before inspecting VERSION, migration markers or local database files.
func rebuildRemote(dataDir string) (history.RemoteConfig, error) {
	path := filepath.Join(dataDir, "cfg", "pugleaf.sq3")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return history.RemoteConfig{}, nil
	}
	db, err := v3OpenRO(path)
	if err != nil {
		return history.RemoteConfig{}, err
	}
	defer db.Close()
	return database.HistoryRemote(db)
}

func main() {
	config.AppVersion = appVersion
	log.Printf("Starting go-pugleaf History Rebuild Tool (version %s)", config.AppVersion)

	var (
		batchSize        = flag.Int("batch-size", 10000, "Article number range scanned per query")
		progressInterval = flag.Int("progress", 100000, "Show progress every N articles")
		validateOnly     = flag.Bool("validate-only", false, "Only check that every article of every group is in the history index (adds no entries, creates no catalog or history files)")
		analyzeOnly      = flag.Bool("analyze-only", false, "Only analyze the history database files (read-only row counts and groups-per-message-id histogram)")
		trim             = flag.Bool("trim", false, "Remove history entries whose article no longer exists in the group DB (slow full sweep)")
		restart          = flag.Bool("restart", false, "Rebuild: ignore and remove the rebuild.committed file and start with the first group")
		verbose          = flag.Bool("verbose", false, "Enable verbose logging")
		useShortHashLen  = flag.Int("useshorthashlen", 7, "No effect since Nov 2025 (history stores full message-ids), accepted for compatibility")
		pprofAddr        = flag.String("pprof", "", "pprof HTTP server address, loopback only (e.g. 'localhost:6060'; ':6060' means 127.0.0.1:6060)")
		dataDir          = flag.String("data", "./data", "Directory to store database files")
		convertPageSize  = flag.Bool("convert-pagesize", false, "Only rewrite the 16 history database files with another page size (VACUUM, one file at a time, up to about twice its size in extra disk space while it runs) and exit: a v2 index to -history-page-size, a v3 index always to 16 KiB pages (-history-page-size applies to v2 only); stop every go-pugleaf process first (a file still open elsewhere is skipped)")
		histPageSize     = flag.Int("history-page-size", history.DefaultShardPageSize, "v2 history files only: SQLite page size for -convert-pagesize and for v2 files created by this run (a power of two, 4096-65536); a v3 index always uses 16384 (-convert-pagesize and -v3-rebuild write 16 KiB pages)")
		historyInit      = flag.Bool("history-init", false, historyInitFlagUsage)
		v3Migrate        = flag.Bool("v3-migrate", false, "Migrate the history index to v3 (offline: stop every go-pugleaf process first; needs -tmp); a re-run continues an interrupted migration")
		v3Rebuild        = flag.Bool("v3-rebuild", false, "v3 only: rebuild the whole index offline from the index rows and the group DBs (stop every go-pugleaf process first; needs -tmp); a re-run continues an interrupted rebuild")
		v3NewSalt        = flag.Bool("new-salt", false, "-v3-rebuild: build the index with a new salt from the group DBs alone (remembered rejects and expired-not-trimmed message-ids are lost)")
		v3TmpDir         = flag.String("tmp", "", "scratch directory for the spill files, outside the history dataset: required by -v3-migrate and -v3-rebuild; -trim/-validate-only on a v3 index use a new directory in $TMPDIR (removed afterwards) when it is not given and the spill estimate is at most 1 GiB; above that give a directory on a disk filesystem (not a tmpfs)")
		v3Mem            = flag.String("mem", "1G", "-v3-migrate, -v3-rebuild, and -trim/-validate-only on a v3 index: memory budget for sorting (e.g. 512M, 1G)")
		trimForce        = flag.Bool("force", false, "-trim on a v3 index: remove the locations of group ids missing from the main DB even when there are any (without it such a run refuses, as a wrong or older main DB looks the same); -v3-rebuild -new-salt: build even when group DBs of groups with articles are missing (their locations are lost; without it the run refuses, as an unmounted group DB dataset looks the same); -v4-build on a v4 index: double the buckets although it is not half full")
		v3FromGroupDBs   = flag.Bool("v3-migrate-from-groupdbs", false, "-v3-migrate without v2 files: build the index from the group DBs alone (rejects and expired-not-trimmed ids are lost); refused otherwise, as an empty history directory may be an unmounted dataset")
		v4Build          = flag.Bool("v4-build", false, "Build the v4 history index from the v3 index, or double the buckets of a v4 index that is getting full (offline: stop every go-pugleaf process first)")
	)
	flag.Parse()
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "useshorthashlen" {
			_ = useShortHashLen // the value is never used
			log.Printf("[HISTORY-REBUILD] -useshorthashlen is ignored (history stores full message-ids)")
		}
	})

	modes := 0
	for _, m := range []bool{*validateOnly, *analyzeOnly, *trim, *convertPageSize, *v3Migrate, *v3Rebuild, *v4Build} {
		if m {
			modes++
		}
	}
	if modes > 1 {
		log.Fatalf("Only one of -validate-only, -analyze-only, -trim, -convert-pagesize, -v3-migrate, -v3-rebuild, -v4-build can be used")
	}
	if *v3NewSalt && !*v3Rebuild {
		log.Fatalf("-new-salt is only used with -v3-rebuild")
	}
	if *historyInit && modes > 0 {
		log.Fatalf("-history-init is only used in the default mode (top-up/rebuild without a mode flag): the other modes never create a history index")
	}
	pageSizeSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "history-page-size" {
			pageSizeSet = true
		}
	})
	if !database.ValidSQLitePageSize(*histPageSize) {
		log.Fatalf("-history-page-size %d: not a power of two in %d-%d", *histPageSize, database.MinSQLitePageSize, database.MaxSQLitePageSize)
	}
	history.NewShardPageSize = *histPageSize // page size of history files a rebuild creates
	if *batchSize <= 0 {
		log.Fatalf("-batch-size must be > 0")
	}
	if *progressInterval <= 0 {
		*progressInterval = 100000
	}

	if *pprofAddr != "" {
		addr, err := loopbackPprofAddr(*pprofAddr)
		if err != nil {
			log.Fatalf("[HISTORY] %v", err)
		}
		pprofSrv := &http.Server{Addr: addr, Handler: newPprofMux(), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			log.Printf("[HISTORY] Starting pprof server on %s", addr)
			if err := pprofSrv.ListenAndServe(); err != nil {
				log.Printf("[HISTORY] pprof server failed: %v", err)
			}
		}()
	}

	historyDir := filepath.Join(*dataDir, "history")

	// mode detection: VERSION present = v3 (every mode works on the hist3 files), else v2. A
	// VERSION that cannot be read is fatal: it must never be taken for a v2 directory.
	remote, err := rebuildRemote(*dataDir)
	if err != nil {
		log.Fatalf("history settings: %v", err)
	}
	network := remote.Address != ""
	if network && (*v4Build || *analyzeOnly || *v3Migrate || *v3Rebuild || *convertPageSize || *historyInit) {
		log.Fatal("local history operation refused with HistoryServer configured; use the history host")
	}
	var ver *history.V3Version
	if !network {
		ver, err = readIndexVersion(historyDir)
	}
	if err != nil {
		log.Fatalf("History directory %s: %v", historyDir, err)
	}
	if *v4Build {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err := runV4Build(ctx, *dataDir, historyDir, history.V4DefaultBucketSize, *trimForce)
		stop()
		if err != nil {
			log.Fatalf("-v4-build: %v", err)
		}
		return
	}
	isV4 := ver != nil && ver.IsV4()
	if isV4 && (*convertPageSize || *v3Migrate || *v3Rebuild) {
		log.Fatalf("History directory %s holds a v4 index: -convert-pagesize, -v3-migrate and -v3-rebuild do not work on it", historyDir)
	}
	if isV4 && *analyzeOnly {
		ok, err := analyzeV4(historyDir)
		if err != nil {
			log.Fatalf("Failed to analyze history: %v", err)
		}
		if !ok {
			os.Exit(1)
		}
		return
	}
	isV3 := network || ver != nil // v3 or v4: every mode below works on keys
	if *v3Rebuild && !isV3 && !history.DirExists(historyDir) {
		log.Fatalf("History directory %s does not exist, nothing to rebuild with -v3-rebuild", historyDir)
	}

	fmt.Println("Go-Pugleaf History Rebuild Utility")
	fmt.Println("==================================")
	fmt.Printf("  Data dir:       %s\n", *dataDir)
	fmt.Printf("  History dir:    %s\n", historyDir)
	switch {
	case network:
		fmt.Println("  Index:          v5 (remote)")
	case isV4:
		fmt.Printf("  Index:          v4 (VERSION)\n")
	case isV3:
		fmt.Printf("  Index:          v3 (VERSION present)\n")
	case checkV2IndexPresent(historyDir) == nil:
		fmt.Printf("  Index:          v2 (no VERSION)\n")
	default:
		fmt.Printf("  Index:          none (no VERSION, no v2 files)\n")
	}
	// a v3 index always has 16 KiB pages: -convert-pagesize in v3 mode only restores them
	v3TargetPageSize := history.V3PageSize
	if isV3 && pageSizeSet && *histPageSize != history.V3PageSize {
		log.Printf("[HISTORY-REBUILD] -history-page-size %d applies to v2 files only: the v3 index keeps %d", *histPageSize, history.V3PageSize)
	}
	switch {
	case *analyzeOnly:
		fmt.Printf("  Mode:           analyze (read-only)\n")
	case *validateOnly:
		fmt.Printf("  Mode:           validate (read-only)\n")
	case *trim:
		fmt.Printf("  Mode:           trim\n")
	case *convertPageSize && isV3:
		fmt.Printf("  Mode:           convert page size to %d\n", v3TargetPageSize)
	case *convertPageSize:
		fmt.Printf("  Mode:           convert page size to %d\n", *histPageSize)
	case *v3Migrate:
		fmt.Printf("  Mode:           migrate to v3 (tmp %s, mem %s)\n", *v3TmpDir, *v3Mem)
	case *v3Rebuild:
		fmt.Printf("  Mode:           v3 full rebuild (new salt=%t, tmp %s, mem %s)\n", *v3NewSalt, *v3TmpDir, *v3Mem)
	case isV3:
		fmt.Printf("  Mode:           top-up (restart=%t)\n", *restart)
	default:
		fmt.Printf("  Mode:           rebuild (restart=%t)\n", *restart)
	}
	fmt.Println()

	// analyze reads the history files directly, no main DB needed
	if *analyzeOnly && isV3 {
		if err := v3CheckNoJob(historyDir); err != nil {
			log.Printf("[HISTORY-REBUILD] WARNING: %v", err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		res, err := analyzeV3Dir(ctx, historyDir, v3ChunkRows)
		stop()
		if err != nil {
			log.Fatalf("Failed to analyze history: %v", err)
		}
		printV3Analysis(res, *verbose)
		if res.MissingFiles > 0 || res.BadRows > 0 {
			os.Exit(1)
		}
		return
	}
	if *analyzeOnly {
		res, err := analyzeHistoryDir(historyDir)
		if err != nil {
			log.Fatalf("Failed to analyze history: %v", err)
		}
		printHistoryAnalysis(res, *verbose)
		if res.MissingFiles > 0 {
			os.Exit(1)
		}
		return
	}

	// convert works on the history files directly, no main DB needed
	if *convertPageSize {
		if !history.DirExists(historyDir) {
			log.Fatalf("History directory %s does not exist, nothing to convert", historyDir)
		}
		// SQLite's process-wide temp directory (the VACUUM copy), set before the first connection
		if err := database.SetSQLiteTempDir(historyDir); err != nil {
			log.Fatalf("-convert-pagesize: %v", err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		var notConverted int
		if isV3 {
			if err := v3CheckNoJob(historyDir); err != nil {
				log.Fatalf("-convert-pagesize: %v", err)
			}
			notConverted = convertV3PageSize(ctx, historyDir, v3TargetPageSize)
		} else {
			notConverted = convertHistoryPageSize(ctx, historyDir, *histPageSize)
		}
		stop()
		if notConverted > 0 {
			os.Exit(1)
		}
		return
	}

	if *v3Migrate {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := v3MigrateMain(ctx, *dataDir, historyDir, *v3TmpDir, *v3Mem, *v3FromGroupDBs, *verbose)
		stop()
		if code != 0 {
			os.Exit(code)
		}
		return
	}

	if *v3Rebuild {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := v3RebuildMain(ctx, *dataDir, historyDir, *v3TmpDir, *v3Mem, *v3NewSalt, *trimForce, *verbose)
		stop()
		if code != 0 {
			os.Exit(code)
		}
		return
	}

	if !network && (*validateOnly || *trim) && !history.DirExists(historyDir) {
		log.Fatalf("History directory %s does not exist, nothing to validate/trim", historyDir)
	}
	// -trim and -validate-only never create an index: without VERSION they need the v2 files
	if (*validateOnly || *trim) && !isV3 {
		if err := checkV2IndexPresent(historyDir); err != nil {
			log.Fatal(err)
		}
	}

	// v3: -trim and -validate-only work on key sets (v3maint_trim.go)
	if isV3 && (*validateOnly || *trim) {
		if code := v3TrimMain(*dataDir, historyDir, *v3TmpDir, *v3Mem, *validateOnly, *verbose, *trimForce); code != 0 {
			os.Exit(code)
		}
		return
	}
	if isV3 && !network {
		if err := v3CheckNoJob(historyDir); err != nil {
			log.Fatal(err)
		}
	}

	if *trim {
		if err := checkTrimPaths(*dataDir); err != nil {
			log.Fatal(err)
		}
	}
	if *validateOnly {
		if err := checkValidatePaths(*dataDir, historyDir); err != nil {
			log.Fatal(err)
		}
	}
	database.NO_CACHE_BOOT = true // prevents booting caches
	dbConfig := database.DefaultDBConfig()
	dbConfig.DataDir = *dataDir
	dbConfig.RequireExistingMainDB = *trim || *validateOnly
	db, err := database.OpenDatabase(dbConfig)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}

	if (*trim || *validateOnly) && db.MainDBGetAllNewsgroupsCount() == 0 {
		shutdownDatabase(db)
		log.Fatal("[HISTORY-REBUILD] refusing to trim or validate without a readable, non-empty group catalog")
	}
	history.ENABLE_HISTORY = true
	hcfg := history.DefaultConfig()
	hcfg.HistoryDir = historyDir
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch {
	case network:
		remote.RejectDays = db.HistoryRejectDays()
		remote.Stop = ctx.Done()
		hcfg.Remote = remote
	case isV3:
		hcfg.Format = keyIndexFormat(historyDir)
	case *validateOnly || *trim:
		hcfg.Format = history.HistoryFormatV2 // the v2 files were checked above
	}
	// an empty history directory beside group DBs with articles is most likely an unmounted
	// history dataset: no new index there without -history-init (default mode, one run only)
	hcfg.GroupDBs = db
	hcfg.AllowInit = *historyInit
	h, err := history.NewHistory(hcfg, db.WG)
	if err != nil {
		log.Printf("Failed to open history: %v", err)
		shutdownDatabase(db)
		os.Exit(1)
	}

	var errCount int64
	var trimStats *TrimStats
	var groupStats *RebuildStats
	if *trim {
		trimStats = runTrim(ctx, db, h, *dataDir, historyDir, *verbose)
		trimStats.EndTime = time.Now()
		errCount = trimStats.Errors
	} else {
		groupStats = runGroups(ctx, db, h, *dataDir, historyDir, *batchSize, *progressInterval, *validateOnly, *restart, *verbose)
		groupStats.EndTime = time.Now()
		errCount = groupStats.Errors
	}

	// Shutdown: history first (blocks until all queued ops are committed), then the database
	log.Printf("[HISTORY-REBUILD]: Closing history (pending=%d)...", h.GetStats().Pending)
	if err := h.Close(); err != nil {
		log.Printf("[HISTORY-REBUILD]: Failed to close history: %v", err)
		errCount++
	}
	hs := h.GetStats()
	log.Printf("[HISTORY-REBUILD]: History closed: adds=%d removes=%d committed=%d flushes=%d errors=%d",
		hs.TotalAdds, hs.TotalRemoves, hs.TotalCommitted, hs.Flushes, hs.Errors)
	errCount += hs.Errors
	if !shutdownDatabase(db) {
		errCount++
	}

	if trimStats != nil {
		trimStats.PrintFinal(ctx.Err() != nil)
	} else {
		groupStats.PrintFinal(*validateOnly, ctx.Err() != nil)
	}

	switch {
	case errCount > 0:
		fmt.Printf("\nCompleted with %d errors. Check logs for details.\n", errCount)
		os.Exit(1)
	case ctx.Err() != nil:
		fmt.Println("\nInterrupted. Queued history ops were flushed; re-run to continue.")
		os.Exit(130)
	}
}

// shutdownDatabase stops the database background workers and closes all databases
func shutdownDatabase(db *database.Database) bool {
	close(db.StopChan)
	db.WG.Wait()
	if err := db.Shutdown(); err != nil {
		log.Printf("[HISTORY-REBUILD]: Failed to shutdown database: %v", err)
		return false
	}
	return true
}

// runGroups rebuilds (default) or validates the history index from all group databases
func runGroups(ctx context.Context, db *database.Database, h historyIndex, dataDir, historyDir string,
	batchSize, progressInterval int, validateOnly, restart, verbose bool) *RebuildStats {

	stats := &RebuildStats{StartTime: time.Now()}

	groups, err := db.MainDBGetAllNewsgroups()
	if err != nil {
		log.Printf("Failed to get newsgroups: %v", err)
		stats.Errors++
		return stats
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
	stats.GroupsTotal = int64(len(groups))

	if real, ok := h.(*history.History); ok && real.IsRemote() {
		reader, err := real.RemoteReader(ctx)
		if err != nil {
			log.Printf("history id: %v", err)
			stats.Errors++
			return stats
		}
		historyDir = filepath.Join(dataDir, "cfg", "history-"+reader.ID)
		if err := os.MkdirAll(historyDir, 0700); err != nil {
			log.Printf("progress directory: %v", err)
			stats.Errors++
			return stats
		}
	}
	lastDone := ""
	if !validateOnly {
		if restart {
			if err := removeRebuildProgress(historyDir); err != nil {
				log.Printf("Failed to remove progress file: %v", err)
				stats.Errors++
				return stats
			}
		} else {
			lastDone, err = readRebuildProgress(historyDir)
			if err != nil {
				log.Printf("Failed to read progress file: %v", err)
				stats.Errors++
				return stats
			}
			if lastDone != "" {
				log.Printf("[REBUILD] Resuming after group '%s' (use -restart to start over)", lastDone)
			}
		}
	}
	fmt.Printf("Found %d newsgroups to process\n\n", len(groups))

	// The progress marker (resume point) names the last group whose history adds are
	// committed, not only queued: the writer commits in queue order, so a group is durable
	// once the ops that left the queue cover every add queued up to it. A failed group or a
	// dropped history write freezes the marker before it; the rest of the run goes on.
	type queuedGroup struct {
		name  string
		added int64 // history adds queued up to and including this group
	}
	var queued []queuedGroup
	markerFrozen := false
	markDone := func(group string) {
		if validateOnly || markerFrozen {
			return
		}
		hs := h.GetStats() // the only producer is this goroutine: TotalAdds is exact
		if hs.Errors > 0 {
			markerFrozen = true
			return
		}
		queued = append(queued, queuedGroup{group, hs.TotalAdds})
		left := hs.TotalAdds - hs.Pending // ops that left the queue
		last := ""
		for len(queued) > 0 && queued[0].added <= left {
			last = queued[0].name
			queued = queued[1:]
		}
		if last != "" {
			if err := writeRebuildProgress(historyDir, last); err != nil {
				log.Printf("Failed to write progress file: %v", err)
				stats.Errors++
			}
		}
	}

	for _, group := range groups {
		if ctx.Err() != nil {
			break
		}
		if skipGroupForResume(group.Name, lastDone) {
			stats.GroupsSkipped++
			continue
		}
		if !database.FileExists(groupDBFilePath(dataDir, group.Name)) {
			if verbose {
				log.Printf("[REBUILD] Skipping group '%s': no group DB file", group.Name)
			}
			stats.GroupsSkipped++
			markDone(group.Name)
			continue
		}

		completed, err := processGroup(ctx, db, h, group, batchSize, progressInterval, validateOnly, verbose, stats)
		if err != nil {
			log.Printf("Error processing group '%s': %v", group.Name, err)
			stats.Errors++
			markerFrozen = true // a resume must not skip this group
			continue
		}
		if !completed {
			break // interrupted inside the group: do not mark it done
		}
		stats.GroupsProcessed++
		markDone(group.Name)
		stats.PrintProgress(h, validateOnly)
	}

	if !validateOnly && ctx.Err() == nil {
		// loop finished (not interrupted): the next run starts from the beginning again
		if err := removeRebuildProgress(historyDir); err != nil {
			log.Printf("Failed to remove progress file: %v", err)
		}
	}
	return stats
}

const query_processGroup = `SELECT message_id, article_num FROM articles
				  WHERE message_id IS NOT NULL AND message_id != ''
				    AND article_num >= ? AND article_num <= ?
		          ORDER BY article_num`

const query_processGroupNext = `SELECT MIN(article_num) FROM articles WHERE message_id IS NOT NULL AND message_id != '' AND article_num > ?`

// processGroup scans one group DB by article_num ranges. completed=false if ctx was cancelled.
func processGroup(ctx context.Context, db *database.Database, h historyIndex, group *models.Newsgroup,
	batchSize, progressInterval int, validateOnly, verbose bool, stats *RebuildStats) (completed bool, err error) {

	if group.ID <= 0 {
		return false, fmt.Errorf("invalid group ID %d", group.ID)
	}
	groupDB, err := db.GetGroupDB(group.Name)
	if err != nil {
		return false, fmt.Errorf("failed to get group database: %w", err)
	}
	defer groupDB.Return()

	var minArtNum, maxArtNum sql.NullInt64
	err = database.RetryableQueryRowScan(groupDB.DB, `SELECT MIN(article_num), MAX(article_num) FROM articles WHERE message_id IS NOT NULL AND message_id != ''`, nil, &minArtNum, &maxArtNum)
	if err != nil {
		return false, fmt.Errorf("failed to get article number range: %w", err)
	}
	if !minArtNum.Valid || !maxArtNum.Valid {
		return true, nil // no articles
	}
	if verbose {
		log.Printf("[REBUILD] Processing group '%s' (id=%d): article range %d-%d", group.Name, group.ID, minArtNum.Int64, maxArtNum.Int64)
	}

	var groupArticles int64
	groupStart := time.Now()
	current := minArtNum.Int64
	for current <= maxArtNum.Int64 {
		if ctx.Err() != nil {
			return false, nil
		}
		rangeEnd := current + int64(batchSize) - 1
		if rangeEnd > maxArtNum.Int64 {
			rangeEnd = maxArtNum.Int64
		}
		n, err := processRange(groupDB, h, group, current, rangeEnd, validateOnly, verbose, stats)
		if err != nil {
			return false, err
		}
		groupArticles += n

		if stats.ArticlesProcessed-stats.lastProgress >= int64(progressInterval) {
			stats.lastProgress = stats.ArticlesProcessed
			stats.PrintProgress(h, validateOnly)
		}

		if rangeEnd >= maxArtNum.Int64 {
			break
		}
		current = rangeEnd + 1
		if n == 0 {
			// sparse numbering: jump to the next existing article
			var next sql.NullInt64
			if err := database.RetryableQueryRowScan(groupDB.DB, query_processGroupNext, []interface{}{rangeEnd}, &next); err != nil {
				return false, fmt.Errorf("failed to find next article after %d: %w", rangeEnd, err)
			}
			if !next.Valid {
				break
			}
			current = next.Int64
		}
	}
	if verbose || groupArticles >= 10000 {
		log.Printf("[REBUILD] Group '%s': %d articles in %v", group.Name, groupArticles, time.Since(groupStart).Truncate(time.Millisecond))
	}
	return true, nil
}

// processRange handles the articles of one article_num range, returns the number of articles seen
func processRange(groupDB *database.GroupDB, h historyIndex, group *models.Newsgroup, from, to int64,
	validateOnly, verbose bool, stats *RebuildStats) (int64, error) {

	rows, err := database.RetryableQuery(groupDB.DB, query_processGroup, from, to)
	if err != nil {
		return 0, fmt.Errorf("failed to query article range %d-%d: %w", from, to, err)
	}
	defer rows.Close()

	// v3 top-up: the range is read first, then looked up in one batch (v3maint_topup.go)
	ki, topUpV3 := v3IndexOf(h)
	topUpV3 = topUpV3 && !validateOnly
	var arts []v3Article

	var n int64
	for rows.Next() {
		var messageID string
		var articleNum int64
		if err := rows.Scan(&messageID, &articleNum); err != nil {
			log.Printf("Error scanning row in group '%s': %v", group.Name, err)
			stats.Errors++
			continue
		}
		n++
		stats.ArticlesProcessed++

		if topUpV3 {
			arts = append(arts, v3Article{messageID: messageID, num: articleNum})
			continue
		}
		if !validateOnly {
			h.AddArticleAt(messageID, group.ID, articleNum)
			stats.HistoryQueued++
			continue
		}

		locs, err := h.LookupLocations(messageID)
		if err != nil {
			log.Printf("[VALIDATE] lookup failed for '%s' in '%s': %v", messageID, group.Name, err)
			stats.Errors++
			continue
		}
		loc, found := findLocation(locs, group.ID)
		switch {
		case locs == nil:
			stats.HistoryMissing++
			if verbose && stats.HistoryMissing+stats.HistoryWrongGroup <= maxPrintedMisses {
				log.Printf("[VALIDATE] miss: '%s' (group '%s' article %d)", messageID, group.Name, articleNum)
			}
		case !found:
			stats.HistoryWrongGroup++
			if verbose && stats.HistoryMissing+stats.HistoryWrongGroup <= maxPrintedMisses {
				log.Printf("[VALIDATE] group missing: '%s' (group '%s' id=%d article %d, history has %v)", messageID, group.Name, group.ID, articleNum, locs)
			}
		default:
			stats.HistoryFound++
			switch {
			case loc.ArticleNum == 0:
				stats.HistoryNoNumber++
			case loc.ArticleNum != articleNum:
				stats.HistoryWrongNumber++
				if verbose && stats.HistoryWrongNumber <= maxPrintedMisses {
					log.Printf("[VALIDATE] wrong number: '%s' (group '%s' id=%d article %d, history has %d)", messageID, group.Name, group.ID, articleNum, loc.ArticleNum)
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return n, fmt.Errorf("error reading article range %d-%d: %w", from, to, err)
	}
	if topUpV3 {
		if err := rows.Close(); err != nil { // end the group DB read before the lookups and adds
			return n, fmt.Errorf("error reading article range %d-%d: %w", from, to, err)
		}
		if err := v3TopUpRange(ki, group, arts, stats); err != nil {
			return n, err
		}
	}
	return n, nil
}

// findLocation returns the first location of groupID in locs
func findLocation(locs []history.Location, groupID int64) (history.Location, bool) {
	for _, l := range locs {
		if l.GroupID == groupID {
			return l, true
		}
	}
	return history.Location{}, false
}

// parseTrimToken parses one token of a history newsgroups CSV: "groupID" (old rows, number 0)
// or "groupID:articleNum". An invalid or non-positive article number gives 0 (unknown), like the
// history reader does; an invalid group ID is an error. A remembered reject ("r<unixday>", plan
// nntp-peering) is no group token: callers skip it with history.IsRejectToken before calling,
// and it is reported as skipped here, never as an error.
func parseTrimToken(token string) (groupID, articleNum int64, err error) {
	if history.IsRejectToken(token) {
		return 0, 0, errTrimRejectToken
	}
	idStr, numStr, hasNum := strings.Cut(token, ":")
	groupID, err = strconv.ParseInt(idStr, 10, 64)
	if err != nil || groupID <= 0 {
		return 0, 0, fmt.Errorf("invalid group id in token '%s'", token)
	}
	if hasNum {
		if n, err := strconv.ParseInt(numStr, 10, 64); err == nil && n > 0 {
			articleNum = n
		}
	}
	return groupID, articleNum, nil
}

// trimGroupInfo caches the result of resolving a group ID during -trim
type trimGroupInfo struct {
	name   string
	usable bool // group exists in the main DB and has a group DB file
	skip   bool // group exists in the main DB but its group DB is missing, unreadable or unexpectedly empty: keep its refs
}

// runTrim sweeps every history row and removes group IDs whose article is gone from the group DB
func runTrim(ctx context.Context, db *database.Database, h historyIndex, dataDir, historyDir string, verbose bool) *TrimStats {
	ts := &TrimStats{StartTime: time.Now()}
	fmt.Println("NOTE: -trim is a slow full sweep: every history row is checked against the group databases.")

	numDBs, tablesPerDB, _ := history.GetShardConfig(history.SHARD_16_256)
	groupCache := make(map[int64]*trimGroupInfo)
	lastReport := time.Now()
	defer func() {
		for _, info := range groupCache {
			if info.skip {
				ts.GroupsSkipped++
			}
		}
		if ts.GroupsSkipped > 0 {
			log.Printf("[TRIM] skipped %d group(s) whose group DB is missing, unreadable or unexpectedly empty: their history refs are kept", ts.GroupsSkipped)
		}
	}()

	for dbIndex := 0; dbIndex < numDBs; dbIndex++ {
		path := historyFilePath(historyDir, dbIndex)
		rodb, err := openHistoryFileReadOnly(path)
		if err != nil {
			log.Printf("[TRIM] Failed to open %s read-only: %v", path, err)
			ts.Errors++
			continue
		}
		for tableIndex := 0; tableIndex < tablesPerDB; tableIndex++ {
			if ctx.Err() != nil {
				rodb.Close()
				return ts
			}
			tableName := historyTableName(tableIndex)
			if err := trimTable(ctx, db, h, rodb, tableName, dataDir, groupCache, verbose, ts); err != nil {
				log.Printf("[TRIM] Error in %s table %s: %v", path, tableName, err)
				ts.Errors++
			}
			if time.Since(lastReport) >= 10*time.Second {
				lastReport = time.Now()
				log.Printf("[TRIM] db %x table %s: scanned=%d refs=%d removed=%d errors=%d (%v elapsed)",
					dbIndex, tableName, ts.RowsScanned, ts.GroupRefs, ts.Removed, ts.Errors, time.Since(ts.StartTime).Truncate(time.Second))
			}
		}
		rodb.Close()
		log.Printf("[TRIM] Finished %s: scanned=%d removed=%d", path, ts.RowsScanned, ts.Removed)
	}
	return ts
}

type trimRow struct {
	messageID  string
	newsgroups string
}

// trimTable scans one history table in message_id order (keyset chunks)
func trimTable(ctx context.Context, db *database.Database, h historyIndex, rodb *sql.DB, tableName, dataDir string,
	groupCache map[int64]*trimGroupInfo, verbose bool, ts *TrimStats) error {

	query := "SELECT message_id, newsgroups FROM " + tableName + " WHERE message_id > ? ORDER BY message_id LIMIT ?"
	after := ""
	for {
		if ctx.Err() != nil {
			return nil
		}
		// read the chunk fully before checking groups: keeps the read transaction short
		rows, err := rodb.Query(query, after, trimChunkSize)
		if err != nil {
			return err
		}
		chunk := make([]trimRow, 0, trimChunkSize)
		for rows.Next() {
			var r trimRow
			var ng sql.NullString
			if err := rows.Scan(&r.messageID, &ng); err != nil {
				rows.Close()
				return err
			}
			r.newsgroups = ng.String
			chunk = append(chunk, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(chunk) == 0 {
			return nil
		}

		for _, r := range chunk {
			ts.RowsScanned++
			for _, part := range strings.Split(r.newsgroups, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				if history.IsRejectToken(part) {
					// a remembered reject is no location: the reject prune expires it
					ts.RejectsSkipped++
					continue
				}
				// the exact token is removed: "id:num" with its number, an old plain "id" with 0
				groupID, articleNum, err := parseTrimToken(part)
				if err != nil {
					log.Printf("[TRIM] invalid group id '%s' for '%s'", part, r.messageID)
					ts.Errors++
					continue
				}
				ts.GroupRefs++
				info, err := resolveTrimGroup(db, dataDir, groupID, groupCache)
				if err != nil {
					log.Printf("[TRIM] failed to resolve group id %d: %v", groupID, err)
					ts.Errors++
					continue
				}
				if info.skip {
					continue
				}
				if !info.usable {
					ts.GroupsMissing++
					h.RemoveArticleAt(r.messageID, groupID, articleNum)
					ts.Removed++
					continue
				}
				exists, err := articleExistsInGroup(db, info.name, r.messageID)
				if err != nil {
					log.Printf("[TRIM] failed to check '%s' in '%s': %v", r.messageID, info.name, err)
					ts.Errors++
					continue
				}
				if !exists {
					ts.ArticleMissing++
					if verbose {
						log.Printf("[TRIM] remove '%s' from group '%s' (id=%d article %d)", r.messageID, info.name, groupID, articleNum)
					}
					h.RemoveArticleAt(r.messageID, groupID, articleNum)
					ts.Removed++
				}
			}
		}
		after = chunk[len(chunk)-1].messageID
		if len(chunk) < trimChunkSize {
			return nil
		}
	}
}

// checkTrimPaths rejects incomplete data roots before opening any databases.
func checkTrimPaths(dataDir string) error {
	catalog := filepath.Join(dataDir, "cfg", "pugleaf.sq3")
	info, err := os.Stat(catalog)
	if err != nil {
		return fmt.Errorf("[TRIM] cannot access group catalog: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("[TRIM] %s must be a non-empty group catalog", catalog)
	}
	groups := filepath.Join(dataDir, "db")
	info, err = os.Stat(groups)
	if err != nil {
		return fmt.Errorf("[TRIM] cannot access group database directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("[TRIM] %s must be a group database directory", groups)
	}
	dir, err := os.Open(groups)
	if err != nil {
		return fmt.Errorf("[TRIM] cannot open group database directory: %w", err)
	}
	defer dir.Close()
	if _, err := dir.Readdirnames(1); err != nil {
		return fmt.Errorf("[TRIM] cannot trim with an empty or unreadable group database directory %s: %w", groups, err)
	}
	return nil
}

// checkValidatePaths: -validate-only adds no history entries, so a data directory without the
// group catalog or without one of the history files is refused instead of getting them created
// empty (and every article reported missing, or none checked, with exit 0).
func checkValidatePaths(dataDir, historyDir string) error {
	catalog := filepath.Join(dataDir, "cfg", "pugleaf.sq3")
	info, err := os.Stat(catalog)
	if err != nil {
		return fmt.Errorf("[VALIDATE] cannot access group catalog: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("[VALIDATE] %s must be a non-empty group catalog", catalog)
	}
	numDBs, _, _ := history.GetShardConfig(history.SHARD_16_256)
	for dbIndex := 0; dbIndex < numDBs; dbIndex++ {
		if _, err := os.Stat(historyFilePath(historyDir, dbIndex)); err != nil {
			return fmt.Errorf("[VALIDATE] history file missing: %w", err)
		}
	}
	return nil
}

// resolveTrimGroup resolves (and caches) a group ID. A group that is not in the main DB is not
// usable: none of its articles exist. A group in the main DB whose group DB file is missing or
// unreadable, or holds no article although the main DB counts some (a service creates an empty
// file while the dataset is not mounted), is skipped (its refs are kept). Other lookup errors are
// returned (no removal).
func resolveTrimGroup(db *database.Database, dataDir string, groupID int64, cache map[int64]*trimGroupInfo) (*trimGroupInfo, error) {
	return resolveGroupFor(db, dataDir, groupID, cache, false)
}

// resolveGroupFor is resolveTrimGroup with the log wording of -trim or -validate-only
func resolveGroupFor(db *database.Database, dataDir string, groupID int64, cache map[int64]*trimGroupInfo, validate bool) (*trimGroupInfo, error) {
	if info, ok := cache[groupID]; ok {
		return info, nil
	}
	info := &trimGroupInfo{}
	ng, err := db.MainDBGetNewsgroupByID(groupID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if validate {
			log.Printf("[VALIDATE] group id %d does not exist in the main DB: its history refs are counted as gone (-trim removes them)", groupID)
		} else {
			log.Printf("[TRIM] group id %d does not exist in the main DB: removing its history refs", groupID)
		}
	case err != nil:
		return nil, err
	default:
		info.name = ng.Name
		database.NewsgroupDBsIDcache.SetNewsgroupNameByID(groupID, ng.Name)
		path := groupDBFilePath(dataDir, ng.Name)
		err := checkGroupDBFile(path)
		if err == nil && ng.MessageCount > 0 && groupDBWithoutArticles(path) {
			err = fmt.Errorf("no article in it, but the main DB counts %d: is the group DB dataset mounted?", ng.MessageCount)
		}
		if err != nil {
			prefix := "[TRIM]"
			if validate {
				prefix = "[VALIDATE]"
			}
			log.Printf("%s group '%s' (id=%d) has no usable group DB file (%v): keeping its history refs", prefix, ng.Name, groupID, err)
			info.skip = true
		} else {
			info.usable = true
		}
	}
	cache[groupID] = info
	return info, nil
}

// checkGroupDBFile reports why the group DB file at path cannot be used by -trim: missing,
// not a regular file, or not readable (the file is opened and closed again).
func checkGroupDBFile(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// groupDBWithoutArticles: the group DB file at path has no article or no articles table. Any other
// error gives false: the scan of the group reports it.
func groupDBWithoutArticles(path string) bool {
	db, err := v3OpenGroupDB(path)
	if err != nil {
		return false
	}
	defer db.Close()
	var one int
	err = database.RetryableQueryRowScan(db, "SELECT 1 FROM articles LIMIT 1", nil, &one)
	return errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table"))
}

// articleExistsInGroup is like GroupDB.LookupMsgIdInArticlesDB (the old ExistsMsgIdInArticlesDB is gone), but returns query errors
// instead of reporting them as "not found" (trim must not remove entries on a DB error).
func articleExistsInGroup(db *database.Database, groupName, messageID string) (bool, error) {
	groupDB, err := db.GetGroupDB(groupName)
	if err != nil {
		return false, err
	}
	defer groupDB.Return()
	var one int
	err = database.RetryableQueryRowScan(groupDB.DB, "SELECT 1 FROM articles WHERE message_id = ? LIMIT 1", []interface{}{messageID}, &one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

func (s *RebuildStats) PrintProgress(h historyIndex, validateOnly bool) {
	elapsed := time.Since(s.StartTime)
	rate := float64(s.ArticlesProcessed) / elapsed.Seconds()
	realMem, _ := getRealMemoryUsage()
	if validateOnly {
		fmt.Printf("Progress: %d/%d groups (%d skipped), %d articles, %d found, %d missing, %d wrong group, %d errors | %.1f articles/sec | %v elapsed | RSS: %s\n",
			s.GroupsProcessed, s.GroupsTotal, s.GroupsSkipped, s.ArticlesProcessed, s.HistoryFound, s.HistoryMissing, s.HistoryWrongGroup, s.Errors,
			rate, elapsed.Truncate(time.Second), formatBytes(realMem))
		return
	}
	hs := h.GetStats()
	fmt.Printf("Progress: %d/%d groups (%d skipped), %d articles, %d queued, %d committed, %d pending, %d errors | %.1f articles/sec | %v elapsed | RSS: %s\n",
		s.GroupsProcessed, s.GroupsTotal, s.GroupsSkipped, s.ArticlesProcessed, s.HistoryQueued, hs.TotalCommitted, hs.Pending, s.Errors+hs.Errors,
		rate, elapsed.Truncate(time.Second), formatBytes(realMem))
}

func (s *RebuildStats) PrintFinal(validateOnly, interrupted bool) {
	elapsed := s.EndTime.Sub(s.StartTime)
	rate := float64(s.ArticlesProcessed) / elapsed.Seconds()
	fmt.Printf("\n%s %s\n", map[bool]string{true: "Validation", false: "Rebuild"}[validateOnly], finalState(interrupted))
	fmt.Printf("=====================================\n")
	fmt.Printf("Groups:              %d total, %d processed, %d skipped\n", s.GroupsTotal, s.GroupsProcessed, s.GroupsSkipped)
	fmt.Printf("Articles Processed:  %d\n", s.ArticlesProcessed)
	if validateOnly {
		fmt.Printf("Found in History:    %d\n", s.HistoryFound)
		fmt.Printf("Missing:             %d\n", s.HistoryMissing)
		fmt.Printf("Group not in entry:  %d\n", s.HistoryWrongGroup)
		fmt.Printf("Without number:      %d (found, but no article number in the index)\n", s.HistoryNoNumber)
		fmt.Printf("Wrong number:        %d (found, but the index holds another article number)\n", s.HistoryWrongNumber)
		if s.HistoryNoNumber > 0 || s.HistoryWrongNumber > 0 {
			fmt.Printf("                     a full rebuild over the existing index records missing and corrects wrong numbers\n")
		}
		if s.ArticlesProcessed > 0 {
			fmt.Printf("Coverage:            %.2f%%\n", float64(s.HistoryFound)/float64(s.ArticlesProcessed)*100)
		}
	} else {
		fmt.Printf("History Ops Queued:  %d\n", s.HistoryQueued)
		if s.HistoryPresent > 0 {
			fmt.Printf("Already present:     %d (v3 top-up: location with this number already in the index)\n", s.HistoryPresent)
		}
	}
	fmt.Printf("Errors:              %d\n", s.Errors)
	fmt.Printf("Scan Time:           %v (without final flush)\n", elapsed.Truncate(time.Millisecond))
	fmt.Printf("Processing Rate:     %.1f articles/sec\n", rate)
}

func (ts *TrimStats) PrintFinal(interrupted bool) {
	fmt.Printf("\nTrim %s\n", finalState(interrupted))
	fmt.Printf("=====================================\n")
	fmt.Printf("History Rows Scanned: %d\n", ts.RowsScanned)
	fmt.Printf("Group References:     %d\n", ts.GroupRefs)
	fmt.Printf("Removed References:   %d (group gone: %d, article gone: %d)\n", ts.Removed, ts.GroupsMissing, ts.ArticleMissing)
	fmt.Printf("Groups Skipped:       %d (group DB missing, unreadable or unexpectedly empty, refs kept)\n", ts.GroupsSkipped)
	fmt.Printf("Rejects Skipped:      %d\n", ts.RejectsSkipped)
	fmt.Printf("Errors:               %d\n", ts.Errors)
	fmt.Printf("Scan Time:            %v (without final flush)\n", ts.EndTime.Sub(ts.StartTime).Truncate(time.Millisecond))
}

func finalState(interrupted bool) string {
	if interrupted {
		return "Interrupted"
	}
	return "Complete"
}

// printHistoryAnalysis prints the result of analyzeHistoryDir
func printHistoryAnalysis(res *HistoryAnalysis, verbose bool) {
	fmt.Printf("History Database Analysis: %s\n", res.HistoryDir)
	fmt.Printf("=====================================\n")
	for i, fa := range res.Files {
		if fa.Missing {
			fmt.Printf("  hashdb_%x.sqlite3: MISSING\n", i)
			continue
		}
		fmt.Printf("  hashdb_%x.sqlite3: %12d rows | tables %d | min %s=%d max %s=%d\n",
			i, fa.Rows, fa.Tables, fa.MinTable, fa.MinRows, fa.MaxTable, fa.MaxRows)
		if verbose {
			for t, n := range fa.TableRows {
				fmt.Printf("      %s: %d\n", historyTableName(t), n)
			}
		}
	}
	fmt.Printf("\nTotal message-ids:   %d\n", res.TotalRows)
	if res.MissingFiles > 0 {
		fmt.Printf("Missing files:       %d\n", res.MissingFiles)
	}
	fmt.Printf("\nGroups per message-id:\n")
	keys := make([]int, 0, len(res.GroupsHistogram))
	for k := range res.GroupsHistogram {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	var histTotal int64
	for _, n := range res.GroupsHistogram {
		histTotal += n
	}
	for _, k := range keys {
		pct := 0.0
		if histTotal > 0 {
			pct = float64(res.GroupsHistogram[k]) / float64(histTotal) * 100
		}
		fmt.Printf("  %4d groups: %12d (%.2f%%)\n", k, res.GroupsHistogram[k], pct)
	}
}

func formatBytes(bytes uint64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := uint64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

// getRealMemoryUsage gets actual RSS memory usage from /proc/self/status on Linux
func getRealMemoryUsage() (uint64, error) {
	file, err := os.Open("/proc/self/status")
	if err != nil {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.Alloc, nil
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
					return kb * 1024, nil
				}
			}
		}
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Alloc, nil
}
