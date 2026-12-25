package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/processor"
)

// GroupResult tracks the result of checking/repairing a newsgroup database
type GroupResult struct {
	Name                   string
	Status                 string // "OK", "INCONSISTENT", "REPAIRED", "FAILED", "EMPTY", "ERROR"
	InitialInconsistencies bool
	FinalInconsistencies   bool
	ArticleCount           int64
	ErrorMessage           string
}

var appVersion = "-unset-"

// query_rewriteDateSent is the -rewritedates update: it writes only date_sent and never
// touches the hide/spam flags (A-ops-5).
const query_rewriteDateSent = "UPDATE articles SET date_sent = ? WHERE article_num = ?"

// recoverExitTimeout bounds the wait for background goroutines in recoverExit.
const recoverExitTimeout = 60 * time.Second

var recoverStopOnce sync.Once

// resolveRecoverDataDir returns the data directory to open. -db is a deprecated alias of
// -data: given alone it is used; given together with a different -data it is an error.
// dbSet/dataSet report whether the flag was given on the command line (flag.Visit).
func resolveRecoverDataDir(dbFlag, dataFlag string, dbSet, dataSet bool) (string, error) {
	if dbSet && !dataSet {
		return dbFlag, nil
	}
	if dbSet && dataSet && filepath.Clean(dbFlag) != filepath.Clean(dataFlag) {
		return "", fmt.Errorf("-db is a deprecated alias of -data; they disagree (-db %q, -data %q)", dbFlag, dataFlag)
	}
	return dataFlag, nil
}

// recoverWriteModes lists the requested modes that write to the databases.
func recoverWriteModes(repair, rebuildThreads, rewriteDates, reorderByDateSent bool) []string {
	var modes []string
	if repair {
		modes = append(modes, "-repair")
	}
	if rebuildThreads {
		modes = append(modes, "-rebuild-threads")
	}
	if rewriteDates {
		modes = append(modes, "-rewritedates")
	}
	if reorderByDateSent {
		modes = append(modes, "-reorder-by-datesent")
	}
	return modes
}

// groupsWithFile returns the newsgroups that have a group database file, and how many have
// none. The modes that open every group ask first: GetGroupDB creates the file of a group
// that never got an article.
func groupsWithFile(db *database.Database, newsgroups []*models.Newsgroup) (kept []*models.Newsgroup, missing int) {
	for _, ng := range newsgroups {
		if _, err := os.Stat(database.GroupDBFile(db.GetDataDir(), ng.Name)); errors.Is(err, os.ErrNotExist) {
			missing++
			continue
		}
		kept = append(kept, ng)
	}
	return kept, missing
}

// recoverExit tears the database down (close StopChan once, wait for the background
// goroutines up to recoverExitTimeout, Shutdown) and exits with code.
func recoverExit(db *database.Database, code int) {
	if db != nil {
		recoverStopOnce.Do(func() {
			if db.StopChan != nil {
				close(db.StopChan)
			}
		})
		if db.WG != nil {
			done := make(chan struct{})
			go func() {
				db.WG.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(recoverExitTimeout):
				log.Printf("[RECOVER] background goroutines did not stop within %v, shutting down anyway", recoverExitTimeout)
			}
		}
		if err := db.Shutdown(); err != nil {
			log.Printf("[RECOVER] database shutdown failed: %v", err)
			if code == 0 {
				code = 1
			}
		}
	}
	os.Exit(code)
}

// splitGroupNames splits the -group value (one name or a comma separated list) into
// trimmed, non-empty names.
func splitGroupNames(arg string) []string {
	var names []string
	for _, name := range strings.Split(arg, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

// resolveNamedGroups looks every name up in the main database (A-ops-8): GetGroupDB would
// create an empty group database for a name that is not a newsgroup. Unknown names are
// returned in unknown; any other lookup error is returned as err.
func resolveNamedGroups(db *database.Database, names []string) (found []*models.Newsgroup, unknown []string, err error) {
	for _, name := range names {
		ng, err := db.MainDBGetNewsgroup(name)
		if errors.Is(err, sql.ErrNoRows) {
			unknown = append(unknown, name)
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("failed to look up newsgroup '%s': %w", name, err)
		}
		found = append(found, ng)
	}
	return found, unknown, nil
}

// shouldRewrite reports whether a stored date_sent differs from the strictly re-parsed
// date_string by more than one second. A date_string the strict parser rejects (ok false)
// is never rewritten.
func shouldRewrite(ok bool, reparsed, stored time.Time) bool {
	if !ok {
		return false
	}
	diff := reparsed.UTC().Sub(stored.UTC())
	if diff < 0 {
		diff = -diff
	}
	return diff > time.Second
}

func main() {
	config.AppVersion = appVersion
	database.NO_CACHE_BOOT = true // prevents booting caches
	log.Printf("go-pugleaf Database Recovery Tool (version: %s)", config.AppVersion)
	var (
		dbPath              = flag.String("db", "", "deprecated alias of -data")
		newsgroup           = flag.String("group", "$all", "Newsgroup name to check (required) (\\$all to check for all or news.* to check for all in that hierarchy)")
		verbose             = flag.Bool("v", true, "Verbose output")
		repair              = flag.Bool("repair", false, "Attempt to repair detected inconsistencies")
		parseDates          = flag.Bool("parsedates", false, "Check and log date parsing differences between date_string and date_sent")
		rewriteDates        = flag.Bool("rewritedates", false, "Rewrite incorrect dates (requires -parsedates)")
		rebuildThreads      = flag.Bool("rebuild-threads", false, "Rebuild all thread relationships from scratch (destructive)")
		threadPending       = flag.Bool("thread-pending", false, "Thread only the articles that are in no thread yet (stored by a -no-threading fetch or import), in article-number order, -thread-chunk articles per transaction; resumable, keeps existing threads; may run while a -no-threading fetcher or importer writes the group, not while a writer that threads (fetcher or importer without -no-threading, a server storing posts with threads) does")
		threadChunk         = flag.Int("thread-chunk", database.LazyThreadDefaultChunk, "use with -thread-pending: articles per transaction")
		maxPar              = flag.Int("max-par", 1, "use with -rebuild-threads or -thread-pending to process N newsgroups")
		dataDir             = flag.String("data", "./data", "Data directory to open (the write modes require it given explicitly)")
		scanOutOfOrderCheck = flag.Bool("scan-out-of-order-overview", false, "Scan newsgroups for articles with out-of-order date_sent values")
		reorderByDateSent   = flag.Bool("reorder-by-datesent", false, "Reorder all articles by date_sent and write to new database file with .new extension")
		force               = flag.Bool("force", false, "Required, together with an explicit -data (or the deprecated -db), by the write modes -repair, -rebuild-threads, -thread-pending, -rewritedates, -reorder-by-datesent, -convert-pagesize; turns the -merge-case-variants dry run into the merge")
		convertPageSize     = flag.Bool("convert-pagesize", false, "Rewrite the group databases of -group with the page size -sqlite-page-size (VACUUM; needs up to about twice the file size in extra disk space while it runs) and exit; a database another process has open is skipped (stop the web, NNTP server, fetcher and importers first)")
		pageSize            = flag.Int("sqlite-page-size", database.DefaultSQLitePageSize, "SQLite page size for -convert-pagesize and for group databases created by this run (a power of two, 4096-65536)")
		convertMaxMB        = flag.Int("convert-pagesize-max-mb", 0, "With -convert-pagesize: leave group databases larger than this many MiB as they are (0 = no limit)")
		convertMinMB        = flag.Int("convert-pagesize-min-mb", database.DefaultConvertPageSizeMinMB, "With -convert-pagesize: leave group databases smaller than this many MiB as they are, only counted (0 = no minimum): a small database grows with large pages")
		convertLargestFirst = flag.Bool("convert-largest-first", false, "With -convert-pagesize: convert the largest group databases first")
		mergeCaseVariants   = flag.Bool("merge-case-variants", false, "List newsgroups whose names differ only in case (-group: $all, prefix* or a name, compared lowercased; needs an explicit -data); with -force merge each into its lowercase spelling (created if missing, active if any spelling was): articles copied (message-ids it has are skipped, its rows without a body filled), history re-pointed, threads rebuilt, section/favorite/post_queue rows moved, then the variant's database files and newsgroups row removed; its spam list rows and user spam flags are dropped (the articles keep their spam/hide counters). No backup: snapshot first; after a crash run it again. Stop every writer first (importers, fetcher, web server, NNTP server: a post or feed article that reaches a variant after its copy is deleted with it) and do not run expire-news during the merge; start them again afterwards")
	)
	flag.Parse()

	dbSet, dataSet := false, false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "db":
			dbSet = true
		case "data":
			dataSet = true
		}
	})
	resolvedDataDir, err := resolveRecoverDataDir(*dbPath, *dataDir, dbSet, dataSet)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(2)
	}

	if resolvedDataDir == "" || *newsgroup == "" {
		fmt.Fprintf(os.Stderr, "Usage: %s -data <data-directory> -group <newsgroup-name> [options]\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "\nOptions:\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nExample:\n")
		fmt.Fprintf(os.Stderr, "  %s -data /path/to/data -group comp.lang.go\n", os.Args[0])
		os.Exit(1)
	}

	// Validate flag combinations
	if *rewriteDates && !*parseDates {
		fmt.Fprintf(os.Stderr, "Error: -rewritedates requires -parsedates flag\n")
		os.Exit(1)
	}
	// Every mode ends the run when it is done, so a second one would be skipped without a word.
	modeCount := 0
	for _, on := range []bool{*repair, *rebuildThreads, *threadPending, *parseDates, *scanOutOfOrderCheck, *reorderByDateSent, *convertPageSize, *mergeCaseVariants} {
		if on {
			modeCount++
		}
	}
	if modeCount > 1 {
		fmt.Fprintf(os.Stderr, "Error: one mode per run (-repair, -rebuild-threads, -thread-pending, -parsedates, -scan-out-of-order-overview, -reorder-by-datesent, -convert-pagesize, -merge-case-variants); nothing was opened or changed.\n")
		os.Exit(2)
	}
	if *verbose {
		log.SetFlags(log.LstdFlags | log.Lshortfile)
	}

	if *maxPar < 1 {
		fmt.Fprintf(os.Stderr, "Error: -max-par %d must be at least 1\n", *maxPar)
		os.Exit(2)
	}
	if !database.ValidSQLitePageSize(*pageSize) || *convertMaxMB < 0 || *convertMinMB < 0 {
		fmt.Fprintf(os.Stderr, "Error: -sqlite-page-size %d must be a power of two in %d-%d, -convert-pagesize-min-mb %d / -max-mb %d must not be negative\n",
			*pageSize, database.MinSQLitePageSize, database.MaxSQLitePageSize, *convertMinMB, *convertMaxMB)
		os.Exit(2)
	}

	// Write modes need an explicit data directory and -force (D13)
	modes := recoverWriteModes(*repair, *rebuildThreads, *rewriteDates, *reorderByDateSent)
	if *convertPageSize {
		modes = append(modes, "-convert-pagesize")
	}
	if *threadPending {
		modes = append(modes, "-thread-pending")
	}
	if *mergeCaseVariants {
		if len(modes) > 0 || *parseDates || *scanOutOfOrderCheck {
			fmt.Fprintf(os.Stderr, "Error: -merge-case-variants is a mode of its own: no other mode with it\n")
			os.Exit(2)
		}
		if !(dbSet || dataSet) {
			fmt.Fprintf(os.Stderr, "Error: -merge-case-variants needs an explicit -data <dir>, also to list\n")
			os.Exit(2)
		}
		if *force {
			modes = append(modes, "-merge-case-variants") // without -force it only lists
		}
	}
	if len(modes) > 0 && (!(dbSet || dataSet) || !*force) {
		fmt.Fprintf(os.Stderr, "Refusing write modes %s on data directory '%s'\n", strings.Join(modes, " "), resolvedDataDir)
		fmt.Fprintf(os.Stderr, "The write modes require an explicit -data <dir> (or the deprecated -db) and -force; nothing was opened or changed.\n")
		os.Exit(2)
	}

	// Initialize configuration
	mainConfig := config.NewDefaultConfig()
	log.Printf("go-pugleaf Database Recovery Tool (version: %s)", mainConfig.AppVersion)

	// Initialize database connection
	dbConfig := database.DefaultDBConfig()
	dbConfig.DataDir = resolvedDataDir
	dbConfig.PageSize = *pageSize
	if *convertPageSize {
		// SQLite's process-wide temp directory (the VACUUM copy), set before the first connection
		if err := database.SetSQLiteTempDir(filepath.Join(resolvedDataDir, "db")); err != nil {
			log.Fatalf("-convert-pagesize: %v", err)
		}
	}

	db, err := database.OpenDatabase(dbConfig)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	if *mergeCaseVariants {
		recoverExit(db, runCaseMergeMode(db, resolvedDataDir, *newsgroup, *force, *verbose))
	}
	var newsgroups []*models.Newsgroup
	isWildcard := strings.HasSuffix(*newsgroup, "*")
	if *newsgroup != "$all" && *newsgroup != "" && !isWildcard {
		// a single name or a comma separated list; every name must be a known newsgroup
		// (A-ops-8: GetGroupDB would create an empty database for an unknown name)
		found, unknown, err := resolveNamedGroups(db, splitGroupNames(*newsgroup))
		if err != nil {
			log.Printf("%v", err)
			recoverExit(db, 1)
		}
		if len(unknown) > 0 {
			fmt.Fprintf(os.Stderr, "Error: unknown newsgroup(s): %s\n", strings.Join(unknown, ", "))
			recoverExit(db, 1)
		}
		newsgroups = found
	} else if isWildcard {
		// strip * from newsgroup and add only newsgroups matching the strings prefix
		prefix := strings.TrimSuffix(*newsgroup, "*")
		allGroups, err := db.MainDBGetAllNewsgroups()
		if err != nil {
			log.Printf("failed to get newsgroups from database: %v", err)
			recoverExit(db, 1)
		}
		for _, grp := range allGroups {
			if strings.HasPrefix(grp.Name, prefix) {
				newsgroups = append(newsgroups, grp)
			}
		}
	} else {
		newsgroups, err = db.MainDBGetAllNewsgroups()
		if err != nil {
			log.Printf("failed to get newsgroups from database: %v", err)
			recoverExit(db, 1)
		}
	}
	fmt.Printf("🔍 Starting Database Recovery Tool for go-pugleaf\n")
	fmt.Printf("=====================================\n")
	fmt.Printf("📂 Data Path: %s\n", resolvedDataDir)
	fmt.Printf("📊 Newsgroups:    %d\n", len(newsgroups))
	fmt.Printf("🔧 Repair Mode:   %v\n", *repair)
	fmt.Printf("🧵 Rebuild Threads: %v\n", *rebuildThreads)
	fmt.Printf("📅 Parse Dates:   %v\n", *parseDates)
	fmt.Printf("🔄 Rewrite Dates: %v\n", *rewriteDates)
	fmt.Printf("\n")
	// -convert-pagesize: convert the group database files and exit (SIGINT/SIGTERM stops
	// before the next group and interrupts a running VACUUM, which leaves that file as it was)
	if *convertPageSize {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		tot := convertGroupsPageSize(ctx, resolvedDataDir, newsgroups, *pageSize, *convertMinMB, *convertMaxMB, *convertLargestFirst)
		interrupted := ctx.Err() != nil
		stop()
		code := 0
		if tot.Failed > 0 || tot.Busy > 0 || interrupted {
			code = 1
		}
		recoverExit(db, code)
	}

	// If only thread rebuilding is requested, run that and exit
	if *rebuildThreads {
		if failed := rebuildThreadsOf(db, newsgroups, *maxPar, *verbose); failed > 0 {
			fmt.Printf("❌ Thread rebuild failed for %d newsgroups\n", failed)
			recoverExit(db, 1)
		}
		recoverExit(db, 0)
	}

	// -thread-pending: thread what a -no-threading run left unthreaded and exit
	if *threadPending {
		recoverExit(db, runThreadPending(db, newsgroups, *threadChunk, *maxPar))
	}

	// If only date parsing is requested, run that and exit
	if *parseDates {
		fmt.Printf("📅 Starting date parsing analysis...\n")
		fmt.Printf("=====================================\n")
		totals, err := checkAndFixDates(db, newsgroups, *rewriteDates, *verbose)
		fmt.Printf("\n📅 Date parsing analysis completed:\n")
		fmt.Printf("   Articles checked: %d\n", totals.Checked)
		fmt.Printf("   Date mismatches found: %d\n", totals.Mismatches)
		fmt.Printf("   Unparseable date strings: %d\n", totals.ParseFailures)
		if *rewriteDates {
			fmt.Printf("   Dates corrected: %d\n", totals.Fixed)
		}
		if err != nil {
			log.Printf("Date parsing analysis failed: %v", err)
			recoverExit(db, 1)
		}
		recoverExit(db, 0)
	}

	// If only out-of-order scan is requested, run that and exit
	if *scanOutOfOrderCheck {
		fmt.Printf("🔍 Starting out-of-order article scan...\n")
		fmt.Printf("=====================================\n")
		err := scanOutOfOrderOverview(db, newsgroups, *verbose)
		if err != nil {
			log.Printf("Out-of-order scan failed: %v", err)
			recoverExit(db, 1)
		}
		recoverExit(db, 0)
	}

	// If reorder-by-datesent is requested, run that and exit
	if *reorderByDateSent {
		fmt.Printf("🔄 Starting article reordering by date_sent...\n")
		fmt.Printf("=====================================\n")
		err := reorderArticlesByDateSent(db, newsgroups, *verbose, *maxPar)
		if err != nil {
			log.Printf("Article reordering failed: %v", err)
			recoverExit(db, 1)
		}
		recoverExit(db, 0)
	}

	// Initialize tracking variables
	var results []GroupResult
	var (
		totalGroups        = len(newsgroups)
		emptyGroups        = 0
		cleanGroups        = 0
		inconsistentGroups = 0
		repairedGroups     = 0
		failedGroups       = 0
		errorGroups        = 0
	)

	// Process each newsgroup
	for i, newsgroup := range newsgroups {
		fmt.Printf("🔍 [%d/%d] Checking newsgroup: %s\n", i+1, totalGroups, newsgroup.Name)
		result := GroupResult{Name: newsgroup.Name}

		// Run consistency check
		report, err := db.CheckDatabaseConsistency(newsgroup.Name)
		if err != nil {
			result.Status = "ERROR"
			result.ErrorMessage = err.Error()
			results = append(results, result)
			errorGroups++
			fmt.Printf("❌ Failed to check database consistency: %v\n\n", err)
			continue
		}

		// Print the report
		report.PrintReport()
		result.ArticleCount = report.ArticleCount
		result.InitialInconsistencies = report.HasInconsistencies

		if len(report.Errors) > 0 {
			result.Status = "ERROR"
			result.ErrorMessage = strings.Join(report.Errors, "; ")
			results = append(results, result)
			errorGroups++
			continue
		}

		// Skip empty newsgroups
		if report.ArticleCount == 0 && report.OverviewCount == 0 && report.ThreadCount == 0 {
			result.Status = "EMPTY"
			results = append(results, result)
			emptyGroups++
			fmt.Printf("📭 Empty newsgroup, skipping...\n\n")
			continue
		}

		if *repair && report.HasInconsistencies {
			fmt.Printf("🔧 Starting repair process...\n")
			fmt.Printf("📋 Issues detected:\n")

			// Show what specific problems we found
			if len(report.OrphanedThreads) > 0 {
				fmt.Printf("   🧵 %d orphaned thread entries\n", len(report.OrphanedThreads))
			}
			if len(report.OrphanedOverviews) > 0 {
				fmt.Printf("   📋 %d orphaned overview entries\n", len(report.OrphanedOverviews))
			}
			if len(report.MissingOverviews) > 0 {
				fmt.Printf("   ❌ %d missing overview entries\n", len(report.MissingOverviews))
			}
			if report.ArticleCount != report.OverviewCount {
				fmt.Printf("   📊 Article/overview count mismatch: %d articles vs %d overviews\n", report.ArticleCount, report.OverviewCount)
			}
			fmt.Printf("\n")

			if err := repairDatabase(db, newsgroup.Name, report); err != nil {
				result.Status = "FAILED"
				result.ErrorMessage = err.Error()
				results = append(results, result)
				failedGroups++
				fmt.Fprintf(os.Stderr, "❌ Repair failed for '%s': %v\n\n", newsgroup.Name, err)
				continue // Continue to next newsgroup instead of exiting
			}
			fmt.Printf("🔍 Repair completed. Re-running consistency check...\n\n")

			// Optionally rebuild threads after repair if there were thread-related issues
			if len(report.OrphanedThreads) > 0 {
				fmt.Printf("🧵 Rebuilding thread relationships after repair...\n")
				threadReport, err := db.RebuildThreadsFromScratch(newsgroup.Name, *verbose, nil)
				if err != nil {
					// the rebuild clears the thread tables first: a re-check would call the
					// group consistent although its threads are gone
					fmt.Printf("❌ Failed to rebuild threads: %v\n", err)
					result.Status = "FAILED"
					result.ErrorMessage = "thread rebuild after repair: " + err.Error()
					results = append(results, result)
					failedGroups++
					continue
				}
				fmt.Printf("✅ Thread rebuild completed: %d threads rebuilt from %d articles\n",
					threadReport.ThreadsRebuilt, threadReport.TotalArticles)
			}

			// Re-run consistency check after repair
			report, err = db.CheckDatabaseConsistency(newsgroup.Name)
			if err == nil && len(report.Errors) > 0 {
				err = errors.New(strings.Join(report.Errors, "; "))
			}
			if err != nil {
				result.Status = "ERROR"
				result.ErrorMessage = "Failed to re-check after repair: " + err.Error()
				//results = append(results, result)
				errorGroups++
				if report != nil {
					report.PrintReport()
				}
				fmt.Fprintf(os.Stderr, "❌ Failed to re-check consistency for '%s': %v\n\n", newsgroup.Name, err)
				recoverExit(db, 1) // !!! WE EXIT HERE!!! DO NOT CHANGE !!!
			}
			report.PrintReport()
			result.FinalInconsistencies = report.HasInconsistencies
		}

		if report.HasInconsistencies {
			result.Status = "INCONSISTENT"
			results = append(results, result)
			inconsistentGroups++

			// Show specific unfixable issues
			fmt.Printf("⚠️  Database still has inconsistencies after repair:\n")
			if !*repair {
				fmt.Printf("   💡 Run with -repair flag to attempt fixes\n")
			} else {
				fmt.Printf("   🔍 Issues found that couldn't be automatically fixed:\n")
				if report.ArticleCount != report.OverviewCount {
					fmt.Printf("      📊 Count mismatch: %d articles ≠ %d overviews\n", report.ArticleCount, report.OverviewCount)
				}
				if report.ArticlesMaxNum != report.OverviewMaxNum {
					fmt.Printf("      📈 Max number mismatch: articles=%d, overviews=%d\n", report.ArticlesMaxNum, report.OverviewMaxNum)
				}
				if len(report.OrphanedThreads) > 0 {
					fmt.Printf("      🧵 %d orphaned threads still remain\n", len(report.OrphanedThreads))
				}
				if len(report.OrphanedOverviews) > 0 {
					fmt.Printf("      📋 %d orphaned overviews still remain\n", len(report.OrphanedOverviews))
				}
				if len(report.MissingOverviews) > 0 {
					fmt.Printf("      ❌ %d overviews still missing\n", len(report.MissingOverviews))
				}
				fmt.Printf("   💭 This may require manual database inspection or rebuilding\n")
			}
			fmt.Printf("   ⏭️  Continuing to next group...\n\n")
			continue // Continue to next newsgroup instead of exiting
		}

		if result.InitialInconsistencies && !report.HasInconsistencies {
			result.Status = "REPAIRED"
			repairedGroups++
		} else {
			result.Status = "OK"
			cleanGroups++
		}
		results = append(results, result)
		fmt.Printf("✅ Database consistency check completed successfully.\n\n")
	}

	// Print comprehensive summary
	code := printSummary(results, totalGroups, emptyGroups, cleanGroups, inconsistentGroups, repairedGroups, failedGroups, errorGroups, *repair)
	recoverExit(db, code)
}

// rebuildThreadsOf rebuilds the threads of newsgroups, maxPar at once, and returns how
// many newsgroups failed.
func rebuildThreadsOf(db *database.Database, newsgroups []*models.Newsgroup, maxPar int, verbose bool) (failed int) {
	start := time.Now()
	fmt.Printf("🧵 Starting thread rebuild process...\n")
	fmt.Printf("=====================================\n")
	parChan := make(chan struct{}, maxPar)
	var parMux sync.Mutex
	var wg sync.WaitGroup
	var totalArticles, totalThreadsRebuilt int64
	newsgroups, missing := groupsWithFile(db, newsgroups)
	for i, newsgroup := range newsgroups {
		parChan <- struct{}{} // get lock
		wg.Add(1)
		go func(newsgroup *models.Newsgroup, wg *sync.WaitGroup) {
			defer func(wg *sync.WaitGroup) {
				<-parChan // release lock
				wg.Done()
			}(wg)
			fmt.Printf("🧵 [%d/%d] Rebuilding threads for newsgroup: %s\n", i+1, len(newsgroups), newsgroup.Name)
			report, err := db.RebuildThreadsFromScratch(newsgroup.Name, verbose, nil)
			if err != nil {
				fmt.Printf("❌ Failed to rebuild threads for '%s': %v\n", newsgroup.Name, err)
				parMux.Lock()
				failed++
				parMux.Unlock()
				return
			}
			report.PrintReport()
			parMux.Lock()
			totalArticles += report.TotalArticles
			totalThreadsRebuilt += report.ThreadsRebuilt
			parMux.Unlock()
		}(newsgroup, &wg)
	}
	wg.Wait()
	parMux.Lock()
	defer parMux.Unlock()
	fmt.Printf("\n🧵 Thread rebuild completed (%d newsgroups) took: %d ms\n", len(newsgroups), time.Since(start).Milliseconds())
	fmt.Printf("   Total articles processed: %d\n", totalArticles)
	fmt.Printf("   Total threads rebuilt: %d\n", totalThreadsRebuilt)
	if missing > 0 {
		fmt.Printf("   Skipped %d newsgroups without a database file\n", missing)
	}
	return failed
}

// repairDatabase attempts to repair detected inconsistencies
func repairDatabase(db *database.Database, newsgroup string, report *database.ConsistencyReport) error {
	fmt.Printf("Starting repair process for %s...\n", newsgroup)

	// Get group databases
	groupDB, err := db.GetGroupDB(newsgroup)
	if err != nil {
		return fmt.Errorf("failed to get group databases: %w", err)
	}
	defer groupDB.Return()

	repairCount := 0

	// Count all possible repairs
	totalIssues := len(report.OrphanedThreads) + len(report.OrphanedOverviews) + len(report.MissingOverviews)

	// Add count mismatches as repairable
	if report.ArticleCount != report.OverviewCount {
		totalIssues++
	}
	if report.ArticlesMaxNum != report.OverviewMaxNum {
		totalIssues++
	}
	if report.MainDBLastArticle < report.ArticlesMaxNum {
		totalIssues++
	}

	if totalIssues == 0 {
		fmt.Printf("No repairable inconsistencies detected\n")
		return fmt.Errorf("no automated repair available for detected inconsistencies")
	}

	fmt.Printf("Found %d repairable issues, attempting repairs...\n", totalIssues)

	// Begin transaction for all repairs
	tx, err := groupDB.DB.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Repair 1: Remove orphaned threads
	if len(report.OrphanedThreads) > 0 {
		fmt.Printf("🧵 Removing %d orphaned thread entries...\n", len(report.OrphanedThreads))
		removedThreads := 0
		for i, threadArticle := range report.OrphanedThreads {
			result, err := tx.Exec("DELETE FROM threads WHERE root_article = ?", threadArticle)
			if err != nil {
				fmt.Printf("   ⚠️  Warning: Could not delete orphaned thread %d: %v\n", threadArticle, err)
				continue
			}
			if affected, _ := result.RowsAffected(); affected > 0 {
				removedThreads++
				repairCount++
			}
			if i < 5 {
				fmt.Printf("   ✅ Removed thread root_article=%d\n", threadArticle)
			} else if i == 5 {
				fmt.Printf("   ✅ ... and %d more\n", len(report.OrphanedThreads)-5)
			}
		}
		fmt.Printf("   🎯 Successfully removed %d/%d orphaned thread entries\n\n", removedThreads, len(report.OrphanedThreads))
	}

	// Repair 2: Remove orphaned overview entries (no longer needed with unified schema)
	if len(report.OrphanedOverviews) > 0 {
		fmt.Printf("📋 Skipping orphaned overview removal (unified schema)...\n\n")
	}

	// Repair 3: Create missing overview entries (no longer needed with unified schema)
	if len(report.MissingOverviews) > 0 {
		fmt.Printf("📝 Skipping missing overview creation (unified schema)...\n\n")
	}

	// Repair 4: raise a main database last_article below the highest article; never lower
	// it (expiry keeps the high mark when it deletes the newest articles)
	if report.MainDBLastArticle < report.ArticlesMaxNum {
		fmt.Printf("🔧 Fixing main DB last_article mismatch (%d → %d)...\n", report.MainDBLastArticle, report.ArticlesMaxNum)
		_, err := db.GetMainDB().Exec("UPDATE newsgroups SET last_article = ? WHERE name = ?", report.ArticlesMaxNum, newsgroup)
		if err != nil {
			fmt.Printf("   ❌ Failed to update main DB: %v\n", err)
		} else {
			fmt.Printf("   ✅ Main database last_article updated\n")
			repairCount++
		}
	}

	// Repair 5: Overview count mismatch analysis no longer needed with unified schema
	if report.ArticleCount != report.OverviewCount {
		fmt.Printf("📊 Skipping article/overview count analysis (unified schema)...\n\n")
	}

	// Repair 6: Check for articles without proper thread association
	fmt.Printf("🧵 Checking threading consistency...\n")
	articlesWithoutThreading, err := countArticlesWithoutThreading(tx)
	if err != nil {
		fmt.Printf("   ❌ Could not check threading: %v\n", err)
	} else if articlesWithoutThreading > 0 {
		fmt.Printf("   ⚠️  Found %d articles without proper thread association\n", articlesWithoutThreading)
		fmt.Printf("   💡 Consider running full threading rebuild for optimal performance\n")
	} else {
		fmt.Printf("   ✅ All articles properly associated with threads\n")
	}
	fmt.Printf("\n")

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit repairs: %w", err)
	}

	fmt.Printf("🎉 Repair completed: %s (%d fixes applied)\n", newsgroup, repairCount)
	return nil
}

// query_articlesWithoutThreading counts the articles that appear in no threads row, neither
// as a root nor as a child (a root has its own row with child_article = root_article). The
// threads table of a group database has the column child_article (one row per article);
// thread_cache.child_articles is the comma list and is not part of this check.
const query_articlesWithoutThreading = `
		SELECT COUNT(*) FROM articles a
		WHERE NOT EXISTS (SELECT 1 FROM threads t WHERE t.child_article = a.article_num)
		  AND NOT EXISTS (SELECT 1 FROM threads t WHERE t.root_article = a.article_num)
	`

// rowQuerier is the QueryRow method shared by *sql.DB and *sql.Tx.
type rowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// countArticlesWithoutThreading runs query_articlesWithoutThreading (repair step 6).
func countArticlesWithoutThreading(q rowQuerier) (int64, error) {
	var n int64
	if err := q.QueryRow(query_articlesWithoutThreading).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

/*
// createMissingOverview creates a missing overview entry from the corresponding article
func createMissingOverview(groupDB *database.GroupDB, articleNum int64) error {
	var article struct {
		MessageID  string
		Subject    string
		FromHeader string
		DateSent   string
		DateString string
		References string
		Bytes      int
		Lines      int
		ReplyCount int
	}

	// Get article data
	err := database.RetryableQueryRowScan(groupDB.DB, `
		SELECT message_id, subject, from_header, date_sent, date_string, references, bytes, lines, reply_count
		FROM articles WHERE article_num = ?
	`, []interface{}{articleNum}, &article.MessageID, &article.Subject, &article.FromHeader,
		&article.DateSent, &article.DateString, &article.References,
		&article.Bytes, &article.Lines, &article.ReplyCount)
	if err != nil {
		return fmt.Errorf("failed to get article data: %w", err)
	}

	// Overview functionality now integrated into articles table - no separate insert needed
	// With unified schema, articles already contain all overview data
	return nil
}

// createMissingOverviewTx creates a missing overview entry from the corresponding article within a transaction
func createMissingOverviewTx(tx *sql.Tx, articleNum int64) error {
	var article struct {
		MessageID  string
		Subject    string
		FromHeader string
		DateSent   string
		DateString string
		References string
		Bytes      int
		Lines      int
		ReplyCount int
	}

	// Get article data
	err := tx.QueryRow(`
		SELECT message_id, subject, from_header, date_sent, date_string, references, bytes, lines, reply_count
		FROM articles WHERE article_num = ?
	`, articleNum).Scan(&article.MessageID, &article.Subject, &article.FromHeader,
		&article.DateSent, &article.DateString, &article.References,
		&article.Bytes, &article.Lines, &article.ReplyCount)
	if err != nil {
		return fmt.Errorf("failed to get article data: %w", err)
	}

	// Overview functionality now integrated into articles table - no separate insert needed
	// With unified schema, articles already contain all overview data
	return nil
}

// updateMainDBStats updates the main database newsgroup statistics
func updateMainDBStats(db *database.Database, newsgroup string, report *database.ConsistencyReport) error {
	// With unified schema, only articles table max matters
	maxArticle := report.ArticlesMaxNum

	// Update main database newsgroup entry
	_, err := db.GetMainDB().Exec(`
		UPDATE newsgroups
		SET last_article = ?, message_count = ?, high_water = ?, updated_at = datetime('now')
		WHERE name = ?
	`, maxArticle, report.ArticleCount, maxArticle, newsgroup)

	return err
}
*/

// printSummary prints a comprehensive summary of all database operations and returns the exit code
func printSummary(results []GroupResult, totalGroups, emptyGroups, cleanGroups, inconsistentGroups, repairedGroups, failedGroups, errorGroups int, repairMode bool) int {
	fmt.Printf("\n")
	fmt.Printf("=====================================\n")
	fmt.Printf("DATABASE RECOVERY SUMMARY\n")
	fmt.Printf("=====================================\n")
	fmt.Printf("Total newsgroups processed: %d\n", totalGroups)
	fmt.Printf("Empty groups (skipped):     %d\n", emptyGroups)
	fmt.Printf("Clean groups:               %d\n", cleanGroups)
	fmt.Printf("Successfully repaired:      %d\n", repairedGroups)
	fmt.Printf("Still inconsistent:         %d\n", inconsistentGroups)
	fmt.Printf("Repair failed:              %d\n", failedGroups)
	fmt.Printf("Check errors:               %d\n", errorGroups)
	fmt.Printf("\n")

	// Calculate percentages
	nonEmptyGroups := totalGroups - emptyGroups
	if nonEmptyGroups > 0 {
		successRate := float64(cleanGroups+repairedGroups) / float64(nonEmptyGroups) * 100
		fmt.Printf("Success rate (non-empty):   %.1f%%\n", successRate)
	}

	// List problematic groups
	problemGroups := 0
	var inconsistentList []string
	var failedList []string
	var errorList []string

	for _, result := range results {
		switch result.Status {
		case "INCONSISTENT":
			inconsistentList = append(inconsistentList, result.Name)
			problemGroups++
		case "FAILED":
			failedList = append(failedList, fmt.Sprintf("%s (%s)", result.Name, result.ErrorMessage))
			problemGroups++
		case "ERROR":
			errorList = append(errorList, fmt.Sprintf("%s (%s)", result.Name, result.ErrorMessage))
			problemGroups++
		}
	}

	if problemGroups > 0 {
		fmt.Printf("\n🚨 WARNING: %d GROUPS HAVE PROBLEMS!\n", problemGroups)
		fmt.Printf("=====================================\n")

		if len(inconsistentList) > 0 {
			fmt.Printf("\n⚠️  INCONSISTENT GROUPS (%d):\n", len(inconsistentList))
			for i, group := range inconsistentList {
				fmt.Printf("   %d. %s\n", i+1, group)
				if i >= 19 && len(inconsistentList) > 20 {
					fmt.Printf("   ... and %d more\n", len(inconsistentList)-20)
					break
				}
			}
		}

		if len(failedList) > 0 {
			fmt.Printf("\n❌ REPAIR FAILED GROUPS (%d):\n", len(failedList))
			for i, group := range failedList {
				fmt.Printf("   %d. %s\n", i+1, group)
				if i >= 19 && len(failedList) > 20 {
					fmt.Printf("   ... and %d more\n", len(failedList)-20)
					break
				}
			}
		}

		if len(errorList) > 0 {
			fmt.Printf("\n💥 CHECK ERROR GROUPS (%d):\n", len(errorList))
			for i, group := range errorList {
				fmt.Printf("   %d. %s\n", i+1, group)
				if i >= 19 && len(errorList) > 20 {
					fmt.Printf("   ... and %d more\n", len(errorList)-20)
					break
				}
			}
		}

		fmt.Printf("\n🚨 URGENT ACTION REQUIRED!\n")
		if !repairMode {
			fmt.Printf("Run with -repair flag to attempt automatic fixes.\n")
		} else {
			fmt.Printf("Manual intervention may be required for remaining issues.\n")
		}
		fmt.Printf("=====================================\n")
	} else {
		if nonEmptyGroups > 0 {
			fmt.Printf("\n✅ ALL NON-EMPTY DATABASES ARE HEALTHY!\n")
		} else {
			fmt.Printf("\n📭 ALL DATABASES ARE EMPTY\n")
		}
		fmt.Printf("=====================================\n")
	}

	// Detailed breakdown for large sets
	if totalGroups > 10 {
		fmt.Printf("\nDETAILED BREAKDOWN:\n")
		statusCounts := make(map[string]int)
		for _, result := range results {
			statusCounts[result.Status]++
		}

		for status, count := range statusCounts {
			percentage := float64(count) / float64(totalGroups) * 100
			emoji := getStatusEmoji(status)
			fmt.Printf("  %s %-12s: %4d groups (%.1f%%)\n", emoji, status, count, percentage)
		}
	}

	// Exit with appropriate code
	fmt.Printf("\n")
	if problemGroups > 0 {
		fmt.Printf("⚠️  Exiting with code 1 due to database problems\n")
		return 1
	}
	fmt.Printf("✅ Exiting with code 0 - all databases healthy\n")
	return 0
}

// getStatusEmoji returns appropriate emoji for each status
func getStatusEmoji(status string) string {
	switch status {
	case "OK":
		return "✅"
	case "EMPTY":
		return "📭"
	case "REPAIRED":
		return "🔧"
	case "INCONSISTENT":
		return "⚠️ "
	case "FAILED":
		return "❌"
	case "ERROR":
		return "💥"
	default:
		return "❓"
	}
}

// DateProblem captures information about a problematic date
type DateProblem struct {
	Newsgroup   *string
	ArticleNum  int64
	MessageID   *string
	DateString  *string
	StoredDate  time.Time
	ParsedDate  time.Time
	Difference  time.Duration
	ParseFailed bool
}

// maxListedParseFailures caps the parse-failure entries one group adds to the problem list;
// the rest are only counted (dateCheckResult.ParseFailures), so a group full of broken
// date strings cannot grow the list without bound.
const maxListedParseFailures = 100

// dateCheckResult is the outcome of checkGroupDates (and the totals of checkAndFixDates).
type dateCheckResult struct {
	Checked       int64 // articles whose stored date_sent could be read
	Mismatches    int64 // re-parsed date differs from the stored one
	Fixed         int64 // mismatches rewritten by a successful UPDATE (-rewritedates only)
	ParseFailures int64 // date strings the strict parser rejects (listed or not)
	Failed        int64 // rows that could not be scanned and rewrites whose UPDATE failed
	Problems      []DateProblem
}

// omittedParseFailures is the number of parse failures counted but not in Problems.
func (r *dateCheckResult) omittedParseFailures() int64 {
	listed := int64(0)
	for _, p := range r.Problems {
		if p.ParseFailed {
			listed++
		}
	}
	return r.ParseFailures - listed
}

// checkAndFixDates analyzes date_string vs date_sent mismatches and optionally fixes them
func checkAndFixDates(db *database.Database, newsgroups []*models.Newsgroup, rewriteDates, verbose bool) (dateCheckResult, error) {
	var totals dateCheckResult
	failed := 0
	newsgroups, missing := groupsWithFile(db, newsgroups)

	for i, newsgroup := range newsgroups {
		fmt.Printf("📅 [%d/%d] Checking dates in newsgroup: %s\n", i+1, len(newsgroups), newsgroup.Name)

		groupDB, err := db.GetGroupDB(newsgroup.Name)
		if err != nil {
			fmt.Printf("   ❌ Failed to get group database: %v\n", err)
			failed++
			continue
		}

		res, err := checkGroupDates(groupDB, newsgroup.Name, rewriteDates, verbose)
		if err != nil {
			fmt.Printf("   ❌ Failed to check dates: %v\n", err)
			groupDB.Return()
			failed++
			continue
		}

		totals.Checked += res.Checked
		totals.Mismatches += res.Mismatches
		totals.Fixed += res.Fixed
		totals.ParseFailures += res.ParseFailures
		totals.Failed += res.Failed
		totals.Problems = append(totals.Problems, res.Problems...)
		groupDB.Return()

		if res.Failed > 0 {
			fmt.Printf("   ❌ %d articles could not be read or rewritten\n", res.Failed)
			failed++
		}

		if res.ParseFailures > 0 {
			fmt.Printf("   ⚠️  %d unparseable date strings", res.ParseFailures)
			if omitted := res.omittedParseFailures(); omitted > 0 {
				fmt.Printf(" (first %d listed, %d more only counted)", maxListedParseFailures, omitted)
			}
			fmt.Printf("\n")
		}
		if res.Checked > 0 {
			if res.Mismatches > 0 {
				fmt.Printf("   📊 Checked: %d articles, Found: %d mismatches", res.Checked, res.Mismatches)
				if rewriteDates {
					fmt.Printf(", Fixed: %d\n", res.Fixed)
				} else {
					fmt.Printf("\n")
				}
			} else {
				fmt.Printf("   ✅ Checked: %d articles, no date mismatches found\n", res.Checked)
			}
		} else {
			fmt.Printf("   📭 No articles to check\n")
		}
	}

	// Print summary of all problematic dates
	if len(totals.Problems) > 0 {
		printDateProblemsSummary(totals.Problems, totals.omittedParseFailures(), rewriteDates)
	}
	if missing > 0 {
		fmt.Printf("Skipped %d newsgroups without a database file\n", missing)
	}

	if failed > 0 {
		return totals, fmt.Errorf("%d of %d newsgroups could not be checked", failed, len(newsgroups))
	}
	return totals, nil
}

// checkGroupDates checks and optionally fixes date mismatches in a single newsgroup
func checkGroupDates(groupDB *database.GroupDB, newsgroupName string, rewriteDates, verbose bool) (dateCheckResult, error) {
	// Query all articles with their date information - get date_sent as string to avoid timezone parsing issues
	rows, err := database.RetryableQuery(groupDB.DB, `
		SELECT article_num, message_id, date_string, date_sent
		FROM articles
		WHERE date_string IS NOT NULL AND date_string != ''
		ORDER BY article_num
	`)
	if err != nil {
		return dateCheckResult{}, fmt.Errorf("failed to query articles: %w", err)
	}
	defer rows.Close()

	var res dateCheckResult
	var tx *sql.Tx

	if rewriteDates {
		tx, err = groupDB.DB.Begin()
		if err != nil {
			return dateCheckResult{}, fmt.Errorf("failed to begin transaction: %w", err)
		}
		defer tx.Rollback()
	}

	for rows.Next() {
		var articleNum int64
		var messageID, dateString string
		var storedDate sql.NullString // NULL in legacy rows

		err := rows.Scan(&articleNum, &messageID, &dateString, &storedDate)
		if err != nil {
			res.Failed++
			if verbose {
				fmt.Printf("   ⚠️  Error scanning article %d: %v\n", articleNum, err)
			}
			continue
		}
		if !storedDate.Valid {
			if verbose {
				fmt.Printf("   ⚠️  Article %d has no stored date_sent, skipped\n", articleNum)
			}
			continue
		}
		dateSentStr := storedDate.String

		res.Checked++

		// print progress every N
		if res.Checked%database.RescanBatchSize == 0 {
			fmt.Printf("   📊 Checked %d articles so far...\n", res.Checked)
		}

		// Parse the stored date string (should be in UTC format)
		var dateSent time.Time
		dateSent, err = time.Parse("2006-01-02 15:04:05", dateSentStr)
		if err != nil {
			// Try RFC3339 format as fallback
			dateSent, err = time.Parse(time.RFC3339, dateSentStr)
			if err != nil {
				if verbose {
					fmt.Printf("   ⚠️  Article %d: Could not parse stored date_sent '%s': %v\n", articleNum, dateSentStr, err)
				}
				continue
			}
		}

		// Re-parse the original date string with the strict parser: a string it rejects is
		// reported and never rewritten (no fallback date is written)
		reparsedDate, ok := processor.ParseNNTPDateStrict(dateString)
		if !ok {
			res.ParseFailures++
			// Only the first maxListedParseFailures per group go into the list; the rest
			// are counted (the scan goes on, mismatches are still found and fixed).
			if res.ParseFailures <= maxListedParseFailures {
				res.Problems = append(res.Problems, DateProblem{
					Newsgroup:   &newsgroupName,
					ArticleNum:  articleNum,
					MessageID:   &messageID,
					DateString:  &dateString,
					StoredDate:  dateSent,
					ParseFailed: true,
				})
			}

			if verbose {
				fmt.Printf("   ⚠️  Article %d: Could not re-parse date string '%s' stored dateSent='%s'\n", articleNum, dateString, dateSent)
			}
			continue
		}

		// Compare the re-parsed date with the stored date (both in UTC)
		// Allow for small differences (within 1 second) due to precision issues
		// A Date header outside the Usenet era (2099, 1969) is no mismatch: the import stored
		// another date instead of it on purpose.
		if shouldRewrite(ok, reparsedDate, dateSent) && processor.ArchiveDateUsable(reparsedDate) {
			diff := reparsedDate.UTC().Sub(dateSent.UTC())
			if diff < 0 {
				diff = -diff
			}
			res.Mismatches++
			problem := DateProblem{
				Newsgroup:  &newsgroupName,
				ArticleNum: articleNum,
				MessageID:  &messageID,
				DateString: &dateString,
				StoredDate: dateSent,
				ParsedDate: reparsedDate,
				Difference: diff,
			}
			res.Problems = append(res.Problems, problem)

			if verbose {
				fmt.Printf("   🔧 Article %d (%s): '%s' stored as %v, should be %v (diff: %v)\n",
					articleNum, messageID, dateString, dateSent.Format(time.RFC3339), reparsedDate.Format(time.RFC3339), diff)
			}

			if rewriteDates {
				// Format as UTC string to avoid timezone encoding issues
				reparsedDateStr := reparsedDate.UTC().Format("2006-01-02 15:04:05")
				_, err := tx.Exec(query_rewriteDateSent, reparsedDateStr, articleNum)
				if err != nil {
					res.Failed++
					if verbose {
						fmt.Printf("   ❌ Failed to update article %d: %v\n", articleNum, err)
					}
					continue
				}
				res.Fixed++
			}

			// Safety check: stop scanning if we have too many problems
			if len(res.Problems) > 10000 {
				fmt.Printf("   🚨 WARNING: Found more than 10,000 date problems! Stopping scan to prevent memory issues.\n")
				fmt.Printf("   📊 This indicates a systematic date parsing problem that needs investigation.\n")
				break
			}
		}
	}

	if err = rows.Err(); err != nil {
		return res, fmt.Errorf("error iterating rows: %w", err)
	}

	if rewriteDates && tx != nil {
		if err := tx.Commit(); err != nil {
			res.Fixed = 0 // nothing was written
			return res, fmt.Errorf("failed to commit date fixes: %w", err)
		}
	}

	return res, nil
}

// printDateProblemsSummary prints a comprehensive summary of all date problems found
// omittedParseFailures is the number of parse failures that were counted but not listed
// (maxListedParseFailures per group).
func printDateProblemsSummary(problems []DateProblem, omittedParseFailures int64, rewriteDates bool) {
	if len(problems) == 0 {
		return
	}

	fmt.Printf("\n")
	fmt.Printf("=====================================\n")
	fmt.Printf("DATE PROBLEMS SUMMARY\n")
	fmt.Printf("=====================================\n")
	fmt.Printf("Total problematic dates found: %d\n", int64(len(problems))+omittedParseFailures)
	if omittedParseFailures > 0 {
		fmt.Printf("(%d unparseable dates are counted but not listed: at most %d per newsgroup are kept)\n",
			omittedParseFailures, maxListedParseFailures)
	}

	// Categorize problems
	var parseFailures []DateProblem
	var dateMismatches []DateProblem

	for _, problem := range problems {
		if problem.ParseFailed {
			parseFailures = append(parseFailures, problem)
		} else {
			dateMismatches = append(dateMismatches, problem)
		}
	}

	// Print parse failures
	if len(parseFailures) > 0 {
		fmt.Printf("\n❌ UNPARSEABLE DATE STRINGS (%d):\n", len(parseFailures))
		fmt.Printf("These date strings could not be parsed at all:\n")

		// Group by unique date strings to avoid repetition
		uniqueFailures := make(map[string][]DateProblem)
		for _, failure := range parseFailures {
			uniqueFailures[*failure.DateString] = append(uniqueFailures[*failure.DateString], failure)
		}

		count := 0
		for dateStr, failures := range uniqueFailures {
			count++
			fmt.Printf("   %d. \"%s\" (found %d times)\n", count, dateStr, len(failures))
			if len(failures) <= 5 {
				for _, failure := range failures {
					fmt.Printf("      → %s article %d (%s)\n", *failure.Newsgroup, failure.ArticleNum, *failure.MessageID)
				}
			} else {
				for i := 0; i < 3; i++ {
					fmt.Printf("      → %s article %d (%s)\n", *failures[i].Newsgroup, failures[i].ArticleNum, *failures[i].MessageID)
				}
				fmt.Printf("      → ... and %d more occurrences\n", len(failures)-3)
			}
		}
	}

	// Print date mismatches
	if len(dateMismatches) > 0 {
		fmt.Printf("\n🔧 DATE MISMATCHES (%d):\n", len(dateMismatches))
		if rewriteDates {
			fmt.Printf("These dates were corrected:\n")
		} else {
			fmt.Printf("These dates need correction (run with -rewritedates to fix):\n")
		}

		// Show worst offenders first (largest time differences)
		sortedMismatches := make([]DateProblem, len(dateMismatches))
		copy(sortedMismatches, dateMismatches)

		sort.SliceStable(sortedMismatches, func(i, j int) bool {
			return sortedMismatches[i].Difference > sortedMismatches[j].Difference
		})

		for i, problem := range sortedMismatches {
			fmt.Printf("   %d. %s article %d (%s)\n", i+1, *problem.Newsgroup, problem.ArticleNum, *problem.MessageID)
			fmt.Printf("      Date string: \"%s\"\n", *problem.DateString)
			fmt.Printf("      Stored as:   %s\n", problem.StoredDate.Format(time.RFC3339))
			fmt.Printf("      Should be:   %s\n", problem.ParsedDate.Format(time.RFC3339))
			fmt.Printf("      Difference:  %v\n", problem.Difference)
			fmt.Printf("\n")
		}
	}

	// Group problems by newsgroup for statistics
	groupStats := make(map[string]int)
	for _, problem := range problems {
		groupStats[*problem.Newsgroup]++
	}

	if len(groupStats) > 1 {
		fmt.Printf("\nPROBLEMS BY NEWSGROUP:\n")
		for group, count := range groupStats {
			fmt.Printf("   %s: %d problems\n", group, count)
		}
	}

	fmt.Printf("\n💡 RECOMMENDATIONS:\n")
	if len(parseFailures) > 0 {
		fmt.Printf("   • Add missing date layouts to NNTPDateLayouts in proc-utils.go\n")
		fmt.Printf("   • Use 'go run cmd/parsedates/main.go \"date string\"' to test parsing\n")
	}
	if len(dateMismatches) > 0 && !rewriteDates {
		fmt.Printf("   • Run with -rewritedates flag to fix date mismatches\n")
	}
	fmt.Printf("=====================================\n")
}

// OutOfOrderArticle represents an article that has an out-of-order date_sent
type OutOfOrderArticle struct {
	Newsgroup      string
	ArticleNum     int64
	DateSent       time.Time
	PreviousArtNum int64
	PreviousDate   time.Time
}

// scanOutOfOrderOverview scans newsgroups for articles with out-of-order date_sent values
func scanOutOfOrderOverview(db *database.Database, newsgroups []*models.Newsgroup, verbose bool) error {
	const batchSize = 10000
	var totalArticles int64
	var totalOutOfOrder int64
	var allProblems []OutOfOrderArticle
	failed := 0
	newsgroups, missing := groupsWithFile(db, newsgroups)

	for _, newsgroup := range newsgroups {
		fmt.Printf("\n📊 Scanning newsgroup: %s\n", newsgroup.Name)

		// Get newsgroup database
		groupDB, err := db.GetGroupDB(newsgroup.Name)
		if err != nil {
			fmt.Printf("❌ Failed to get database for '%s': %v\n", newsgroup.Name, err)
			failed++
			continue
		}
		if groupDB == nil || groupDB.DB == nil {
			fmt.Printf("⚠️  No database found for '%s', skipping...\n", newsgroup.Name)
			continue
		}

		// Get total article count
		var count int64
		err = groupDB.DB.QueryRow("SELECT COUNT(*) FROM articles").Scan(&count)
		if err != nil {
			fmt.Printf("❌ Failed to count articles: %v\n", err)
			groupDB.Return()
			failed++
			continue
		}

		if count == 0 {
			fmt.Printf("📭 Empty newsgroup, skipping...\n")
			groupDB.Return()
			continue
		}

		fmt.Printf("   Total articles: %d\n", count)
		totalArticles += count

		var groupProblems []OutOfOrderArticle
		var lastArticleNum int64
		var lastDateSent time.Time
		offset := int64(0)
		query := `
				SELECT article_num, date_sent
				FROM articles
				ORDER BY article_num ASC
				LIMIT ? OFFSET ?
			`
		for {
			// Query articles ordered by date_sent ASC using OFFSET pagination

			rows, err := groupDB.DB.Query(query, batchSize, offset)
			if err != nil {
				groupDB.Return()
				return fmt.Errorf("failed to query articles at offset %d: %v", offset, err)
			}

			articlesInBatch := 0
			for rows.Next() {
				var articleNum int64
				var stored sql.NullTime // the driver reads the DATETIME column as a time; NULL in legacy rows

				if err := rows.Scan(&articleNum, &stored); err != nil {
					rows.Close()
					groupDB.Return()
					return fmt.Errorf("failed to scan article: %v", err)
				}
				if !stored.Valid {
					articlesInBatch++ // no date to compare, but the row counts for the paging
					continue
				}
				dateSent := stored.Time

				// Check if this article's date is before the previous one
				if offset > 0 || articlesInBatch > 0 {
					if dateSent.Before(lastDateSent) {
						problem := OutOfOrderArticle{
							Newsgroup:      newsgroup.Name,
							ArticleNum:     articleNum,
							DateSent:       dateSent,
							PreviousArtNum: lastArticleNum,
							PreviousDate:   lastDateSent,
						}
						groupProblems = append(groupProblems, problem)
						allProblems = append(allProblems, problem)
					}
				}

				lastArticleNum = articleNum
				lastDateSent = dateSent
				articlesInBatch++
			}
			rows.Close()

			if articlesInBatch == 0 {
				break
			}

			offset += int64(articlesInBatch)

			if verbose && offset%100000 == 0 {
				fmt.Printf("   Progress: %d/%d articles scanned...\n", offset, count)
			}
		}

		if len(groupProblems) > 0 {
			fmt.Printf("⚠️  Found %d out-of-order articles in %s\n", len(groupProblems), newsgroup.Name)
			totalOutOfOrder += int64(len(groupProblems))

			// Show first few problems
			showCount := len(groupProblems)
			if showCount > 10 {
				showCount = 10
			}
			for i := 0; i < showCount; i++ {
				p := groupProblems[i]
				fmt.Printf("   • Article %d (%s) comes AFTER article %d (%s)\n",
					p.ArticleNum, p.DateSent.Format("2006-01-02 15:04:05"),
					p.PreviousArtNum, p.PreviousDate.Format("2006-01-02 15:04:05"))
			}
			if len(groupProblems) > 10 {
				fmt.Printf("   ... and %d more out-of-order articles\n", len(groupProblems)-10)
			}
		} else {
			fmt.Printf("✅ All articles are in chronological order by date_sent\n")
		}
		groupDB.Return()
	}

	// Print summary
	fmt.Printf("\n=====================================\n")
	fmt.Printf("📊 OUT-OF-ORDER SCAN SUMMARY\n")
	fmt.Printf("=====================================\n")
	fmt.Printf("Total articles scanned: %d\n", totalArticles)
	fmt.Printf("Out-of-order articles:  %d\n", totalOutOfOrder)
	if totalOutOfOrder > 0 {
		fmt.Printf("\n⚠️  WARNING: Found articles with dates that don't match their chronological position!\n")
		fmt.Printf("This can cause issues with keyset pagination in nntp-transfer.\n")
		fmt.Printf("\n💡 RECOMMENDATIONS:\n")
		fmt.Printf("   • Review the import process for late-arriving articles\n")
		fmt.Printf("   • Consider using article_num-based pagination for affected newsgroups\n")
		fmt.Printf("   • The stuck article detection in nntp-transfer should handle these cases\n")
	} else {
		fmt.Printf("\n✅ All articles are properly ordered by date_sent across all newsgroups!\n")
	}
	if missing > 0 {
		fmt.Printf("Skipped %d newsgroups without a database file\n", missing)
	}
	fmt.Printf("=====================================\n")

	if failed > 0 {
		return fmt.Errorf("%d of %d newsgroups could not be scanned", failed, len(newsgroups))
	}
	return nil
}

// reorderArticlesByDateSent reorders articles by date_sent and writes to a new database
func reorderArticlesByDateSent(db *database.Database, newsgroups []*models.Newsgroup, verbose bool, maxPar int) error {
	fmt.Printf("Processing %d newsgroups with max parallelism: %d\n\n", len(newsgroups), maxPar)

	parChan := make(chan struct{}, maxPar)
	var wg sync.WaitGroup
	var totalArticles, totalNewsgroups int64
	var failed int // a failed group's .new copy is incomplete: never swap it in
	var mu sync.Mutex
	newsgroups, missing := groupsWithFile(db, newsgroups)

	for i, ng := range newsgroups {
		parChan <- struct{}{} // acquire lock
		wg.Add(1)

		go func(ng *models.Newsgroup, index int) {
			defer func() {
				<-parChan // release lock
				wg.Done()
			}()

			fmt.Printf("🔄 [%d/%d] Processing: %s\n", index+1, len(newsgroups), ng.Name)

			articleCount, err := reorderSingleNewsgroup(db, ng.Name, verbose)
			if err != nil {
				fmt.Printf("❌ [%d/%d] Failed to reorder %s: %v\n", index+1, len(newsgroups), ng.Name, err)
				mu.Lock()
				failed++
				mu.Unlock()
				return
			}

			mu.Lock()
			totalArticles += articleCount
			if articleCount > 0 {
				totalNewsgroups++
			}
			mu.Unlock()

			if articleCount > 0 {
				fmt.Printf("✅ [%d/%d] Completed: %s (%d articles)\n", index+1, len(newsgroups), ng.Name, articleCount)
			} else {
				fmt.Printf("⚠️  [%d/%d] Skipped: %s (no articles)\n", index+1, len(newsgroups), ng.Name)
			}
		}(ng, i)
	}

	wg.Wait()

	fmt.Printf("\n=====================================\n")
	fmt.Printf("📊 REORDER SUMMARY\n")
	fmt.Printf("=====================================\n")
	fmt.Printf("Newsgroups processed: %d\n", totalNewsgroups)
	fmt.Printf("Total articles reordered: %d\n", totalArticles)
	if missing > 0 {
		fmt.Printf("Skipped %d newsgroups without a database file\n", missing)
	}
	if totalNewsgroups > 0 {
		fmt.Printf("The copies have new article numbers: after swapping one in, %s\n", reorderHistorySteps)
	}
	fmt.Printf("=====================================\n")

	if failed > 0 {
		return fmt.Errorf("%d newsgroups failed: their .new copies are incomplete", failed)
	}
	return nil
}

// reorderHistorySteps is what has to run after a reordered copy was swapped in: the history
// index still holds the old article numbers of the group (the same steps as after author-convert).
const reorderHistorySteps = "run `history-rebuild -restart` and then `history-rebuild -trim` before the NNTP server serves the group again"

// reorderSingleNewsgroup reorders articles in a single newsgroup by date_sent
const query_reorderSingleNewsgroup_insertSQL = `INSERT INTO articles (message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, reply_count, path, headers_json, body_text, imported_at, spam, hide) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func reorderSingleNewsgroup(db *database.Database, newsgroupName string, verbose bool) (int64, error) {
	// spam and user_spam_flags (main DB) are keyed by article number: once the renumbered
	// copy is swapped in, they would mark other articles. Write no copy for such a group.
	var flags int64
	if err := database.RetryableQueryRowScan(db.GetMainDB(), `SELECT
		(SELECT COUNT(*) FROM spam s JOIN newsgroups n ON n.id = s.newsgroup_id WHERE n.name = ?) +
		(SELECT COUNT(*) FROM user_spam_flags f JOIN newsgroups n ON n.id = f.newsgroup_id WHERE n.name = ?)`,
		[]any{newsgroupName, newsgroupName}, &flags); err != nil {
		return 0, fmt.Errorf("failed to check spam flags: %w", err)
	}
	if flags > 0 {
		return 0, fmt.Errorf("refused: %d spam / user spam flag rows refer to its article numbers and would mark other articles after the renumbering; remove them first", flags)
	}

	// The history trims expire-news scheduled are keyed by article number too, and the copy
	// would not have them.
	if pending, err := pendingHistoryTrims(db, db.GetDataDir(), newsgroupName); err != nil {
		return 0, fmt.Errorf("failed to check pending history trims: %w", err)
	} else if pending > 0 {
		return 0, fmt.Errorf("refused: %d pending history trims of expire-news (expire_history_pending) refer to its article numbers; let expire-news -trim-history finish them first", pending)
	}

	// Open source database
	sourceDB, err := db.GetGroupDB(newsgroupName)
	if err != nil {
		return 0, fmt.Errorf("failed to open source database: %w", err)
	}
	defer db.ForceCloseGroupDB(sourceDB)

	// The copy is a plain new group database: it would lose the author_key column, and the
	// From search fails in a group without it.
	if hasKey, err := database.HasAuthorKey(context.Background(), sourceDB.DB); err != nil {
		return 0, fmt.Errorf("failed to check author_key: %w", err)
	} else if hasKey {
		return 0, fmt.Errorf("refused: the group has the author_key column of the From search and the copy would lose it; author-convert is the tool that renumbers a group by date and gives it that column")
	}

	// Count articles in source database
	var totalArticles int64
	err = sourceDB.DB.QueryRow("SELECT COUNT(*) FROM articles WHERE date_sent IS NOT NULL").Scan(&totalArticles)
	if err != nil {
		return 0, fmt.Errorf("failed to count articles: %w", err)
	}

	if totalArticles == 0 {
		return 0, nil // No articles to process
	}

	// Open destination database with db.new suffix in db folder path
	destDB, destPath, err := db.GetGroupDBWithSuffix(newsgroupName, "new")
	if err != nil {
		return 0, fmt.Errorf("failed to create destination database: %w", err)
	}
	defer database.CloseGroupDBDirectly(destDB)

	if verbose {
		fmt.Printf("   Source: %s\n", sourceDB.Newsgroup)
		fmt.Printf("   Dest:   %s\n", destPath)
		fmt.Printf("   Articles to reorder: %d\n", totalArticles)
	}

	// Process articles in batches to avoid memory issues with large newsgroups
	const batchSize = 1000
	var processed int64
	var offset int64 = 0

	// Create a temporary newsgroup model for GetArticlesBatchWithDateFilter
	tempNG := &models.Newsgroup{
		Name: newsgroupName,
	}

	for offset < totalArticles {
		// Use existing GetArticlesBatchWithDateFilter function to fetch articles
		// Pass nil for startTime/endTime to get all articles, ordered by date_sent
		articles, err := db.GetArticlesBatchWithDateFilter(tempNG, offset, nil, nil, batchSize)
		if err != nil {
			return processed, fmt.Errorf("failed to query source database at offset %d: %w", offset, err)
		}

		// Break if no articles returned
		if len(articles) == 0 {
			break
		}

		// Begin transaction for this batch
		tx, err := destDB.Begin()
		if err != nil {
			return processed, fmt.Errorf("failed to begin transaction at offset %d: %w", offset, err)
		}

		stmt, err := tx.Prepare(query_reorderSingleNewsgroup_insertSQL)
		if err != nil {
			tx.Rollback()
			return processed, fmt.Errorf("failed to prepare insert statement: %w", err)
		}

		// Process batch
		batchCount := 0
		for _, article := range articles {
			if article == nil {
				continue
			}

			var body any = article.BodyText
			if article.BodyMissing {
				body = nil // a row without a body yet stays one
			}

			// Insert with new sequential article_num
			_, err = stmt.Exec(
				article.MessageID,
				article.Subject,
				article.FromHeader,
				article.DateSent,
				article.DateString,
				article.References,
				article.Bytes,
				article.Lines,
				article.ReplyCount,
				article.Path,
				article.HeadersJSON,
				body,
				article.ImportedAt,
				article.Spam,
				article.Hide,
			)
			if err != nil {
				stmt.Close()
				tx.Rollback()
				return processed, fmt.Errorf("failed to insert article %w", err)
			}

			processed++
			batchCount++
		}

		stmt.Close()

		// Commit batch transaction
		if err = tx.Commit(); err != nil {
			return processed, fmt.Errorf("failed to commit transaction at offset %d: %w", offset, err)
		}

		if verbose {
			fmt.Printf("   Progress: %d/%d articles (batch: %d)\n", processed, totalArticles, batchCount)
		}

		// Break if we got fewer articles than batch size (end of data)
		if batchCount < int(batchSize) {
			break
		}

		offset += int64(batchCount)
	}

	// A number the source ever handed out is not handed out again after the swap: the copy's
	// sequence goes on where the source's stands.
	next, err := db.NNTPGroupNextArticleNum(sourceDB)
	if err != nil {
		return processed, fmt.Errorf("failed to read the article number sequence: %w", err)
	}
	if _, err := database.RetryableExec(destDB, `UPDATE article_num_seq SET last_num = ?1 WHERE id = 1 AND last_num < ?1`, next-1); err != nil {
		return processed, fmt.Errorf("failed to carry the article number sequence: %w", err)
	}

	// Close destination database before rebuilding threads
	if err := database.CloseGroupDBDirectly(destDB); err != nil {
		log.Printf("Warning: failed to close destination database: %v", err)
	}

	// Rebuild threads in the new database
	if verbose {
		fmt.Printf("   Rebuilding thread relationships...\n")
	}

	// Reopen the destination database for thread rebuild
	destDB, err = sql.Open("sqlite3", destPath)
	if err != nil {
		return processed, fmt.Errorf("failed to reopen destination database for thread rebuild: %w", err)
	}
	defer destDB.Close()

	// Create a temporary GroupDB wrapper for the new database
	tempGroupDB := &database.GroupDB{
		Newsgroup: newsgroupName,
		DB:        destDB,
	}

	// Rebuild threads using the existing RebuildThreadsFromScratch function
	var report *database.ThreadRebuildReport
	report, err = db.RebuildThreadsFromScratch(newsgroupName, verbose, tempGroupDB)
	if err != nil {
		return processed, fmt.Errorf("failed to rebuild threads: %w", err)
	}

	if verbose {
		fmt.Printf("   Thread rebuild complete: %d threads from %d articles\n",
			report.ThreadsRebuilt, report.TotalArticles)
	}

	return processed, nil
}
