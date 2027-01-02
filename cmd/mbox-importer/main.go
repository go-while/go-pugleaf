// mbox-importer imports Usenet mbox archives (archive.org collections) directly into the
// go-pugleaf databases through the processor's bulk path: every article is filed into one
// group, crossposts are not processed. The group is -group, else the input's own group (the
// file name alt.test.mbox.zip, a spool directory alt/test) when the article lists it, else the
// first group of its Newsgroups header (targetGroup); an article of a file named after a group
// that does not list it is skipped as foreign (-foreign skip, the default).
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/processor"
	"github.com/go-while/mbox2nntp/uat"
)

var appVersion = "-unset-"

// Values of -foreign: what happens to an article that does not list the group its input's
// file name names (targetGroup).
const (
	foreignSkip = "skip" // skipped, counted as "foreign" (the default)
	foreignFile = "file" // filed into the first group of its Newsgroups header
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run parses args and imports the inputs; it returns the process exit code
// (0 ok, 1 error, 2 bad command line, 130 stopped by a signal).
func run(args []string) int {
	return runWith(args, nil)
}

// runWith is run with an optional stop channel instead of the signal handler (tests):
// stopChan == nil installs the SIGINT/SIGTERM handler (notifyShutdown).
// Nothing after OpenDatabase returns without the shutdown (processor, database).
func runWith(args []string, stopChan <-chan struct{}) (code int) {
	lastRun = nil
	config.AppVersion = appVersion
	database.NO_CACHE_BOOT = true // prevents booting caches
	database.DBidleTimeOut = 15 * time.Second

	fs := flag.NewFlagSet("mbox-importer", flag.ContinueOnError)
	var (
		showHelp        = fs.Bool("help", false, "Show the usage and exit")
		dataDir         = fs.String("data", "./data", "go-pugleaf data directory (main DB, group DBs, history)")
		nntpHostname    = fs.String("nntphostname", "", "your NNTP hostname: required on the first run, later runs use the value stored in the database (must resolve in DNS)")
		useShortHashLen = fs.Int("useshorthashlen", 7, "legacy short hash length (2-7); fixed after the first run, later runs use the stored value")
		useHistory      = fs.Bool("history", true, "maintain and use the message-id history index (<data>/history)")
		historyInit     = fs.Bool("history-init", false, database.HistoryInitFlagUsage)
		histCacheMB     = fs.Int("history-cache-mb", 0, fmt.Sprintf("SQLite page cache of the history index, private to each connection, in MiB (0 = default 8000 KiB; sensible: a few tens; the total can reach 128 x the value: 8 connections per file, 16 files; at most %d, larger values are clamped)", history.MaxPageCacheMB))
		histMmapMB      = fs.Int("history-mmap-mb", 0, fmt.Sprintf("SQLite mmap size of the history index per connection in MiB, the setting that shares memory: mapped pages are the kernel page cache (0 = default 16; at most %d, SQLite's own limit, larger values are clamped). On ZFS the mapped pages are held on top of the ARC, so the ARC size matters more there; a disk I/O error on a mapped page ends the process with SIGBUS", history.MaxMmapMB))
		pageSize        = fs.Int("sqlite-page-size", database.DefaultSQLitePageSize, "SQLite page size of group databases created by this run (a power of two, 4096-65536; best equal to the ZFS recordsize of the dataset) and the target of -convert-pagesize; existing files keep theirs (a new main database always gets 4096)")
		histPageSize    = fs.Int("history-page-size", history.DefaultShardPageSize, "SQLite page size of v2 history index files created by this run (a power of two, 4096-65536); a new v3 index always uses 16 KiB pages; existing files keep theirs (history-rebuild -convert-pagesize)")
		convertPS       = fs.Bool("convert-pagesize", false, "rewrite a group database whose page size differs from -sqlite-page-size when the run first opens it (VACUUM, needs up to about twice its size in extra disk space while it runs; only when no other process has the file open, else it is skipped, logged once and tried again on a later open; a failure leaves the database as it was and the import goes on)")
		convertPSMinMB  = fs.Int("convert-pagesize-min-mb", database.DefaultConvertPageSizeMinMB, "with -convert-pagesize: leave group databases smaller than this many MiB as they are, only counted in the log (0 = no minimum): every table and index takes at least one page, so a small database grows (an empty one from about 151 KB to 2.2 MB with 64 KiB pages)")
		convertPSMaxMB  = fs.Int("convert-pagesize-max-mb", database.DefaultConvertPageSizeMaxMB, "with -convert-pagesize: leave group databases larger than this many MiB as they are (0 = no limit); the writer of a group waits while its file is converted, convert larger ones offline with recover-db")
		forceGroup      = fs.String("group", "", "file every article into this group (default: the input's own group when the article lists it, else the first group of its Newsgroups header, see -foreign)")
		groupFromName   = fs.Bool("group-from-name", false, "file every article of an input into the group named by its file name (de.comm.foo.mbox.gz -> de.comm.foo); not with -group")
		foreignFlag     = fs.String("foreign", foreignSkip, "an article in an input whose file name names a group or hierarchy (alt.test.20141010.mbox.gz, free.pt.mbox.7z) that lists neither that group nor a group below it: skip (counted as skipped foreign) or file (into the first group of its Newsgroups header); no effect with -group, -group-from-name or a name without a dot")
		sevenZip        = fs.String("7z", "7z", "program used to unpack .7z inputs (name in PATH or a full path)")
		discReader      = fs.String("disc-reader", discReaderAuto, "how a disc image is read: mount (fuseiso for .iso/.cdr, squashfuse for .sqsh, read in place), 7z (unpack into -tmpdir), auto (mount when the tool is installed and the mount works, else 7z)")
		zstdProg        = fs.String("zstd", "zstd", "program used to read UAT archives (.usenet, .usenet.xz, .usenet.7z; name in PATH or a full path)")
		xzProg          = fs.String("xz", "xz", "program used to unpack .usenet.xz inputs; when it is not found, -7z is used (7z e -txz)")
		skipUAT         = fs.Bool("skip-uat", false, "never open or import UAT archives (.usenet, .usenet.xz, .usenet.7z), in every input mode (positional files, directories, -spool, -from-iafetch): they are counted once per scan as skip-uat=N in the \"not imported\" log line and get no row in the tracking database, so a later run without the flag still imports them")
		tmpDir          = fs.String("tmpdir", "", "directory for the unpacked copy of a .usenet.xz / .usenet.7z input or of a disc image (as large as the unpacked contents) and the zstd dictionary (\"\" = system temp dir)")
		spoolFlag       = fs.Bool("spool", false, "read a positional directory or .zip input as a news spool (one article per file, as on a CD image) instead of scanning the directory for *.mbox* files; disc images (.iso, .cdr, .sqsh, .img) are always read this way")
		dryRun          = fs.Bool("dry-run", false, "parse, check and count only: no database is opened, no input is renamed; the processor's article-only checks run as in a real run, with the default crosspost limit (9) instead of the database setting, and no article is looked up as present (with -drop-empty-groups: list only, the databases are opened read-only)")
		keepBinary      = fs.Bool("keep-binary", false, "import yEnc binary articles (=ybegin) instead of skipping them")
		markDoneFlag    = fs.Bool("mark-done", true, "rename a fully imported input to INPUT.done")
		strictMsgID     = fs.Bool("strict-msgid", false, "require Message-IDs that pass go-pugleaf's validator instead of the lax mbox2nntp rules")
		commitTimeout   = fs.Duration("commit-timeout", 30*time.Minute, "per input: how long to wait until the batch writer committed its articles (0 = no limit)")
		parallel        = fs.Int("parallel", 1, "inputs imported at the same time (1-32; each worker takes the next input in order)")
		workers         = fs.Int("workers", defaultWorkers(), fmt.Sprintf("goroutines that parse and check the articles of one input while one goroutine hands them to the database in file order (1-%d; 1 = the reader does it all; default: GOMAXPROCS, at most 8)", maxWorkers))
		maxBatch        = fs.Int("max-batch", 1000, fmt.Sprintf("articles the batch writer commits per group database transaction (%d-%d)", database.MinDBbatch, database.MaxDBbatchCap))
		maxArtSize      = fs.Int("max-article-size", defaultMaxArticleSize, "skip articles larger than this many bytes, header and body, counted as too-big (0 = no limit)")
		maxQueue        = fs.Int("max-queue", 0, "articles the batch writer may hold queued over all groups (16-100000; 0 = 2 x parallel x max-batch, at least 1280)")
		noThreading     = fs.Bool("no-threading", false, "store articles without threading them (no threads, thread_cache or reply_count updates): faster bulk imports; the web view shows the new articles in threads only after recover-db -rebuild-threads (or -reorder-by-datesent) for each imported group, or recover-db -data DIR -force -thread-pending, which threads only the unthreaded articles")
		trackDBFlag     = fs.String("trackdb", "", "import tracking database (\"\" = <data>/cfg/"+trackDBName+", \"off\" = no tracking); never opened in a dry run")
		reimport        = fs.Bool("reimport", false, "import an input the tracking database knows as done again")
		logDB           = fs.Bool("log-db", true, "write the log output of the run into the tracking database as well")
		logKeepRuns     = fs.Int("log-keep-runs", 0, "at start, delete the log rows of all but the newest N runs, this run included (0 = keep all)")
		statusFlag      = fs.Bool("status", false, "print what the tracking database knows and exit, importing nothing")
		jsonFlag        = fs.Bool("json", false, "print -status as JSON")
		fromIAFetch     = fs.String("from-iafetch", "", "take the inputs from the download database of mbox2nntp's iafetch at this path (read-only) instead of positional inputs")
		fromIAFetchBase = fs.String("from-iafetch-base", "", "iafetch's working directory: a relative path in its database is resolved against it (needs -from-iafetch)")
		verifyMD5       = fs.Bool("verify-md5", false, "check the md5 iafetch recorded before an input is imported (needs -from-iafetch)")
		follow          = fs.Duration("follow", 0, "after the inputs of a scan are done, wait this long and scan again, until a signal stops the run (0 = one scan; needs -from-iafetch)")
		pprofAddr       = fs.String("pprof", "", "debug: serve net/http/pprof on this loopback address (e.g. 127.0.0.1:6061), with block and mutex profiling on")
		dropEmpty       = fs.String("drop-empty-groups", "", "cleanup instead of an import: delete the groups named in this file (one per line) that have no articles (newsgroups row with message_count 0 and no article in the group database): their row, the dependent rows and the group database files; any other listed group is skipped and reported. Honours -dry-run (lists only). Needs an explicit -data. Never while an importer or another go-pugleaf process writes to the same -data: an unfinished run in the tracking database refuses it (see -force-stale-runs), an importer with -trackdb off is not seen")
		forceStale      = fs.Bool("force-stale-runs", false, "with -drop-empty-groups: take the unfinished runs of the tracking database that are not alive on this host (another host, a killed or crashed process) as dead instead of refusing; a run still alive on this host is always refused")
	)
	fs.Usage = func() { usage(fs) }
	if err := fs.Parse(args); err != nil {
		// Parse already printed the error and the usage; -h (not defined) is flag.ErrHelp
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showHelp {
		fs.Usage()
		return 0
	}
	switch *discReader {
	case discReaderAuto, discReaderMount, discReader7z:
	default:
		fmt.Fprintf(fs.Output(), "mbox-importer: -disc-reader %q is not auto, mount or 7z\n", *discReader)
		return 2
	}
	switch *foreignFlag {
	case foreignSkip, foreignFile:
	default:
		fmt.Fprintf(fs.Output(), "mbox-importer: -foreign %q is not skip or file\n", *foreignFlag)
		return 2
	}
	if *pprofAddr != "" {
		addr, err := loopbackPprofAddr(*pprofAddr)
		if err != nil {
			fmt.Fprintf(fs.Output(), "mbox-importer: %v\n", err)
			return 2
		}
		stopPprof := startPprof(addr)
		defer stopPprof()
	}
	trackPath := trackDBPath(*trackDBFlag, *dataDir)
	if *forceStale && *dropEmpty == "" {
		fmt.Fprintln(fs.Output(), "mbox-importer: -force-stale-runs needs -drop-empty-groups")
		return 2
	}
	if *dropEmpty != "" {
		if fs.NArg() > 0 || *fromIAFetch != "" || *statusFlag {
			fmt.Fprintln(fs.Output(), "mbox-importer: -drop-empty-groups imports nothing: not with inputs, -from-iafetch or -status")
			return 2
		}
		dataGiven := false
		fs.Visit(func(f *flag.Flag) { dataGiven = dataGiven || f.Name == "data" })
		if !dataGiven {
			// it deletes groups: never on the default ./data by accident
			fmt.Fprintln(fs.Output(), "mbox-importer: -drop-empty-groups needs an explicit -data")
			return 2
		}
		return runDropEmptyGroups(*dropEmpty, *dataDir, trackPath, *dryRun, *forceStale)
	}
	if *statusFlag {
		if trackPath == "" {
			fmt.Fprintln(fs.Output(), "mbox-importer: -status needs a tracking database (-trackdb off)")
			return 2
		}
		if err := writeStatus(os.Stdout, trackPath, *jsonFlag); err != nil {
			log.Printf("[MBOX-IMPORT] -status %q: %v", trackPath, err)
			return 1
		}
		return 0
	}
	if *logKeepRuns < 0 {
		fmt.Fprintf(fs.Output(), "mbox-importer: -log-keep-runs %d is negative\n", *logKeepRuns)
		return 2
	}
	if msg := checkIAFetchFlags(*fromIAFetch, *fromIAFetchBase, *verifyMD5, *follow, fs.NArg(), trackPath, *dryRun); msg != "" {
		fmt.Fprintln(fs.Output(), "mbox-importer: "+msg)
		return 2
	}
	if *spoolFlag && *fromIAFetch != "" {
		// -spool is about positional directory and zip arguments, and -from-iafetch has
		// none; a disc image of the mirror is read as a news spool without the flag.
		fmt.Fprintln(fs.Output(), "mbox-importer: -spool and -from-iafetch exclude each other: "+
			"-spool is for positional directory or .zip inputs (a disc image is read as a news spool anyway)")
		return 2
	}
	if *fromIAFetch == "" && fs.NArg() == 0 {
		fmt.Fprintln(fs.Output(), "mbox-importer: no input given")
		fs.Usage()
		return 2
	}
	if *forceGroup != "" && !common.IsValidGroupName(*forceGroup) {
		fmt.Fprintf(fs.Output(), "mbox-importer: -group %q is not a valid newsgroup name\n", *forceGroup)
		return 2
	}
	if *forceGroup != "" && *groupFromName {
		fmt.Fprintln(fs.Output(), "mbox-importer: -group and -group-from-name exclude each other")
		return 2
	}
	if *useShortHashLen < 2 || *useShortHashLen > 7 {
		fmt.Fprintf(fs.Output(), "mbox-importer: -useshorthashlen %d is not in 2-7\n", *useShortHashLen)
		return 2
	}
	if *histCacheMB < 0 || *histMmapMB < 0 {
		fmt.Fprintf(fs.Output(), "mbox-importer: -history-cache-mb %d / -history-mmap-mb %d: negative (0 = default)\n", *histCacheMB, *histMmapMB)
		return 2
	}
	if *commitTimeout < 0 {
		fmt.Fprintf(fs.Output(), "mbox-importer: -commit-timeout %v is negative\n", *commitTimeout)
		return 2
	}
	if !database.ValidSQLitePageSize(*pageSize) || !database.ValidSQLitePageSize(*histPageSize) {
		fmt.Fprintf(fs.Output(), "mbox-importer: -sqlite-page-size %d / -history-page-size %d: not a power of two in %d-%d\n", *pageSize, *histPageSize, database.MinSQLitePageSize, database.MaxSQLitePageSize)
		return 2
	}
	if *convertPSMaxMB < 0 || *convertPSMinMB < 0 {
		fmt.Fprintf(fs.Output(), "mbox-importer: -convert-pagesize-min-mb %d / -convert-pagesize-max-mb %d: negative\n", *convertPSMinMB, *convertPSMaxMB)
		return 2
	}
	if *parallel < 1 || *parallel > maxParallel {
		fmt.Fprintf(fs.Output(), "mbox-importer: -parallel %d is not in 1-%d\n", *parallel, maxParallel)
		return 2
	}
	if *workers < 1 || *workers > maxWorkers {
		fmt.Fprintf(fs.Output(), "mbox-importer: -workers %d is not in 1-%d\n", *workers, maxWorkers)
		return 2
	}
	if *maxBatch < database.MinDBbatch || *maxBatch > database.MaxDBbatchCap {
		fmt.Fprintf(fs.Output(), "mbox-importer: -max-batch %d is not in %d-%d\n", *maxBatch, database.MinDBbatch, database.MaxDBbatchCap)
		return 2
	}
	if *maxQueue != 0 && (*maxQueue < minBatchQueue || *maxQueue > maxBatchQueue) {
		fmt.Fprintf(fs.Output(), "mbox-importer: -max-queue %d is not 0 or in %d-%d\n", *maxQueue, minBatchQueue, maxBatchQueue)
		return 2
	}
	if *maxArtSize < 0 {
		fmt.Fprintf(fs.Output(), "mbox-importer: -max-article-size %d is negative\n", *maxArtSize)
		return 2
	}
	queueSize := batchQueueSize(*parallel, *maxBatch, *maxQueue)

	opts := &runOptions{
		dataDir:         *dataDir,
		hostname:        *nntpHostname,
		group:           *forceGroup,
		sevenZip:        *sevenZip,
		discReader:      *discReader,
		zstd:            *zstdProg,
		xz:              *xzProg,
		tmpDir:          *tmpDir,
		spool:           *spoolFlag,
		skipUAT:         *skipUAT,
		useShortHashLen: *useShortHashLen,
		parallel:        *parallel,
		workers:         *workers,
		groupFromName:   *groupFromName,
		foreignFile:     *foreignFlag == foreignFile,
		history:         *useHistory,
		dryRun:          *dryRun,
		keepBinary:      *keepBinary,
		markDone:        *markDoneFlag,
		strictMsgID:     *strictMsgID,
		verifyMD5:       *verifyMD5,
		follow:          *follow,
		commitTimeout:   *commitTimeout,
		maxArticleSize:  *maxArtSize,
	}

	// the UAT reader reads past bigger messages and counts them (Package.TooBig)
	uat.MaxMessageSize = math.MaxInt
	if opts.maxArticleSize > 0 {
		uat.MaxMessageSize = opts.maxArticleSize
	}
	history.ENABLE_HISTORY = opts.history // read once by NewHistory
	// SQLite memory of the history index, read by processor.NewProcessorE (0 = default)
	processor.HistoryPageCacheMB = *histCacheMB
	processor.HistoryMmapMB = *histMmapMB
	// -history-init, read by processor.NewProcessorE
	processor.HistoryAllowInit = *historyInit
	history.NewShardPageSize = *histPageSize // page size of history files this run creates
	database.GlobalDateParser = processor.ParseNNTPDate

	stop := stopChan
	if stop == nil {
		sigStop, stopSignals := notifyShutdown()
		defer stopSignals()
		stop = sigStop
	}

	// The inputs of this run: the positional arguments, or the files iafetch recorded in its
	// download database (-from-iafetch). The iafetch scan stays a function, because -follow
	// runs it again after every wait; an error in the first scan (a relative path without
	// -from-iafetch-base, a database that cannot be read) ends the run before it starts.
	var (
		planned    []plannedInput
		expandErrs []error
		scan       scanFunc
	)
	if *fromIAFetch != "" {
		scan = func() ([]plannedInput, error) { return iafetchInputs(*fromIAFetch, *fromIAFetchBase) }
		first, err := scan()
		if err != nil {
			fmt.Fprintf(fs.Output(), "mbox-importer: %v\n", err)
			return 2
		}
		planned = first
		opts.markDone = false // iafetch's mirror is only read, never renamed
	} else {
		files, errs := expandInputs(fs.Args(), opts.spool)
		expandErrs = errs
		planned = plannedFromPaths(files)
		if opts.spool {
			spoolDirSizes(planned) // a spool directory is tracked with size 0 (disc.go)
		}
	}

	// The tracking database is opened before the run is logged: its log tee catches every
	// line of the run, and its close (deferred before the database shutdown, so it runs
	// after it) catches the shutdown lines too. A run with nothing to import does not
	// create it (and a dry run never touches it); a -follow run does, because a later scan
	// will have inputs.
	// -convert-pagesize: SQLite's process-wide temp directory (the VACUUM copy) on the data
	// filesystem, set once before the first SQLite connection of the run
	if *convertPS && !opts.dryRun {
		if err := database.SetSQLiteTempDir(filepath.Join(opts.dataDir, "db")); err != nil {
			log.Printf("[MBOX-IMPORT] -convert-pagesize: %v", err)
			return 1
		}
	}
	var track *tracker
	if trackPath != "" && !opts.dryRun && (len(planned) > 0 || opts.follow > 0) {
		t, err := openTracker(trackPath, args, *reimport, *logDB, *logKeepRuns)
		if err != nil {
			log.Printf("[MBOX-IMPORT] tracking database %q: %v", trackPath, err)
			return 1
		}
		track = t
		opts.tracked = true
		defer func() { track.close(lastRun, code) }()
	}
	log.Printf("[MBOX-IMPORT] Starting go-pugleaf mbox-importer (version %s) parallel=%d max-batch=%d max-queue=%d workers=%d", config.AppVersion, *parallel, *maxBatch, queueSize, *workers)
	if !opts.history && (*histCacheMB != 0 || *histMmapMB != 0) {
		log.Printf("[MBOX-IMPORT] -history-cache-mb / -history-mmap-mb have no effect with -history=false")
	}
	for _, err := range expandErrs {
		log.Printf("[MBOX-IMPORT] input error: %v", err)
	}
	if *fromIAFetch != "" {
		logIAFetchSource(*fromIAFetch, *fromIAFetchBase, *markDoneFlag)
	}

	if opts.dryRun {
		if opts.follow > 0 {
			log.Printf("[MBOX-IMPORT] -follow %v is ignored in a dry run: one scan", opts.follow)
			opts.follow = 0
		}
		sink := newCountingSink()
		res := importScans(planned, scan, opts, sink, stop, nil)
		res.InputErrors += len(expandErrs)
		res.Inputs += len(expandErrs)
		logDryRunGroups(sink.groups)
		logTotals(res)
		lastRun = res
		return res.exitCode()
	}

	if len(planned) == 0 && opts.follow <= 0 {
		// nothing to import (empty directory, every input already .done, or only missing paths)
		log.Printf("[MBOX-IMPORT] no inputs to import")
		res := &runSummary{Inputs: len(expandErrs), InputErrors: len(expandErrs)}
		logTotals(res)
		lastRun = res
		return res.exitCode()
	}

	cfg := database.DefaultDBConfig()
	cfg.DataDir = opts.dataDir
	cfg.BackupDir = filepath.Join(opts.dataDir, "backups")
	cfg.MaxDBbatch = *maxBatch // articles per group database transaction (db_batch.go)
	cfg.MaxQueued = queueSize  // queued over all groups before the batch divider brakes (db_batch.go)
	cfg.DisableThreading = *noThreading
	cfg.PageSize = *pageSize
	cfg.ConvertPageSize = *convertPS
	cfg.ConvertPageSizeMaxMB = *convertPSMaxMB
	cfg.ConvertPageSizeMinMB = *convertPSMinMB
	if *convertPS {
		log.Printf("[MBOX-IMPORT] -convert-pagesize: group databases are rewritten with %d byte pages when first opened (min %d MiB, max %d MiB, 0 = no limit)", *pageSize, *convertPSMinMB, *convertPSMaxMB)
	}
	if *noThreading {
		log.Printf("[MBOX-IMPORT] -no-threading: articles are stored without threads; run recover-db -rebuild-threads for each imported group afterwards")
	}
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		log.Printf("[MBOX-IMPORT] Failed to initialize database: %v", err)
		return 1
	}
	var proc *processor.Processor
	defer func() {
		if !shutdown(proc, db) && code == 0 {
			code = 1
		}
	}()

	if opts.hostname != "" {
		if err := processor.SetHostname(opts.hostname, db); err != nil {
			log.Printf("[MBOX-IMPORT] failed to set NNTP hostname: %v", err)
			return 1
		}
	}
	hashLen, err := lockShortHashLen(db, opts.useShortHashLen)
	if err != nil {
		log.Printf("[MBOX-IMPORT] %v", err)
		return 1
	}
	processor.HistoryStop = stop
	defer func() { processor.HistoryStop = nil }()
	proc, err = newProcessor(db, hashLen)
	if err != nil {
		log.Printf("[MBOX-IMPORT] failed to create the processor: %v", err)
		proc = nil
		return 1
	}
	opts.keepXref = proc.CopyXrefMode // read once by NewProcessorE

	db.StartCleanfeed(config.CleanfeedImporter)
	res := importScans(planned, scan, opts, newProcessorSink(db, proc, stop), stop, track)
	res.InputErrors += len(expandErrs)
	res.Inputs += len(expandErrs)
	logTotals(res)
	lastRun = res
	return res.exitCode()
}

// checkIAFetchFlags checks the flag combinations of -from-iafetch (plan mbox-import-tracking)
// and returns the message of exit code 2, or "" when the command line is fine.
//
// -from-iafetch-base, -verify-md5 and -follow only mean something for the inputs of
// iafetch's database: the base resolves its relative paths, the md5 to check against comes
// from it, and a list of positional inputs is not scanned again. -from-iafetch needs the
// tracking database, because without it a scan has no memory and would import every
// recorded file again — except in a dry run, which imports nothing and opens no database
// at all, so -dry-run -trackdb off is fine there.
func checkIAFetchFlags(dbPath, base string, verifyMD5 bool, follow time.Duration, args int, trackPath string, dryRun bool) string {
	if dbPath == "" {
		switch {
		case base != "":
			return "-from-iafetch-base needs -from-iafetch"
		case verifyMD5:
			return "-verify-md5 needs -from-iafetch: only iafetch's database records an md5 to check against"
		case follow != 0:
			return "-follow needs -from-iafetch: a list of positional inputs is not scanned again"
		}
		return ""
	}
	switch {
	case args > 0:
		return "-from-iafetch and positional inputs exclude each other"
	case trackPath == "" && !dryRun:
		return "-from-iafetch needs the tracking database: with -trackdb off every scan would import every recorded file again"
	case follow < 0:
		return fmt.Sprintf("-follow %v is negative", follow)
	}
	return ""
}

// logIAFetchSource logs the one line a -from-iafetch run says about its source: the mirror
// is only read, so no input is renamed, whatever -mark-done says (runOptions.markDone is
// already false by then). markDoneFlag is the value the command line asked for.
func logIAFetchSource(dbPath, base string, markDoneFlag bool) {
	where := "paths as recorded: absolute, a relative one needs -from-iafetch-base"
	if base != "" {
		where = fmt.Sprintf("relative paths resolved under %q", base)
	}
	if markDoneFlag {
		log.Printf("[MBOX-IMPORT] -from-iafetch %q (%s): read-only, -mark-done is ignored (the tracking database holds the import state)", dbPath, where)
		return
	}
	log.Printf("[MBOX-IMPORT] -from-iafetch %q (%s): read-only, nothing is renamed (-mark-done was already off)", dbPath, where)
}

// lockShortHashLen returns the stored short hash length, storing want on the first run.
func lockShortHashLen(db *database.Database, want int) (int, error) {
	locked, isLocked, err := db.GetHistoryUseShortHashLen(want)
	if err != nil {
		return 0, fmt.Errorf("failed to get locked history hash length: %w", err)
	}
	if !isLocked {
		log.Printf("[MBOX-IMPORT] Locking UseShortHashLen to %d (first run)", want)
		if err := db.SetHistoryUseShortHashLen(want); err != nil {
			return 0, fmt.Errorf("failed to lock history hash length: %w", err)
		}
		return want, nil
	}
	if want != locked {
		log.Printf("[MBOX-IMPORT] WARNING: -useshorthashlen %d differs from the locked value %d: using the locked value", want, locked)
	}
	return locked, nil
}

// notifyShutdown returns a channel that is closed on SIGINT or SIGTERM, and stop, which ends the
// watcher goroutine and the signal notification (call it once, when the run returns).
func notifyShutdown() (shutdownChan <-chan struct{}, stop func()) {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	closeChan := make(chan struct{})
	runDone := make(chan struct{})

	go func() {
		select {
		case sig := <-sigChan:
			log.Printf("[MBOX-IMPORT] Received %v: finishing the current article, then shutting down...", sig)
			close(closeChan)
			// a second signal gets the default action (terminates the process)
			signal.Stop(sigChan)
		case <-runDone:
		}
	}()
	return closeChan, func() {
		close(runDone)
		signal.Stop(sigChan)
	}
}

// shutdown closes the processor (flushes the history) first, then stops the database
// background workers and the database. It reports false on any error.
func shutdown(proc *processor.Processor, db *database.Database) bool {
	ok := true
	if proc != nil {
		if err := proc.Close(); err != nil {
			log.Printf("[MBOX-IMPORT] Warning: failed to close the processor: %v", err)
			ok = false
		}
	}
	close(db.StopChan)
	db.WG.Wait()
	if err := db.Shutdown(); err != nil {
		log.Printf("[MBOX-IMPORT] Failed to shutdown database: %v", err)
		return false
	}
	log.Printf("[MBOX-IMPORT] Database shutdown successfully")
	return ok
}

// Bounds of -max-queue: the hardcoded limits of the batch writer (database.NewSQ3batch).
const (
	minBatchQueue = 16
	maxBatchQueue = 100000
)

// batchQueueSize is the MaxQueued value for the batch writer. maxQueue != 0 is taken as given.
// Otherwise it is twice parallel*maxBatch, at least the database default: the batch divider
// stops accepting articles at 80 % of MaxQueued and resumes at 20 %, and a group's batch is
// committed early only once that group has maxBatch articles queued. With the default (1280)
// and several inputs none of the groups ever fills a batch, so every article waits for the
// 3-second fallback timer. Twice the sum leaves room for the batches that are being
// committed: their articles stay counted until the commit is done.
func batchQueueSize(parallel, maxBatch, maxQueue int) int {
	if maxQueue != 0 {
		return maxQueue
	}
	n := 2 * parallel * maxBatch
	if floor := database.DefaultDBConfig().MaxQueued; n < floor {
		n = floor
	}
	if n > maxBatchQueue {
		n = maxBatchQueue
	}
	return n
}

// usage prints the command line help.
func usage(fs *flag.FlagSet) {
	out := fs.Output()
	fmt.Fprintln(out, "Usage: mbox-importer [flags] INPUT...")
	fmt.Fprintln(out, "       mbox-importer [flags] -from-iafetch DB [-from-iafetch-base DIR]   (inputs from iafetch's download database)")
	fmt.Fprintln(out, "       mbox-importer [flags] -status [-json]   (prints the tracking database, imports nothing)")
	fmt.Fprintln(out, "       mbox-importer -data DIR [-dry-run] [-force-stale-runs] -drop-empty-groups FILE   (deletes the listed groups without articles, imports nothing)")
	fmt.Fprintln(out, "  INPUT: NAME.mbox, NAME.bag, NAME.mbox.gz, NAME.mbox.zip, NAME.mbox.7z (via -7z),")
	fmt.Fprintln(out, "         UAT archives NAME.usenet, NAME.usenet.xz (via -xz), NAME.usenet.7z (via -7z), all via -zstd (left out with -skip-uat),")
	fmt.Fprintln(out, "         disc images IMAGE.iso, IMAGE.cdr, IMAGE.sqsh, IMAGE.img (news spools, unpacked into -tmpdir via -7z),")
	fmt.Fprintln(out, "         a directory (its *.mbox* / *.bag* / *.usenet* files not ending in .done, sorted by name),")
	fmt.Fprintln(out, "         or, with -spool, a directory or SPOOL.zip read as a news spool (one article per file)")
	fmt.Fprintln(out, "Examples:")
	fmt.Fprintln(out, "  mbox-importer -dry-run de.comm.internet.commerce.mbox")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -nntphostname news.example.org de.comm.internet.commerce.mbox")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -group local.archive /archive/usenet/de.comm/")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -tmpdir /big/tmp pl.comp.lang.c.usenet.xz")
	fmt.Fprintln(out, "  mbox-importer -dry-run -tmpdir /big/tmp NN_1992_16.iso                            # analyse a CD image first")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -tmpdir /big/tmp utzoo.sqsh                  # -tmpdir needs the unpacked size")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -spool /mnt/netnews-cd NN_1992_25.zip        # a mounted image and a zipped spool")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -parallel 4 -max-batch 500 /archive/usenet/")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -group-from-name -parallel 4 /archive/uat-mbox/   # de.comm.foo.mbox.gz -> de.comm.foo")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -status                                         # what the tracking database knows")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -convert-pagesize -convert-pagesize-max-mb 2048 /archive/usenet/   # convert the touched groups to -sqlite-page-size")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -dry-run -drop-empty-groups empty.txt          # then again without -dry-run")
	fmt.Fprintln(out, "  mbox-importer -data ./data-test-mbox -from-iafetch /archive.org/.iafetch/iafetch.sqlite -group-from-name -parallel 4 -follow 10m")
	fmt.Fprintln(out, "Exit codes: 0 ok, 1 input, article, commit or database error, 2 bad command line, 130 stopped by a signal")
	fmt.Fprintln(out, "Flags:")
	fs.PrintDefaults()
}
