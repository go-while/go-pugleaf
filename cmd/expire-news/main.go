// News article expiration tool for go-pugleaf
package main

import (
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/processor"
)

var appVersion = "-unset-"

// showUsageExamples displays usage examples for expiring articles
func showUsageExamples() {
	fmt.Println("\n=== News Article Expiration Tool ===")
	fmt.Println("This tool expires (deletes) old articles from newsgroups based on age.")
	fmt.Println()
	fmt.Println("Basic Usage:")
	fmt.Println("  ./expire-news -group '$all' -days 30")
	fmt.Println("  ./expire-news -group news.admin.peering -days 90")
	fmt.Println("  ./expire-news -group alt.* -days 7")
	fmt.Println("  ./expire-news -group comp.* -days 60")
	fmt.Println()
	fmt.Println("Options:")
	fmt.Println("  -group: Newsgroup(s) to expire ('$all' for all groups, prefix.* for wildcard)")
	fmt.Println("  -days: Delete articles older than N days")
	fmt.Println("  -dry-run: Show what would be deleted without actually deleting")
	fmt.Println("  -batch-size: Number of articles to process per batch (default: 1000)")
	fmt.Println("  -respect-expiry: Honor per-group expiry_days settings from database")
	fmt.Println("  -peer-cutoff: Match peer intake's age limit and sender timestamp")
	fmt.Println("  -prune: Remove oldest articles to respect max_articles limit per group")
	fmt.Println("  -trim-history: Trim history locations one day after article deletion")
	fmt.Println("                 (default: history entries are kept, so expired articles are still")
	fmt.Println("                 rejected as duplicates when offered again). It also prunes the")
	fmt.Println("                 remembered rejects older than the HistoryRejectDays setting")
	fmt.Println("  -history-init: with -trim-history: create a new empty v3 history index although group")
	fmt.Println("                 databases with articles exist; for one run only, then drop it. Only for")
	fmt.Println("                 a deliberately empty history: convert a v2 index with history-rebuild")
	fmt.Println("                 -v3-migrate; without a v2 index use history-rebuild -v3-migrate")
	fmt.Println("                 -v3-migrate-from-groupdbs")
	fmt.Println()
	fmt.Println("Safety Features:")
	fmt.Println("  - Always runs in dry-run mode first unless -force is specified")
	fmt.Println("  - Respects per-group expiry_days settings when -respect-expiry is used")
	fmt.Println("  - Respects per-group max_articles settings when -prune is used")
	fmt.Println("  - Processes articles in batches to avoid memory issues")
	fmt.Println("  - Updates newsgroup counters after successful operations")
	fmt.Println()
	fmt.Println("Examples:")
	fmt.Println("  # Dry run: see what would be expired in all groups older than 30 days")
	fmt.Println("  ./expire-news -group '$all' -days 30 -dry-run")
	fmt.Println()
	fmt.Println("  # Actually expire articles in alt.* groups older than 7 days")
	fmt.Println("  ./expire-news -group 'alt.*' -days 7 -force")
	fmt.Println()
	fmt.Println("  # Use per-group expiry settings from database")
	fmt.Println("  ./expire-news -group '$all' -respect-expiry -force")
	fmt.Println()
	fmt.Println("  # Prune groups to respect max_articles limit")
	fmt.Println("  ./expire-news -group '$all' -prune -force")
	fmt.Println()
	fmt.Println("  # Combine expiry and pruning")
	fmt.Println("  ./expire-news -group '$all' -days 30 -prune -force")
	fmt.Println()
	fmt.Println("  # Expire articles and trim their history after one day")
	fmt.Println("  ./expire-news -group '$all' -days 30 -force -trim-history")
	fmt.Println()
}

func main() {
	config.AppVersion = appVersion
	database.NO_CACHE_BOOT = true // prevents booting caches
	log.Printf("Starting go-pugleaf News Expiration Tool (version %s)", appVersion)
	// Command line flags
	var (
		targetGroup   = flag.String("group", "", "Newsgroup to expire ('$all', specific group, or wildcard like news.*)")
		expireDays    = flag.Int("days", 0, "Delete articles older than N days (0 = use per-group settings)")
		dryRun        = flag.Bool("dry-run", false, "Show what would be deleted without actually deleting")
		force         = flag.Bool("force", false, "Actually perform deletions (required for non-dry-run)")
		batchSize     = flag.Int("batch-size", 1000, "Number of articles to process per batch")
		respectExpiry = flag.Bool("respect-expiry", false, "Use per-group expiry_days settings from database")
		peerCutoff    = flag.Bool("peer-cutoff", false, "Expire using the configured peer intake age limit and sender timestamp")
		prune         = flag.Bool("prune", false, "Remove oldest articles to respect max_articles limit per group")
		trimHistory   = flag.Bool("trim-history", false, "Trim history one day after article deletion (default: keep history entries)")
		historyInit   = flag.Bool("history-init", false, "with -trim-history: "+database.HistoryInitFlagUsage)
		showHelp      = flag.Bool("help", false, "Show usage examples and exit")
		dataDir       = flag.String("data", "./data", "Directory to store database files")
	)
	flag.Parse()

	// Show help if requested
	if *showHelp {
		showUsageExamples()
		os.Exit(0)
	}

	// Validation
	if *targetGroup == "" {
		log.Fatal("Error: -group flag is required. Use -help for examples.")
	}

	if *peerCutoff && (*expireDays != 0 || *respectExpiry) {
		log.Fatal("Error: -peer-cutoff cannot be combined with -days or -respect-expiry")
	}
	if !*peerCutoff && !*respectExpiry && *expireDays <= 0 && !*prune {
		log.Fatal("Error: use -days > 0, -respect-expiry, -peer-cutoff, or -prune")
	}

	if *batchSize <= 0 || *batchSize > 10000 {
		log.Fatal("Error: -batch-size must be between 1 and 10000")
	}

	// Safety check: require -force for actual deletions
	if !*dryRun && !*force {
		log.Fatal("Error: Must specify -force to actually delete articles, or use -dry-run to preview")
	}

	// Initialize database
	dbConfig := database.DefaultDBConfig()
	dbConfig.DataDir = *dataDir

	db, err := database.OpenDatabase(dbConfig)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}

	var peerExpiryCutoff time.Time
	if *peerCutoff {
		if age := db.PeerDateMaxAge(); age > 0 {
			peerExpiryCutoff = time.Now().Add(-age)
			log.Printf("PEER CUTOFF: expiring articles older than %s by their effective sender date%s", age, peerCutoffDefaultNote(db, age))
		} else {
			log.Printf("PEER CUTOFF: age expiry disabled by PeerArticleMaxAgeHours=0")
		}
	}

	// Set up signal handling for graceful shutdown. stopChan is closed on the first signal, so
	// the group loop and the reject prune (which does not read the signal channel) both see it.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	stopChan := make(chan struct{})
	go func() {
		<-sigChan
		log.Printf("Received shutdown signal, stopping...")
		close(stopChan)
	}()

	// History index: only opened for -trim-history in live mode
	var hist *history.History
	if *trimHistory && *dryRun {
		log.Printf("DRY RUN MODE: -trim-history has no effect")
	}
	if *historyInit && (!*trimHistory || *dryRun) {
		log.Printf("WARNING: -history-init has no effect without -trim-history in live mode (the history index is not opened)")
	}
	if *trimHistory && !*dryRun {
		history.ENABLE_HISTORY = true
		hcfg := history.DefaultConfig()
		hcfg.HistoryDir = filepath.Join(*dataDir, "history")
		hcfg.BatchTimeout = 50 // milliseconds; due trims hold the group write lock until history flushes
		hcfg.GroupDBs = db     // an empty history directory beside group DBs with articles is refused
		hcfg.AllowInit = *historyInit
		hcfg.Remote, err = db.HistoryRemote()
		if err != nil {
			log.Fatalf("history settings: %v", err)
		}
		hcfg.Remote.Stop = stopChan
		hist, err = history.NewHistory(hcfg, db.WG)
		if err != nil {
			log.Printf("Failed to open history: %v", err)
			shutdown(db, nil)
			os.Exit(1)
		}
		log.Printf("TRIM HISTORY: deleted articles will be kept in history for one day")
		log.Printf("TRIM HISTORY: remembered rejects older than %d days will be pruned (0 = kept)", db.HistoryRejectDays())
	}

	// Get newsgroups to process
	newsgroups, err := getNewsgroupsToExpire(db, *targetGroup)
	if err == nil && hist != nil {
		// A group that was deactivated after an expiry still has history trims waiting in its
		// file: with -trim-history the inactive groups come too, for those trims only.
		var inactive []*models.Newsgroup
		inactive, err = inactiveNewsgroups(db, *targetGroup)
		newsgroups = append(newsgroups, inactive...)
	}
	if err != nil {
		log.Printf("Failed to get newsgroups: %v", err)
		shutdown(db, hist)
		os.Exit(1)
	}

	if len(newsgroups) == 0 {
		log.Printf("No newsgroups found matching pattern: %s", *targetGroup)
		// Remembered rejects are not bound to a newsgroup: -trim-history still prunes them.
		if hist != nil {
			if !pruneExpiredRejects(hist, db.HistoryRejectDays(), stopChan) {
				shutdown(db, hist)
				os.Exit(1)
			}
		}
		shutdown(db, hist)
		return
	}

	log.Printf("Found %d newsgroups to process", len(newsgroups))
	if *dryRun {
		log.Printf("DRY RUN MODE: No articles will actually be deleted")
	} else {
		log.Printf("LIVE MODE: Articles will be permanently deleted")
	}

	if *prune {
		log.Printf("PRUNE MODE: Will respect max_articles limits")
	}
	if *expireDays > 0 || *respectExpiry || !peerExpiryCutoff.IsZero() {
		log.Printf("EXPIRY MODE: Will remove old articles")
	}

	// Process each newsgroup
	totalExpired := 0
	totalScanned := 0
	missingGroups := 0
	errorCount := 0
	interrupted := false
	skipTrims := false

groupLoop:
	for i, ng := range newsgroups {
		select {
		case <-stopChan:
			interrupted = true
			break groupLoop
		default:
		}

		// A fresh ISC catalog can have tens of thousands of unused groups.
		// Count them once instead of logging each requested operation for each group.
		exists, err := groupDBExists(db, ng.Name)
		if err != nil {
			log.Printf("Error checking database for %s: %v", ng.Name, err)
			errorCount++
			continue
		}
		if !exists {
			missingGroups++
			continue
		}

		// history trimming needs the main DB newsgroup ID
		var trimGroupID int64
		if hist != nil {
			trimGroupID = ng.ID
			if trimGroupID <= 0 {
				log.Printf("Error: no newsgroup ID for %s, skipping -trim-history", ng.Name)
				errorCount++
				continue
			}
			// Keep scheduling new removals even when the server is down.
			if !skipTrims {
				if err := trimGroupHistory(db, ng.Name, hist, stopChan); err != nil {
					errorCount++
					if errors.Is(err, history.ErrRemoteRemoval) {
						skipTrims = true
						log.Printf("Skipping remaining history trims after failure for %s: %v", ng.Name, err)
					} else {
						log.Printf("Error trimming history for %s: %v", ng.Name, err)
					}
				}
			}
		}
		if !ng.Active {
			continue // an inactive group is here for its history trims only
		}

		// Determine what operations to perform
		var operations []string
		var totalExpiredInGroup, totalScannedInGroup int

		// 1. First handle expiry by date if requested
		cutoffDate := peerExpiryCutoff
		if !*peerCutoff && (*expireDays > 0 || *respectExpiry) {
			effectiveExpireDays := *expireDays
			if *respectExpiry {
				effectiveExpireDays = ng.ExpiryDays
			}
			if effectiveExpireDays > 0 {
				cutoffDate = time.Now().AddDate(0, 0, -effectiveExpireDays)
			}
		}
		if !cutoffDate.IsZero() {
			log.Printf("[%d/%d] Expiring %s articles older than %s", i+1, len(newsgroups), ng.Name, cutoffDate.Format(time.RFC3339))
			expired, scanned, err := expireArticlesInGroup(db, ng.Name, cutoffDate, *batchSize, *dryRun, *peerCutoff, trimGroupID)
			totalExpiredInGroup += expired
			totalScannedInGroup += scanned
			if err != nil {
				log.Printf("Error expiring articles in %s: %v", ng.Name, err)
				errorCount++
				totalExpired += totalExpiredInGroup
				totalScanned += totalScannedInGroup
				continue
			}
			operations = append(operations, fmt.Sprintf("expired %d (age)", expired))
		}

		// 2. Then handle pruning by count if requested
		if *prune && ng.MaxArticles > 0 {
			log.Printf("Pruning %s to max %d articles", ng.Name, ng.MaxArticles)

			pruned, scanned, err := pruneArticlesInGroup(db, ng.Name, ng.MaxArticles, *batchSize, *dryRun, totalExpiredInGroup, trimGroupID)
			totalExpiredInGroup += pruned
			totalScannedInGroup += scanned
			if err != nil {
				log.Printf("Error pruning articles in %s: %v", ng.Name, err)
				errorCount++
				totalExpired += totalExpiredInGroup
				totalScanned += totalScannedInGroup
				continue
			}
			operations = append(operations, fmt.Sprintf("pruned %d (count)", pruned))
		} else if *prune && ng.MaxArticles == 0 {
			log.Printf("Skipping %s pruning (no max_articles limit set)", ng.Name)
		}

		// Report results
		if len(operations) == 0 {
			log.Printf("\n[%d/%d] No operations performed on %s", i+1, len(newsgroups), ng.Name)
		} else {
			operationStr := strings.Join(operations, ", ")
			if *dryRun {
				log.Printf("Would process %s: %s (scanned %d)", ng.Name, operationStr, totalScannedInGroup)
			} else {
				log.Printf("Processed %s: %s (scanned %d)", ng.Name, operationStr, totalScannedInGroup)
			}
		}

		totalExpired += totalExpiredInGroup
		totalScanned += totalScannedInGroup
	}

	// Remembered rejects are not bound to a newsgroup: the expired ones are pruned once per
	// run, after the groups (plan nntp-peering). An interrupted run leaves them for the next one.
	if hist != nil && !interrupted {
		if !pruneExpiredRejects(hist, db.HistoryRejectDays(), stopChan) {
			errorCount++
		}
		select {
		case <-stopChan: // a signal during the prune ended the walk early
			interrupted = true
		default:
		}
	}

	// Summary
	log.Printf("\n=== Expiration Summary ===")
	if missingGroups > 0 {
		log.Printf("Skipped %d groups without a database file", missingGroups)
	}
	if *dryRun {
		log.Printf("Would process %d articles total (scanned %d articles)", totalExpired, totalScanned)
		log.Printf("Use -force to actually perform deletions")
	} else {
		log.Printf("Processed %d articles total (scanned %d articles)", totalExpired, totalScanned)
	}
	if interrupted {
		log.Printf("Interrupted by shutdown signal")
	}

	if !shutdown(db, hist) {
		errorCount++
	}
	if errorCount > 0 {
		log.Printf("Completed with %d errors", errorCount)
		os.Exit(1)
	}
	if interrupted {
		os.Exit(130)
	}
}

var shutdownOnce sync.Once

// shutdown closes the history index (flushes queued removals) and then the database.
// OpenDatabase adds the batch orchestrators to db.WG, so StopChan must be closed and WG waited for.
func shutdown(db *database.Database, hist *history.History) (ok bool) {
	ok = true
	shutdownOnce.Do(func() {
		if hist != nil {
			if err := hist.Close(); err != nil {
				log.Printf("Failed to close history: %v", err)
				ok = false
			}
			hs := hist.GetStats()
			log.Printf("History closed: removes=%d committed=%d errors=%d", hs.TotalRemoves, hs.TotalCommitted, hs.Errors)
			if hs.Errors > 0 {
				ok = false
			}
		}
		close(db.StopChan)
		db.WG.Wait()
		if err := db.Shutdown(); err != nil {
			log.Printf("Failed to shutdown database: %v", err)
			ok = false
		}
	})
	return ok
}

// rejectPruner is the part of *history.History the reject prune uses (tests record the calls)
type rejectPruner interface {
	PruneRejects(days int, stop <-chan struct{}) (int64, error)
}

// pruneExpiredRejects removes the remembered rejects (plan nntp-peering) that are older than
// days days from the history index; days <= 0 keeps them as long as history. stop (closed by
// the signal handler) ends the walk between batches. It logs the result and reports whether the
// prune succeeded.
func pruneExpiredRejects(p rejectPruner, days int, stop <-chan struct{}) (ok bool) {
	if days <= 0 {
		log.Printf("TRIM HISTORY: HistoryRejectDays is 0, remembered rejects are kept")
		return true
	}
	n, err := p.PruneRejects(days, stop)
	if err != nil {
		log.Printf("Error pruning remembered rejects older than %d days (removed %d): %v", days, n, err)
		return false
	}
	log.Printf("TRIM HISTORY: pruned %d remembered rejects older than %d days", n, days)
	return true
}

// inactiveNewsgroups returns the inactive groups that targetGroup ($all or prefix*) selects.
func inactiveNewsgroups(db *database.Database, targetGroup string) ([]*models.Newsgroup, error) {
	prefix, wildcard := strings.CutSuffix(targetGroup, "*")
	if targetGroup != "$all" && !wildcard {
		return nil, nil
	}
	all, err := db.MainDBGetAllNewsgroups()
	if err != nil {
		return nil, fmt.Errorf("failed to get the inactive newsgroups: %v", err)
	}
	var inactive []*models.Newsgroup
	for _, ng := range all {
		if !ng.Active && (!wildcard || strings.HasPrefix(ng.Name, prefix)) {
			inactive = append(inactive, ng)
		}
	}
	return inactive, nil
}

// getNewsgroupsToExpire returns newsgroups matching the target pattern
func getNewsgroupsToExpire(db *database.Database, targetGroup string) ([]*models.Newsgroup, error) {
	var newsgroups []*models.Newsgroup
	var err error

	// Handle different target patterns
	switch {
	case targetGroup == "$all":
		// Get all active newsgroups
		newsgroups, err = db.MainDBGetAllNewsgroups()
		if err != nil {
			return nil, fmt.Errorf("failed to get all newsgroups: %v", err)
		}
		// Filter to only active groups
		var activeGroups []*models.Newsgroup
		for _, ng := range newsgroups {
			nga, err := db.GetActiveNewsgroupByName(ng.Name)
			if err == nil && nga != nil && nga.Active {
				activeGroups = append(activeGroups, ng)
			}
		}
		newsgroups = activeGroups

	case strings.HasSuffix(targetGroup, "*"):
		// Wildcard pattern
		prefix := strings.TrimSuffix(targetGroup, "*")
		allGroups, err := db.MainDBGetAllNewsgroups()
		if err != nil {
			return nil, fmt.Errorf("failed to get newsgroups for wildcard: %v", err)
		}

		for _, ng := range allGroups {
			if strings.HasPrefix(ng.Name, prefix) {
				nga, err := db.GetActiveNewsgroupByName(ng.Name)
				if err == nil && nga != nil && nga.Active {
					newsgroups = append(newsgroups, ng)
				}
			}
		}

	default:
		// Specific group: MainDBGetNewsgroup returns the full row, so ExpiryDays and
		// MaxArticles are the group's settings (GetActiveNewsgroupByName selects only
		// id, name, active; A-ops-6).
		ng, err := db.MainDBGetNewsgroup(targetGroup)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("newsgroup '%s' not found", targetGroup)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to get newsgroup '%s': %v", targetGroup, err)
		}
		if !ng.Active {
			return nil, fmt.Errorf("newsgroup '%s' is inactive", targetGroup)
		}
		newsgroups = append(newsgroups, ng)
	}

	return newsgroups, nil
}

// Keep the intake getter authoritative. Inspect the raw setting only to
// distinguish its default from an explicitly configured age of 240 hours.
func peerCutoffDefaultNote(db *database.Database, age time.Duration) string {
	if age != time.Duration(config.DefaultPeerDateMaxAgeHours)*time.Hour {
		return ""
	}
	value, err := db.GetConfigValue(config.CFG_KEY_PEERDATEMAXAGE)
	if err != nil {
		return " (default, PeerArticleMaxAgeHours unreadable)"
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return " (default, PeerArticleMaxAgeHours unset)"
	}
	if hours, err := strconv.Atoi(value); err != nil || hours != config.DefaultPeerDateMaxAgeHours {
		return " (default, PeerArticleMaxAgeHours invalid)"
	}
	return ""
}

// The catalog count can lag committed articles. Check the file instead.
func groupDBExists(db *database.Database, groupName string) (bool, error) {
	path := database.GroupDBFile(db.GetDataDir(), groupName)
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("group database %s is not a regular file", path)
	}
	return true, nil
}

// Recheck at each open: GetGroupDB would create a missing file.
func existingGroupDB(db *database.Database, groupName string) (*database.GroupDB, error) {
	if exists, err := groupDBExists(db, groupName); err != nil || !exists {
		return nil, err
	}
	return db.GetGroupDB(groupName)
}

// replySpan is the article number range of the replies whose thread root a run deleted. They
// lose their threads rows with the root (deleteArticles) and are threaded again when the run
// of the group ends, as recover-db -thread-pending would thread them.
type replySpan struct{ lo, hi int64 }

// note widens the span by the replies that stay although their thread root is one of nums.
// It runs in the delete transaction, which holds the write lock: no reply comes in between.
func (s *replySpan) note(tx *sql.Tx, placeholders string, twice []any) error {
	var lo, hi sql.NullInt64
	if err := tx.QueryRow(fmt.Sprintf(
		"SELECT MIN(child_article), MAX(child_article) FROM threads WHERE root_article IN (%s) AND child_article NOT IN (%s)",
		placeholders, placeholders), twice...).Scan(&lo, &hi); err != nil {
		return fmt.Errorf("find the replies of expired thread roots: %w", err)
	}
	if lo.Valid && (s.lo == 0 || lo.Int64 < s.lo) {
		s.lo = lo.Int64
	}
	s.hi = max(s.hi, hi.Int64)
	return nil
}

// rethread threads the noted replies again and adds a failure to *errp. It reads only their
// number range, and nothing at all when no root with replies was deleted.
func (s *replySpan) rethread(db *database.Database, groupDB *database.GroupDB, errp *error) {
	if s.lo == 0 {
		return
	}
	if _, err := db.ThreadPendingArticles(groupDB, s.lo-1, s.hi, 0); err != nil {
		*errp = errors.Join(*errp, fmt.Errorf("thread the replies of expired thread roots again: %w", err))
	}
}

// expireArticlesInGroup expires articles older than cutoffDate in the specified group
func expireArticlesInGroup(db *database.Database, groupName string, cutoffDate time.Time, batchSize int, dryRun, peerCutoff bool, trimGroupID int64) (_, _ int, err error) {
	groupDB, err := existingGroupDB(db, groupName)
	if err != nil || groupDB == nil {
		return 0, 0, err
	}
	defer groupDB.Return()
	var orphans replySpan
	defer orphans.rethread(db, groupDB, &err)

	totalExpired := 0
	totalScanned := 0
	noDate := 0
	if !peerCutoff {
		cutoffDate = cutoffDate.Truncate(time.Second)
	}
	defer func() {
		if noDate > 0 {
			log.Printf("  %s: skipped %d articles without a usable expiry date", groupName, noDate)
		}
	}()
	// Process articles in batches using keyset paging on article_num
	// (OFFSET paging would skip rows because we delete between pages)
	var lastArticleNum int64 = 0
	for {
		// Get batch of articles with article_num > lastArticleNum
		articles, err := getArticleBatch(groupDB, lastArticleNum, batchSize, peerCutoff)
		if err != nil {
			return totalExpired, totalScanned, fmt.Errorf("failed to get article batch: %v", err)
		}

		if len(articles) == 0 {
			break // No more articles
		}

		// Process this batch
		expiredInBatch := 0
		var articlesToDelete []int64

		for _, article := range articles {
			totalScanned++

			if !article.DateSent.Valid {
				noDate++
				continue
			}
			if article.DateSent.Time.Before(cutoffDate) {
				expiredInBatch++
				articlesToDelete = append(articlesToDelete, article.Num)

				if len(articlesToDelete)%100 == 0 { // Log every 100 deletions
					if dryRun {
						log.Printf("  Would delete articles up to ID %d...", article.Num)
					} else {
						log.Printf("  Deleting articles up to ID %d...", article.Num)
					}
				}
			}
		}
		// Rows are ordered by article_num, so the last one is the highest seen
		lastArticleNum = articles[len(articles)-1].Num

		// Delete articles in this batch if not dry run
		if !dryRun && len(articlesToDelete) > 0 {
			deleted, err := expireBatch(db, groupDB, groupName, articlesToDelete, trimGroupID, &orphans)
			expiredInBatch = deleted
			if err != nil {
				return totalExpired + deleted, totalScanned, err
			}
		}

		totalExpired += expiredInBatch

		// Progress update
		if totalScanned%10000 == 0 {
			log.Printf("  Processed %d articles, expired %d so far...", totalScanned, totalExpired)
		}

		// If we got fewer articles than requested, we're done
		if len(articles) < batchSize {
			break
		}
	}

	return totalExpired, totalScanned, nil
}

// expireCandidate carries an article number and the date used by the expiry scan.
type expireCandidate struct {
	Num      int64
	DateSent sql.NullTime // Effective expiry date, which can come from Injection-Date.
}

// getArticleBatch retrieves up to limit articles with article_num > afterNum from the group database
func getArticleBatch(groupDB *database.GroupDB, afterNum int64, limit int, peerCutoff bool) ([]expireCandidate, error) {
	headersColumn := "NULL"
	if peerCutoff {
		headersColumn = "headers_json"
	}
	query := `
		SELECT article_num, date_sent, ` + headersColumn + `
		FROM articles
		WHERE article_num > ?
		ORDER BY article_num
		LIMIT ?
	`

	rows, err := database.RetryableQuery(groupDB.DB, query, afterNum, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var articles []expireCandidate
	for rows.Next() {
		var c expireCandidate
		var dateSent interface{}
		var headers sql.NullString
		if err := rows.Scan(&c.Num, &dateSent, &headers); err != nil {
			return nil, err
		}
		c.DateSent = toNullTime(dateSent)
		if peerCutoff && headers.Valid {
			injected := common.HeaderValue(strings.Split(headers.String, "\n"), "Injection-Date")
			if date := processor.PeerArticleAgeDate(time.Time{}, injected); !date.IsZero() {
				c.DateSent = sql.NullTime{Time: date, Valid: true}
			}
		}
		articles = append(articles, c)
	}

	return articles, rows.Err()
}

// dateSentLayouts are tried for date_sent values the sqlite driver did not convert to time.Time
var dateSentLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02",
}

// toNullTime converts a scanned date_sent value. NULL, empty or unparseable values are not Valid.
func toNullTime(v interface{}) sql.NullTime {
	var s string
	switch t := v.(type) {
	case time.Time:
		return sql.NullTime{Time: t, Valid: !t.IsZero()}
	case string:
		s = t
	case []byte:
		s = string(t)
	case int64:
		return sql.NullTime{Time: time.Unix(t, 0), Valid: t > 0}
	default:
		return sql.NullTime{}
	}
	s = strings.TrimSpace(s)
	for _, layout := range dateSentLayouts {
		if tm, err := time.Parse(layout, s); err == nil {
			return sql.NullTime{Time: tm, Valid: !tm.IsZero()}
		}
	}
	return sql.NullTime{}
}

// deleteArticles returns the number of article rows actually deleted and committed.
// With trim enabled, it records the future history removals in the same transaction. orphans gets
// the replies that lose their thread row with their root.
func deleteArticles(groupDB *database.GroupDB, articleNums []int64, trimGroupID int64, orphans *replySpan) (int, error) {
	if len(articleNums) == 0 {
		return 0, nil
	}

	// Begin transaction
	tx, err := groupDB.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var trimAt int64
	if trimGroupID > 0 {
		if _, err := tx.Exec(createPendingHistory); err != nil {
			return 0, fmt.Errorf("create pending history table: %w", err)
		}
		trimAt = time.Now().Add(historyRetentionAfterExpiry).UnixNano()
	}
	var deleted int64

	// Process in chunks to avoid SQLite parameter limits (max ~32k parameters)
	const maxChunkSize = 5000 // Stay well under SQLite limits

	for i := 0; i < len(articleNums); i += maxChunkSize {
		end := i + maxChunkSize
		if end > len(articleNums) {
			end = len(articleNums)
		}

		chunk := articleNums[i:end]

		// Create placeholders for this chunk
		placeholders := getPlaceholders(len(chunk))

		// Convert int64 slice to interface{} slice for SQL args
		args := make([]interface{}, len(chunk))
		for j, num := range chunk {
			args[j] = num
		}

		if trimGroupID > 0 {
			if err := queueHistoryTrim(tx, trimGroupID, trimAt, placeholders, args); err != nil {
				return 0, err
			}
		} else if err := cancelHistoryTrim(tx, placeholders, args); err != nil {
			return 0, err
		}

		// Delete from articles table (main table)
		query := fmt.Sprintf("DELETE FROM articles WHERE article_num IN (%s)", placeholders)
		result, err := tx.Exec(query, args...)
		if err != nil {
			return 0, fmt.Errorf("delete article batch: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("count deleted articles: %w", err)
		}
		deleted += count

		// No overview delete: the legacy overview table is gone since the unified schema (migrations/old/).

		// Thread rows: the expired articles' own rows, and every row of a thread whose root
		// expired (its thread_cache row goes below; the run threads those replies again when
		// it ends, see replySpan). A surviving reply whose parent expired keeps its row: it is
		// still in a live thread (intake and the rebuild write reply rows, plan
		// thread-orphan-followups), and dropping it would make the next reply to it a bogus root.
		threadQuery := fmt.Sprintf(
			"DELETE FROM threads WHERE root_article IN (%s) OR child_article IN (%s)",
			placeholders, placeholders)

		// We need to repeat args 2 times for the 2 IN clauses
		threadArgs := make([]interface{}, len(args)*2)
		copy(threadArgs[0:len(args)], args)
		copy(threadArgs[len(args):], args)

		if err := orphans.note(tx, placeholders, threadArgs); err != nil {
			return 0, err
		}
		_, err = tx.Exec(threadQuery, threadArgs...)
		if err != nil {
			// Don't fail if threads table doesn't exist
			log.Printf("Warning: failed to delete thread entries (table may not exist): %v", err)
		}

		// Thread caches of deleted roots (INT-5): otherwise a new article that got the same
		// number would inherit them.
		if err := deleteDerivedThreadRows(tx, placeholders, args); err != nil {
			return 0, err
		}
	}

	// Commit transaction
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(deleted), nil
}

// derivedThreadTables hold per-thread rows keyed by the thread root's article number. Child
// tables first: tree_stats references thread_cache.
var derivedThreadTables = []string{"tree_stats", "cached_trees", "thread_cache"}

// deleteDerivedThreadRows deletes the cached_trees, tree_stats and thread_cache rows whose
// thread_root is one of the deleted article numbers, inside the delete transaction. A missing
// table is skipped (older or minimal group databases); any other error fails the delete, so no
// article goes without its derived rows.
func deleteDerivedThreadRows(tx *sql.Tx, placeholders string, args []interface{}) error {
	for _, table := range derivedThreadTables {
		query := fmt.Sprintf("DELETE FROM %s WHERE thread_root IN (%s)", table, placeholders)
		if _, err := tx.Exec(query, args...); err != nil {
			if strings.Contains(err.Error(), "no such table") {
				continue
			}
			return fmt.Errorf("failed to delete %s rows: %v", table, err)
		}
	}
	return nil
}

// cleanupAfterDelete removes what the main database and the article cache still hold for the
// deleted article numbers of groupName (INT-5): the main-DB spam/user_spam_flags rows and the
// cached bodies. Errors are logged, the expiry goes on.
func cleanupAfterDelete(db *database.Database, groupName string, articleNums []int64) {
	if err := db.DeleteSpamRowsForArticles(groupName, articleNums); err != nil {
		log.Printf("Warning: %s: failed to delete spam flags of %d deleted articles: %v", groupName, len(articleNums), err)
	}
	if db.ArticleCache != nil {
		db.ArticleCache.ClearGroup(groupName)
	}
}

// getPlaceholders returns a comma-separated string of SQL placeholders (?) for the given count
func getPlaceholders(count int) string {
	if count <= 0 {
		return ""
	}
	if count == 1 {
		return "?"
	}
	// Simple and efficient: use strings.Repeat with Join
	return strings.Repeat("?, ", count-1) + "?"
}

// pruneArticlesInGroup removes oldest articles to keep the group under maxArticles limit
func pruneArticlesInGroup(db *database.Database, groupName string, maxArticles int, batchSize int, dryRun bool, ageExpired int, trimGroupID int64) (_, _ int, err error) {
	groupDB, err := existingGroupDB(db, groupName)
	if err != nil || groupDB == nil {
		return 0, 0, err
	}
	defer groupDB.Return()
	var orphans replySpan
	defer orphans.rethread(db, groupDB, &err)

	// First count total articles
	var totalArticles int
	err = database.RetryableQueryRowScan(groupDB.DB, "SELECT COUNT(*) FROM articles", nil, &totalArticles)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to count articles: %v", err)
	}

	if dryRun {
		survivors := max(0, totalArticles-ageExpired)
		return max(0, survivors-maxArticles), survivors, nil
	}
	if totalArticles <= maxArticles {
		log.Printf("Group %s has %d articles (under limit of %d)", groupName, totalArticles, maxArticles)
		return 0, totalArticles, nil
	}

	articlesToRemove := totalArticles - maxArticles
	log.Printf("Group %s has %d articles, need to remove %d to stay under limit of %d",
		groupName, totalArticles, articlesToRemove, maxArticles)

	// Get oldest articles to remove (by article_num, which generally corresponds to age)
	query := `
		SELECT article_num
		FROM articles
		ORDER BY article_num ASC
		LIMIT ?
	`

	rows, err := database.RetryableQuery(groupDB.DB, query, articlesToRemove)
	if err != nil {
		return 0, totalArticles, fmt.Errorf("failed to query oldest articles: %v", err)
	}
	defer rows.Close()

	var articlesToDelete []int64
	for rows.Next() {
		var articleNum int64
		err := rows.Scan(&articleNum)
		if err != nil {
			return 0, totalArticles, fmt.Errorf("failed to scan article number: %v", err)
		}
		articlesToDelete = append(articlesToDelete, articleNum)
	}

	if err = rows.Err(); err != nil {
		return 0, totalArticles, fmt.Errorf("error reading article results: %v", err)
	}

	// Delete articles in batches
	totalPruned := 0
	if len(articlesToDelete) > 0 {
		// Process in smaller batches to avoid transaction size issues
		for i := 0; i < len(articlesToDelete); i += batchSize {
			end := i + batchSize
			if end > len(articlesToDelete) {
				end = len(articlesToDelete)
			}

			batch := articlesToDelete[i:end]
			deleted, err := expireBatch(db, groupDB, groupName, batch, trimGroupID, &orphans)
			totalPruned += deleted
			if err != nil {
				return totalPruned, totalArticles, err
			}

			// Progress update for large deletions
			if len(articlesToDelete) > 1000 && totalPruned%1000 == 0 {
				log.Printf("  Pruned %d/%d articles so far...", totalPruned, len(articlesToDelete))
			}
		}
	}

	return totalPruned, totalArticles, nil
}

// expireBatch accounts for each committed delete before starting the next batch.
func expireBatch(db *database.Database, groupDB *database.GroupDB, groupName string, nums []int64, trimGroupID int64, orphans *replySpan) (int, error) {
	deleted, err := deleteArticles(groupDB, nums, trimGroupID, orphans)
	if err != nil || deleted == 0 {
		return deleted, err
	}

	// Read both marks in one snapshot. If expiry removes a row before the
	// writer reads back its assigned number, the persisted sequence still
	// records it. Use that number as a floor for the catalog's high marks.
	var lowWater, lastAssigned sql.NullInt64
	markErr := database.RetryableQueryRowScan(groupDB.DB, `
		WITH sequence AS (
		    SELECT COALESCE((SELECT last_num FROM article_num_seq WHERE id = 1), 0) AS last_num
		)
		SELECT COALESCE((SELECT MIN(article_num) FROM articles), last_num + 1), last_num
		FROM sequence
	`, nil, &lowWater, &lastAssigned)
	if markErr != nil {
		lowWater, lastAssigned = sql.NullInt64{}, sql.NullInt64{}
		markErr = fmt.Errorf("read watermarks after %d committed deletes: %w", deleted, markErr)
	}
	// The delta commutes with the writer's increment. Publish it even if the
	// watermark read failed, and preserve any newer marks the writer published.
	result, err := database.RetryableExec(db.GetMainDB(), `
		UPDATE newsgroups
		SET message_count = COALESCE(message_count, 0) - ?1,
		    low_water = MAX(COALESCE(low_water, 1), COALESCE(?2, 1)),
		    last_article = MAX(COALESCE(last_article, 0), COALESCE(?3, 0)),
		    high_water = MAX(COALESCE(high_water, 0), COALESCE(?3, 0))
		WHERE name = ?4`, deleted, lowWater, lastAssigned, groupName)
	if err == nil {
		var updated int64
		updated, err = result.RowsAffected()
		if err == nil && updated == 0 {
			err = sql.ErrNoRows
		}
	}
	if err != nil {
		err = fmt.Errorf("update catalog after %d committed deletes: %w", deleted, err)
	}
	cleanupAfterDelete(db, groupName, nums)
	return deleted, errors.Join(markErr, err)
}
