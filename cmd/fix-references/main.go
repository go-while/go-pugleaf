package main

import (
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// appVersion is set at build time (build_fix-references.sh: -X main.appVersion).
var appVersion = "-unset-"

// fixRefsExitTimeout bounds the wait for background goroutines in fixRefsExit.
const fixRefsExitTimeout = 60 * time.Second

var (
	fixRefsStopOnce sync.Once
	// fixRefsExitMu serializes fixRefsExit: the first caller tears down and exits, a
	// concurrent second one (the signal handler vs. main) waits here until the process is gone.
	fixRefsExitMu sync.Mutex
	// fixRefsStopReq is set by the first SIGINT/SIGTERM: main stops after the current newsgroup.
	fixRefsStopReq atomic.Bool
)

// fixRefsExitSignaled is the exit code of a run ended by a signal.
const fixRefsExitSignaled = 130

// fixRefsExit tears the database down (close StopChan once, wait for the background
// goroutines up to fixRefsExitTimeout, Shutdown) and exits with code. It is the only
// way out of main once the database is open.
func fixRefsExit(db *database.Database, code int) {
	fixRefsExitMu.Lock() // never unlocked: os.Exit below ends the process
	fixRefsExitLocked(db, code)
}

// fixRefsExitNow is the second-signal exit: it tears down like fixRefsExit unless a teardown
// already holds fixRefsExitMu (it may be waiting on db.WG for up to a minute); then it
// exits at once without waiting for it.
func fixRefsExitNow(db *database.Database) {
	if !fixRefsExitMu.TryLock() {
		log.Printf("[FIX-REFS] teardown already running: exiting now")
		os.Exit(fixRefsExitSignaled)
	}
	fixRefsExitLocked(db, fixRefsExitSignaled) // never unlocked: it ends the process
}

// fixRefsExitLocked is fixRefsExit for a caller that holds fixRefsExitMu.
func fixRefsExitLocked(db *database.Database, code int) {
	if db != nil {
		fixRefsStopOnce.Do(func() {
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
			case <-time.After(fixRefsExitTimeout):
				log.Printf("[FIX-REFS] background goroutines did not stop within %v, shutting down anyway", fixRefsExitTimeout)
			}
		}
		if err := db.Shutdown(); err != nil {
			log.Printf("[FIX-REFS] database shutdown failed: %v", err)
			if code == 0 {
				code = 1
			}
		}
	}
	os.Exit(code)
}

// fixRefsSignalLoop handles the signals of sigChan: the first one calls requestStop
// (main stops after the current newsgroup), a second one calls exitNow. It returns
// after the second signal or when sigChan is closed.
func fixRefsSignalLoop(sigChan <-chan os.Signal, requestStop, exitNow func()) {
	sig, ok := <-sigChan
	if !ok {
		return
	}
	log.Printf("[FIX-REFS] Received %v: stopping after the current newsgroup (send it again to stop now)", sig)
	requestStop()
	sig, ok = <-sigChan
	if !ok {
		return
	}
	log.Printf("[FIX-REFS] Received %v again: stopping now", sig)
	exitNow()
}

// fixRefsHandleSignals registers SIGINT/SIGTERM for the run with the open database db;
// both ways out go through fixRefsExit (exit code fixRefsExitSignaled).
func fixRefsHandleSignals(db *database.Database) {
	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	// ends with the process: every way out of main is fixRefsExit (os.Exit)
	go fixRefsSignalLoop(sigChan, func() { fixRefsStopReq.Store(true) }, func() { fixRefsExitNow(db) })
}

// usageText is the usage line and example printed when -data or -group is empty.
func usageText(prog string) (usage, example string) {
	usage = fmt.Sprintf("Usage: %s -data <data-dir> -group <newsgroup-name> [options]\n", prog)
	example = fmt.Sprintf("  %s -data /path/to/data -group comp.lang.go\n", prog)
	return usage, example
}

// dryRunHint tells how to leave the dry run: -dry-run defaults to true.
func dryRunHint() string {
	return "Run with -dry-run=false to apply fixes\n"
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

// groupDBExists checks the file, as cmd/expire-news: the catalog count can lag committed articles.
func groupDBExists(db *database.Database, groupName string) (bool, error) {
	path := database.GroupDBFile(db.GetDataDir(), groupName)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

// parseRawHeaders parses raw header string (with \n line breaks) into a map
func parseRawHeaders(rawHeaders string) map[string][]string {
	headers := make(map[string][]string)

	lines := strings.Split(rawHeaders, "\n")
	var currentHeader string
	var currentValue []string

	for _, line := range lines {
		// Check if this is a continuation line (starts with space or tab)
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			// This is a continuation of the previous header
			if currentHeader != "" {
				currentValue = append(currentValue, line)
			}
		} else {
			// This is a new header or end of headers
			if currentHeader != "" {
				// Store the previous header
				headers[strings.ToLower(currentHeader)] = currentValue
			}

			// Parse the new header
			if strings.Contains(line, ":") {
				parts := strings.SplitN(line, ":", 2)
				if len(parts) == 2 {
					currentHeader = strings.TrimSpace(parts[0])
					currentValue = []string{strings.TrimSpace(parts[1])}
				}
			} else {
				// No colon found, reset
				currentHeader = ""
				currentValue = nil
			}
		}
	}

	// Don't forget the last header
	if currentHeader != "" {
		headers[strings.ToLower(currentHeader)] = currentValue
	}

	return headers
}

func main() {
	config.AppVersion = appVersion
	database.NO_CACHE_BOOT = true // prevents booting caches
	var (
		newsgroup      = flag.String("group", "$all", "Newsgroup name to fix (required) (\\$all to fix all)")
		verbose        = flag.Bool("v", true, "Verbose output")
		dryRun         = flag.Bool("dry-run", true, "Show what would be fixed without making changes")
		limit          = flag.Int("limit", 0, "Limit number of articles to process (0 = no limit)")
		rebuildThreads = flag.Bool("rebuild-threads", false, "Rebuild thread relationships after fixing references (default: false)")
		batchSize      = flag.Int("batch-size", 10000, "Number of articles to process in each batch (for large datasets)")
		dataDir        = flag.String("data", "./data", "Directory to store database files")
	)
	flag.Parse()

	if *dataDir == "" || *newsgroup == "" {
		usage, example := usageText(os.Args[0])
		fmt.Fprint(os.Stderr, usage)
		fmt.Fprintf(os.Stderr, "\nOptions:\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\nExample:\n")
		fmt.Fprint(os.Stderr, example)
		os.Exit(1)
	}

	if *limit < 0 || *batchSize <= 0 {
		fmt.Fprintln(os.Stderr, "Error: -limit must be nonnegative and -batch-size must be positive")
		os.Exit(1)
	}

	// Validate database path
	if _, err := os.Stat(*dataDir); os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "Error: Database path '%s' does not exist\n", *dataDir)
		os.Exit(1)
	}

	log.Printf("go-pugleaf References Header Fix Tool (version: %s)", config.AppVersion)

	// Initialize database connection
	dbConfig := database.DefaultDBConfig()
	dbConfig.DataDir = *dataDir

	db, err := database.OpenDatabase(dbConfig)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	fixRefsHandleSignals(db)

	var newsgroups []*models.Newsgroup
	if *newsgroup != "$all" && *newsgroup != "" {
		found, unknown, err := resolveNamedGroups(db, []string{*newsgroup})
		if err != nil {
			log.Printf("[FIX-REFS] %v", err)
			fixRefsExit(db, 1)
		}
		if len(unknown) > 0 {
			fmt.Fprintf(os.Stderr, "Error: unknown newsgroup '%s'\n", strings.Join(unknown, "', '"))
			fixRefsExit(db, 1)
		}
		newsgroups = found
	} else {
		newsgroups, err = db.MainDBGetAllNewsgroups()
		if err != nil {
			log.Printf("[FIX-REFS] failed to get newsgroups from database: %v", err)
			fixRefsExit(db, 1)
		}
	}

	fmt.Printf("🔧 Starting References Header Fix Tool for go-pugleaf\n")
	fmt.Printf("====================================================\n")
	fmt.Printf("📂 Data Path: %s\n", *dataDir)
	fmt.Printf("📊 Newsgroups: %d\n", len(newsgroups))
	fmt.Printf("🔍 Dry Run: %v\n", *dryRun)
	fmt.Printf("📝 Verbose: %v\n", *verbose)
	fmt.Printf("🧵 Rebuild Threads: %v\n", *rebuildThreads)
	if *limit > 0 {
		fmt.Printf("🔢 Limit: %d articles\n", *limit)
	}
	fmt.Printf("\n")

	var totalProcessed, totalFixed, missingGroups, failures int
	stopped := false

	for i, newsgroup := range newsgroups {
		if fixRefsStopReq.Load() {
			fmt.Printf("🛑 Stopped by a signal after %d of %d newsgroups\n", i, len(newsgroups))
			stopped = true
			break
		}
		// GetGroupDB would create a database for a group without one (issues.md #3).
		exists, err := groupDBExists(db, newsgroup.Name)
		if err != nil {
			fmt.Printf("❌ [%d/%d] %s: %v\n", i+1, len(newsgroups), newsgroup.Name, err)
			failures++
			continue
		}
		if !exists {
			missingGroups++
			if newsgroup.MessageCount > 0 {
				fmt.Printf("⚠️  [%d/%d] %s: no group database file, but %d articles recorded\n", i+1, len(newsgroups), newsgroup.Name, newsgroup.MessageCount)
			}
			continue
		}
		fmt.Printf("🔍 [%d/%d] Processing newsgroup: %s\n", i+1, len(newsgroups), newsgroup.Name)

		groupDB, err := db.GetGroupDB(newsgroup.Name)
		if err != nil {
			fmt.Printf("   ❌ Failed to get group database: %v\n", err)
			failures++
			continue
		}

		// on an error, processed and fixed hold the batches committed before it
		processed, fixed, err := fixReferencesInNewsgroup(groupDB, *dryRun, *verbose, *limit, *batchSize)
		totalProcessed += processed
		totalFixed += fixed
		if err != nil {
			fmt.Printf("   ❌ Failed to fix references: %v\n", err)
			failures++
			groupDB.Return()
			continue
		}

		// Rebuild threads if requested
		if *rebuildThreads && !*dryRun {
			fmt.Printf("   🧵 Rebuilding thread relationships...\n")
			report, err := db.RebuildThreadsFromScratch(newsgroup.Name, *verbose, groupDB)
			if err != nil {
				fmt.Printf("   ❌ Failed to rebuild threads: %v\n", err)
				failures++
			} else {
				fmt.Printf("   ✅ Rebuilt %d thread relationships\n", report.ThreadsRebuilt)
			}
		}

		groupDB.Return()

		if processed > 0 {
			if fixed > 0 {
				fmt.Printf("   📊 Processed: %d articles, Fixed: %d references\n", processed, fixed)
			} else {
				fmt.Printf("   ✅ Processed: %d articles, no broken references found\n", processed)
			}
		} else {
			fmt.Printf("   📭 No articles to process\n")
		}
	}

	fmt.Printf("\n")
	fmt.Printf("====================================================\n")
	fmt.Printf("REFERENCES HEADER FIX SUMMARY\n")
	fmt.Printf("====================================================\n")
	fmt.Printf("Total articles processed: %d\n", totalProcessed)
	fmt.Printf("Total references fixed: %d\n", totalFixed)
	if missingGroups > 0 {
		fmt.Printf("Skipped %d groups without a database file\n", missingGroups)
	}
	if failures > 0 {
		fmt.Printf("\n❌ %d newsgroups failed, see above\n", failures)
	}
	if *dryRun {
		fmt.Printf("\n🔍 DRY RUN - No changes were made\n")
		fmt.Print(dryRunHint())
	} else if totalFixed > 0 {
		fmt.Printf("\n✅ References headers have been fixed\n")
		fmt.Printf("💡 Consider rebuilding thread indexes for better performance\n")
	} else if failures == 0 {
		fmt.Printf("\n✅ No broken references found - all headers are correct\n")
	}
	if stopped {
		fixRefsExit(db, fixRefsExitSignaled)
	}
	fixRefsExit(db, min(failures, 1))
}

func fixReferencesInNewsgroup(groupDB *database.GroupDB, dryRun, verbose bool, limit, batchSize int) (int, int, error) {
	// Expiry leaves gaps in the article numbers. Limit the eligible rows themselves.
	if limit == 0 {
		limit = -1 // SQLite LIMIT -1 returns all rows.
	}
	var totalCount int
	const countQuery = `SELECT COUNT(*) FROM (
		SELECT 1 FROM articles WHERE headers_json IS NOT NULL AND headers_json != '' LIMIT ?
	)`
	if err := database.RetryableQueryRowScan(groupDB.DB, countQuery, []any{limit}, &totalCount); err != nil {
		return 0, 0, fmt.Errorf("failed to get article count: %w", err)
	}

	if verbose {
		fmt.Printf("   📊 Processing %d articles in batches of %d\n", totalCount, batchSize)
	}

	var totalProcessed, totalFixed int
	var last sql.NullInt64
	for totalProcessed < totalCount {
		n := min(batchSize, totalCount-totalProcessed)
		processed, fixed, err := processBatch(groupDB, dryRun, verbose, &last, n)
		if err != nil {
			return totalProcessed, totalFixed, fmt.Errorf("failed to process batch at offset %d: %w", totalProcessed, err)
		}
		if processed == 0 {
			break // articles may have expired since the count
		}
		totalProcessed += processed
		totalFixed += fixed

		if verbose {
			fmt.Printf("   📊 Progress: %d/%d articles processed (%d%%), %d fixed so far\n",
				totalProcessed, totalCount, (totalProcessed*100)/totalCount, totalFixed)
		}
	}

	return totalProcessed, totalFixed, nil
}

func processBatch(groupDB *database.GroupDB, dryRun, verbose bool, last *sql.NullInt64, batchSize int) (int, int, error) {
	// Resume after the last row without rescanning the prefix or skipping rows
	// when an earlier batch's articles expire.
	query := `SELECT article_num, message_id, "references", headers_json
		FROM articles WHERE headers_json IS NOT NULL AND headers_json != ''`
	var args []any
	if last.Valid {
		query += " AND article_num > ?"
		args = append(args, last.Int64)
	}
	query += " ORDER BY article_num LIMIT ?"
	rows, err := database.RetryableQuery(groupDB.DB, query, append(args, batchSize)...)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to query articles: %w", err)
	}
	defer rows.Close()

	var processed, fixed int
	var tx *sql.Tx

	if !dryRun {
		tx, err = groupDB.DB.Begin()
		if err != nil {
			return 0, 0, fmt.Errorf("failed to begin transaction: %w", err)
		}
		defer tx.Rollback()
	}

	for rows.Next() {
		var messageID, headersJSON string
		var storedReferences sql.NullString // NULL is legal: it compares as ""

		if err := rows.Scan(last, &messageID, &storedReferences, &headersJSON); err != nil {
			return processed, fixed, fmt.Errorf("failed to scan article: %w", err)
		}
		articleNum := last.Int64
		if verbose {
			log.Printf("processing: ng:'%s' msgId='%s' (%d)", groupDB.Newsgroup, messageID, articleNum)
		}
		processed++

		// Parse the raw headers string (not JSON, despite the field name)
		headers := parseRawHeaders(headersJSON)

		// Extract the correct references using our fixed function
		correctReferences := common.GetHeaderFirst(headers, "references")
		// Check if the stored references differ from the correct ones
		if storedReferences.String != correctReferences {
			if verbose {
				fmt.Printf("   🔧 Article %d (%s):\n", articleNum, messageID)
				fmt.Printf("      Old: %q\n", storedReferences.String)
				fmt.Printf("      New: %q\n", correctReferences)
			}

			if !dryRun {
				if _, err := tx.Exec("UPDATE articles SET \"references\" = ? WHERE article_num = ?", correctReferences, articleNum); err != nil {
					return processed, fixed, fmt.Errorf("failed to update article %d: %w", articleNum, err)
				}
			}
			fixed++
		}
	}

	if err = rows.Err(); err != nil {
		return processed, fixed, fmt.Errorf("error iterating rows: %w", err)
	}

	if !dryRun && tx != nil {
		if err := tx.Commit(); err != nil {
			return processed, fixed, fmt.Errorf("failed to commit reference fixes: %w", err)
		}
	}

	return processed, fixed, nil
}
