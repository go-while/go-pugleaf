// backup-importer imports the articles of an old go-pugleaf data folder (a backup: the group
// databases db/<md5>/<group>.db and cfg/pugleaf.sq3) that an installed go-pugleaf does not
// store yet. -check only reports, per group, how many articles of the backup are missing in the
// installed data directory; without -check the missing articles are stored through the
// processor's bulk path, the store path of the fetcher and the other importers. The backup is
// only read, never written (backup.go). The presence check is batched: one query per
// -max-batch message-ids (GroupDB.LookupMsgIdsInArticlesDB), never one per article.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/processor"
)

var appVersion = "-unset-"

// maxParallel bounds -parallel.
const maxParallel = 32

// Bounds of -max-queue: the hardcoded limits of the batch writer (database.NewSQ3batch).
const (
	minBatchQueue = 16
	maxBatchQueue = 100000
)

// options are the settings of one run.
type options struct {
	backupDir     string
	dataDir       string
	tmpDir        string
	hostname      string
	check         bool
	groups        []string // -groups patterns (path.Match), empty = all
	createMissing bool
	noThreading   bool
	history       bool
	maxBatch      int
	parallel      int
	commitTimeout time.Duration
}

// lastRun is the summary of the last runWith (tests).
var lastRun *runSummary

func main() {
	os.Exit(runWith(os.Args[1:], nil))
}

// runWith parses args and runs the check or the import; it returns the process exit code
// (0 ok, 1 error, 2 bad command line, 130 stopped by a signal). stopChan == nil installs the
// SIGINT/SIGTERM handler (tests pass their own channel).
func runWith(args []string, stopChan <-chan struct{}) (code int) {
	lastRun = nil
	config.AppVersion = appVersion
	database.NO_CACHE_BOOT = true // prevents booting caches
	database.DBidleTimeOut = 15 * time.Second

	fs := flag.NewFlagSet("backup-importer", flag.ContinueOnError)
	var (
		showHelp      = fs.Bool("help", false, "Show the usage and exit")
		backupDir     = fs.String("backup", "", "the old go-pugleaf data folder to import from (cfg/pugleaf.sq3 and db/<md5>/<group>.db); only read, never written (required)")
		dataDir       = fs.String("data", "./data", "the installed go-pugleaf data directory the articles go into (pass it explicitly)")
		tmpDir        = fs.String("tmpdir", "", "directory for the temporary copy of a backup database that has a pending -wal or -journal (\"\" = system temp dir); the backup itself is never written")
		check         = fs.Bool("check", false, "dry run: report per backup group how many of its articles the installed data directory is missing, of those how many the import would refuse, and whether the group is in its main database (and would be created); opens every database read-only and writes no data (for an installed database with a -wal next to it SQLite may create its -shm file)")
		groupsFlag    = fs.String("groups", "", "only these groups: a comma-separated list of names or shell patterns (comp.lang.*,sci.physics.research); \"\" = every group of the backup")
		createMissing = fs.Bool("create-missing-groups", false, "create a backup group the installed main database does not have (active, posting allowed, the backup's description) at its first article that passes the checks, and import it (a group with no importable article is not created); without the flag such a group is skipped and listed")
		noThreading   = fs.Bool("no-threading", false, "store articles without threading them (no threads, thread_cache or reply_count updates); run recover-db -rebuild-threads for each imported group afterwards. Intended for this import: on")
		useHistory    = fs.Bool("history", false, "maintain the message-id history index (<data>/history) for the imported articles. Intended for this import: off (-history=false, the default)")
		hostname      = fs.String("nntphostname", "", "your NNTP hostname, only for a data directory that has none stored yet (must resolve in DNS); later runs use the stored value")
		maxBatch      = fs.Int("max-batch", 1000, fmt.Sprintf("message-ids looked up per query and articles handed to the batch writer per step (%d-%d); the batch writer commits as many per group database transaction", database.MinDBbatch, database.MaxDBbatchCap))
		parallel      = fs.Int("parallel", 1, fmt.Sprintf("groups imported or checked at the same time (1-%d); keep 1 on a disk-bound host", maxParallel))
		maxQueue      = fs.Int("max-queue", 0, fmt.Sprintf("articles the batch writer may hold queued over all groups (%d-%d; 0 = 2 x parallel x max-batch, at least 1280)", minBatchQueue, maxBatchQueue))
		commitTimeout = fs.Duration("commit-timeout", 30*time.Minute, "per step: how long to wait until the batch writer committed the articles handed to it (0 = no limit)")
	)
	fs.Usage = func() { usage(fs) }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showHelp {
		fs.Usage()
		return 0
	}
	bad := func(format string, a ...any) int {
		fmt.Fprintf(fs.Output(), "backup-importer: "+format+"\n", a...)
		return 2
	}
	if fs.NArg() > 0 {
		return bad("unexpected arguments %q (the backup is -backup DIR)", fs.Args())
	}
	if *backupDir == "" {
		return bad("-backup is required")
	}
	if st, err := os.Stat(*backupDir); err != nil || !st.IsDir() {
		return bad("-backup %q is not a directory", *backupDir)
	}
	if same, err := sameDir(*backupDir, *dataDir); err != nil {
		return bad("%v", err)
	} else if same {
		return bad("-backup and -data are the same directory")
	}
	if *maxBatch < database.MinDBbatch || *maxBatch > database.MaxDBbatchCap {
		return bad("-max-batch %d is not in %d-%d", *maxBatch, database.MinDBbatch, database.MaxDBbatchCap)
	}
	if *parallel < 1 || *parallel > maxParallel {
		return bad("-parallel %d is not in 1-%d", *parallel, maxParallel)
	}
	if *maxQueue != 0 && (*maxQueue < minBatchQueue || *maxQueue > maxBatchQueue) {
		return bad("-max-queue %d is not 0 or in %d-%d", *maxQueue, minBatchQueue, maxBatchQueue)
	}
	if *commitTimeout < 0 {
		return bad("-commit-timeout %v is negative", *commitTimeout)
	}
	patterns, err := parseGroupPatterns(*groupsFlag)
	if err != nil {
		return bad("%v", err)
	}
	opts := &options{
		backupDir:     *backupDir,
		dataDir:       *dataDir,
		tmpDir:        *tmpDir,
		hostname:      *hostname,
		check:         *check,
		groups:        patterns,
		createMissing: *createMissing,
		noThreading:   *noThreading,
		history:       *useHistory,
		maxBatch:      *maxBatch,
		parallel:      *parallel,
		commitTimeout: *commitTimeout,
	}

	stop := stopChan
	if stop == nil {
		sigStop, stopSignals := notifyShutdown()
		defer stopSignals()
		stop = sigStop
	}

	mode := "import"
	if opts.check {
		mode = "check (read-only)"
	}
	log.Printf("[BACKUP-IMPORT] Starting go-pugleaf backup-importer (version %s): %s of %q into %q, parallel=%d max-batch=%d no-threading=%t history=%t",
		config.AppVersion, mode, opts.backupDir, opts.dataDir, opts.parallel, opts.maxBatch, opts.noThreading, opts.history)
	if !opts.check && (!opts.noThreading || opts.history) {
		log.Printf("[BACKUP-IMPORT] note: the intended flags for a backup import are -no-threading -history=false")
	}

	scan, err := scanBackup(opts.backupDir, opts.tmpDir)
	if err != nil {
		log.Printf("[BACKUP-IMPORT] %v", err)
		return 1
	}
	groups := filterGroups(scan.Groups, opts.groups)
	for _, f := range scan.Unmapped {
		log.Printf("[BACKUP-IMPORT] skipped %s: its newsgroup name is neither in the backup's newsgroups table nor in the Newsgroups header of its first articles", f)
	}
	log.Printf("[BACKUP-IMPORT] backup: %d group databases (%d selected), %d without a known name", len(scan.Groups)+len(scan.Unmapped), len(groups), len(scan.Unmapped))

	var sum *runSummary
	if opts.check {
		sum = runCheck(groups, opts, stop)
	} else {
		sum = runImportDB(groups, opts, *maxQueue, stop)
	}
	sum.Unmapped = len(scan.Unmapped)
	logTotals(sum, opts.check)
	lastRun = sum
	return sum.exitCode()
}

// runImportDB opens the installed data directory and imports groups; the processor and the
// database are shut down on every path.
func runImportDB(groups []backupGroup, opts *options, maxQueue int, stop <-chan struct{}) (sum *runSummary) {
	sum = &runSummary{}
	history.ENABLE_HISTORY = opts.history // read once by NewHistory
	database.GlobalDateParser = processor.ParseNNTPDate

	cfg := database.DefaultDBConfig()
	cfg.DataDir = opts.dataDir
	cfg.BackupDir = filepath.Join(opts.dataDir, "backups")
	cfg.MaxDBbatch = opts.maxBatch
	cfg.MaxQueued = batchQueueSize(opts.parallel, opts.maxBatch, maxQueue)
	cfg.DisableThreading = opts.noThreading
	if opts.noThreading {
		log.Printf("[BACKUP-IMPORT] -no-threading: articles are stored without threads; run recover-db -rebuild-threads for each imported group afterwards")
	}
	if !opts.history {
		log.Printf("[BACKUP-IMPORT] -history=false: the history index is neither read nor written")
	}
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		log.Printf("[BACKUP-IMPORT] Failed to open the database: %v", err)
		sum.Fatal = true
		return sum
	}
	var proc *processor.Processor
	defer func() {
		if !shutdown(proc, db) {
			sum.Fatal = true
		}
	}()
	if opts.hostname != "" {
		if err := processor.SetHostname(opts.hostname, db); err != nil {
			log.Printf("[BACKUP-IMPORT] failed to set the NNTP hostname: %v", err)
			sum.Fatal = true
			return sum
		}
	}
	hashLen, err := shortHashLen(db, opts.history)
	if err != nil {
		log.Printf("[BACKUP-IMPORT] %v", err)
		sum.Fatal = true
		return sum
	}
	proc, err = newProcessor(db, hashLen)
	if err != nil {
		log.Printf("[BACKUP-IMPORT] failed to create the processor: %v", err)
		proc = nil
		sum.Fatal = true
		return sum
	}
	proc.History.EnableArticleAdmission() // a no-op with -history=false
	return runImport(groups, opts, &importer{db: db, proc: proc, stop: stop, opts: opts})
}

// defaultShortHashLen is the history's short hash length a data directory gets on its first
// run (mbox-importer -useshorthashlen default).
const defaultShortHashLen = 7

// shortHashLen returns the short hash length of the history index: the locked one, else the
// default. Only with the history on is the default locked on a first run, as mbox-importer does
// (lockShortHashLen); with -history=false nothing is written to the config.
func shortHashLen(db *database.Database, useHistory bool) (int, error) {
	locked, isLocked, err := db.GetHistoryUseShortHashLen(defaultShortHashLen)
	if err != nil {
		return 0, fmt.Errorf("failed to get the history hash length: %w", err)
	}
	if isLocked {
		return locked, nil
	}
	if !useHistory {
		return defaultShortHashLen, nil
	}
	log.Printf("[BACKUP-IMPORT] Locking UseShortHashLen to %d (first run)", defaultShortHashLen)
	if err := db.SetHistoryUseShortHashLen(defaultShortHashLen); err != nil {
		return 0, fmt.Errorf("failed to lock the history hash length: %w", err)
	}
	return defaultShortHashLen, nil
}

// newProcessor builds the processor; tests replace it. A nil pool is fine: the bulk path of
// ProcessArticle never uses the pool.
var newProcessor = func(db *database.Database, hashLen int) (*processor.Processor, error) {
	return processor.NewProcessorE(db, nil, hashLen)
}

// shutdown closes the processor (flushes the history) first, then stops the database
// background workers and the database. It reports false on any error.
func shutdown(proc *processor.Processor, db *database.Database) bool {
	ok := true
	if proc != nil {
		if err := proc.Close(); err != nil {
			log.Printf("[BACKUP-IMPORT] Warning: failed to close the processor: %v", err)
			ok = false
		}
	}
	close(db.StopChan)
	db.WG.Wait()
	if err := db.Shutdown(); err != nil {
		log.Printf("[BACKUP-IMPORT] Failed to shut down the database: %v", err)
		return false
	}
	log.Printf("[BACKUP-IMPORT] Database shutdown successfully")
	return ok
}

// batchQueueSize is the MaxQueued value of the batch writer (as mbox-importer): maxQueue != 0
// as given, else twice parallel*maxBatch, at least the database default, at most the cap.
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

// sameDir reports whether a and b name the same existing directory (b may not exist yet).
func sameDir(a, b string) (bool, error) {
	sa, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	sb, err := os.Stat(b)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(sa, sb), nil
}

// parseGroupPatterns splits -groups into its patterns and checks each.
func parseGroupPatterns(s string) ([]string, error) {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if _, err := path.Match(p, ""); err != nil {
			return nil, fmt.Errorf("-groups pattern %q: %v", p, err)
		}
		if !strings.ContainsAny(p, "*?[") && !common.IsValidGroupName(p) {
			return nil, fmt.Errorf("-groups %q is not a valid newsgroup name", p)
		}
		out = append(out, p)
	}
	return out, nil
}

// filterGroups returns the groups matching one of patterns (all when there is none).
func filterGroups(groups []backupGroup, patterns []string) []backupGroup {
	if len(patterns) == 0 {
		return groups
	}
	var out []backupGroup
	for _, g := range groups {
		for _, p := range patterns {
			if ok, _ := path.Match(p, g.Name); ok {
				out = append(out, g)
				break
			}
		}
	}
	return out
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
			log.Printf("[BACKUP-IMPORT] Received %v: finishing the current step (its commit is awaited), then shutting down...", sig)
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

// usage prints the command line help.
func usage(fs *flag.FlagSet) {
	out := fs.Output()
	fmt.Fprintln(out, "Usage: backup-importer -backup DIR -data DIR [-check] [flags]")
	fmt.Fprintln(out, "  Imports the articles of an old go-pugleaf data folder (DIR/cfg/pugleaf.sq3, DIR/db/<md5>/<group>.db)")
	fmt.Fprintln(out, "  that the installed data directory does not store yet, through the processor's bulk path.")
	fmt.Fprintln(out, "  The backup is only read (SQLite mode=ro&immutable=1; a database with a pending -wal or -journal")
	fmt.Fprintln(out, "  is read from a temporary copy). The backup must not change while the tool runs: start it after the")
	fmt.Fprintln(out, "  copy of the backup (e.g. an rsync) has finished. Re-running imports nothing twice: what is stored is skipped.")
	fmt.Fprintln(out, "  Intended for a backup import: -no-threading -history=false, then recover-db -rebuild-threads per group.")
	fmt.Fprintln(out, "Examples:")
	fmt.Fprintln(out, "  backup-importer -backup /bak/old-data -data ./data-test-bak -check")
	fmt.Fprintln(out, "  backup-importer -backup /bak/old-data -data ./data-test-bak -no-threading -history=false")
	fmt.Fprintln(out, "  backup-importer -backup /bak/old-data -data ./data-test-bak -no-threading -history=false -groups 'comp.lang.*' -create-missing-groups")
	fmt.Fprintln(out, "Exit codes: 0 ok, 1 group, commit or database error, 2 bad command line, 130 stopped by a signal")
	fmt.Fprintln(out, "Flags:")
	fs.PrintDefaults()
}
