// Command nntp-analyze analyzes newsgroups on an NNTP server for go-pugleaf.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/processor"
)

// readGroupsFromActiveFile reads newsgroup names from an active file
// Active file format: "groupname high_article_number low_article_number posting_status"
func readGroupsFromActiveFile(filePath string) ([]string, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open active file '%s': %w", filePath, err)
	}
	defer file.Close()

	var groups []string
	scanner := bufio.NewScanner(file)
	lineNum := 0

	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())

		// Skip empty lines and comments
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Parse active file format: groupname high low status
		fields := strings.Fields(line)
		if len(fields) < 4 {
			// Skip malformed lines but don't fail
			fmt.Printf("Warning: Skipping malformed line %d in active file: %s\n", lineNum, line)
			continue
		}

		groupName := fields[0]
		if groupName == "" {
			continue
		}
		// The name ends up in cache and export paths: only RFC 5536 names
		// (no "/", no empty ".." component) are accepted.
		if !common.ValidGroupNameSyntax(groupName) {
			fmt.Printf("Warning: Skipping invalid newsgroup name on line %d in active file: %q\n", lineNum, groupName)
			continue
		}

		groups = append(groups, groupName)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading active file '%s': %w", filePath, err)
	}

	if len(groups) == 0 {
		return nil, fmt.Errorf("no valid newsgroups found in active file '%s'", filePath)
	}

	return groups, nil
}

// showUsageExamples displays usage examples for nntp-analyze
func showUsageExamples() {
	fmt.Println("\n=== NNTP Analyzer - Newsgroup Analysis Tool ===")
	fmt.Println("Fetches the XOVER data of newsgroups from one NNTP server, caches it below -data")
	fmt.Println("and prints statistics (article count, size distribution, date range).")
	fmt.Println("All flags: ./nntp-analyze -h")
	fmt.Println()
	fmt.Println("Selecting groups (-group or -groups-file is required):")
	fmt.Println("  One group:")
	fmt.Println("    ./nntp-analyze -group alt.test")
	fmt.Println()
	fmt.Println("  All newsgroups in the database below -data, or those with a name prefix:")
	fmt.Println("    ./nntp-analyze -data ./data -group '$all'")
	fmt.Println("    ./nntp-analyze -data ./data -group 'alt.*'")
	fmt.Println()
	fmt.Println("  Groups from an active file ('groupname high low status' per line):")
	fmt.Println("    ./nntp-analyze -groups-file /path/to/active")
	fmt.Println("    ./nntp-analyze -groups-file active.i2pn2.txt")
	fmt.Println()
	fmt.Println("Analysis Options:")
	fmt.Println("  Ignore the overview cache and fetch from the server again:")
	fmt.Println("    ./nntp-analyze -group alt.test -force-refresh")
	fmt.Println()
	fmt.Println("  Stop after N articles (default 0 = no limit; a limited run writes no overview cache):")
	fmt.Println("    ./nntp-analyze -group alt.test -max-analyze 5000")
	fmt.Println()
	fmt.Println("Date Range Analysis (filters the statistics; the cache always holds the whole group):")
	fmt.Println("  ./nntp-analyze -group alt.test -start-date 2000-01-01 -end-date 2024-12-31")
	fmt.Println("  ./nntp-analyze -group alt.test -start-date 2024-12-31")
	fmt.Println()
	fmt.Println("Export Results (written to -out, see Files):")
	fmt.Println("  ./nntp-analyze -group alt.test -export json   (writes <out>/alt.test.json)")
	fmt.Println("  ./nntp-analyze -group alt.test -export csv    (appends a row to <out>/alt.csv)")
	fmt.Println("  CSV files are named after the first part of the group name and get this header")
	fmt.Println("  when they are new or empty (it is also printed at the start of a -export csv run):")
	fmt.Print("    " + processor.GetAnalysisCSVHeader())
	fmt.Println()
	fmt.Println("Cache Management (only the cache file, no analysis):")
	fmt.Println("  ./nntp-analyze -group alt.test -cache-stats      (statistics from the cache file)")
	fmt.Println("  ./nntp-analyze -group alt.test -validate-cache   (checks the XOVER line format)")
	fmt.Println("  ./nntp-analyze -group alt.test -clear-cache      (deletes the cache file)")
	fmt.Println()
	fmt.Println("Server Configuration (defaults: -host " + defaultHost + " -port 563 -ssl=true):")
	fmt.Println("  The default -host is the public BlueWorldHosting archive, read-only and without a login (no -username/-password).")
	fmt.Println("  ./nntp-analyze -group alt.test -host news.server.com -port 563")
	fmt.Println("  ./nntp-analyze -group alt.test -host news.server.com -port 119 -ssl=false")
	fmt.Println("  ./nntp-analyze -group alt.test -username user -password pass")
	fmt.Println("  -timeout N sets the connect timeout in seconds (default 30) for every mode.")
	fmt.Println("  COMPRESS DEFLATE (RFC 8054) is on by default; a server without it is read uncompressed.")
	fmt.Println("  ./nntp-analyze -group alt.test -compress=false   (never send COMPRESS)")
	fmt.Println()
	fmt.Println("Files:")
	fmt.Println("  Overview cache: <-data>/cache/<-host without port>/<sha256 of group>.overview (default -data ./data)")
	fmt.Println("  Exports and the -groups-file summary: -out (default <-data>/" + defaultOutSubdir + ")")
	fmt.Println("  ./nntp-analyze -group alt.test -data ./data-test -out ./analyze-out -export json")
	fmt.Println()
	fmt.Println("Advanced Usage (Groups File):")
	fmt.Println("  ./nntp-analyze -groups-file active.txt -force-refresh")
	fmt.Println("  ./nntp-analyze -groups-file active.txt -max-analyze 1000")
	fmt.Println("  ./nntp-analyze -groups-file active.txt -export json")
	fmt.Println("  A -groups-file run also writes <out>/<active file path with / as _>.summary.txt")
	fmt.Println()
	fmt.Println("Analysis Output includes:")
	fmt.Println("  - Total article count and byte size")
	fmt.Println("  - Article number range (first/last)")
	fmt.Println("  - Date range (oldest/newest)")
	fmt.Println("  - Articles per day average")
	fmt.Println("  - Article size distribution")
	fmt.Println("  - Cache status")
	fmt.Println()
}

var appVersion = "-unset-"

// Defaults of the server flags (decision D-O2: the default is a public read-only server, the
// usage text says so). The project's former public server 81-171-22-215.pugleaf.net is gone;
// the BlueWorldHosting archive reads without a login.
const (
	defaultHost      = "archive.usenet.blueworldhosting.com"
	defaultUsername  = ""
	defaultPassword  = ""
	defaultOutSubdir = "analyze-out"
)

// resolveOutDir returns the export directory: -out when set, else <dataDir>/analyze-out.
func resolveOutDir(out, dataDir string) string {
	if out != "" {
		return out
	}
	return filepath.Join(dataDir, defaultOutSubdir)
}

// summaryFileName returns the groups-file summary path inside outDir. The active
// file path is flattened (separators replaced) so the result never leaves outDir.
func summaryFileName(outDir, activeFilePath string) string {
	name := strings.ReplaceAll(activeFilePath, "/", "_")
	name = strings.ReplaceAll(name, "\\", "_")
	return filepath.Join(outDir, name+".summary.txt")
}

func main() {
	config.AppVersion = appVersion
	database.NO_CACHE_BOOT = true // prevents booting caches
	log.Printf("Starting go-pugleaf NNTP Analyzer (version %s)", config.AppVersion)

	// Command line flags for NNTP server connection
	var (
		host       = flag.String("host", defaultHost, "NNTP hostname; the default is the public BlueWorldHosting archive (read-only, no login)")
		port       = flag.Int("port", 563, "NNTP port (563 is TLS: use -ssl=false for a plain-text port such as 119)")
		username   = flag.String("username", defaultUsername, "NNTP username (empty: no AUTHINFO; the default -host needs none)")
		password   = flag.String("password", defaultPassword, "NNTP password (used with -username)")
		ssl        = flag.Bool("ssl", true, "Use SSL/TLS connection")
		timeout    = flag.Int("timeout", 30, "Connection timeout in seconds")
		compress   = flag.Bool("compress", true, "Send COMPRESS DEFLATE (RFC 8054) after login; a server that refuses it is read uncompressed (-compress=false: never ask)")
		group      = flag.String("group", "", "Newsgroup to analyze: a name, '$all' or 'prefix.*' (the last two read the group list from the databases in -data); -group or -groups-file is required")
		groupsFile = flag.String("groups-file", "", "Path to an active file with the newsgroups to analyze (format: 'groupname high low status' per line); used instead of -group")

		// Analysis options
		forceRefresh       = flag.Bool("force-refresh", false, "Ignore the overview cache and fetch the XOVER data from the server again")
		maxAnalyzeArticles = flag.Int64("max-analyze", 0, "Maximum number of articles to analyze (0 = no limit); a limited run writes no overview cache")
		startDate          = flag.String("start-date", "", "Start date for the statistics (YYYY-MM-DD format)")
		endDate            = flag.String("end-date", "", "Inclusive end date for the statistics (YYYY-MM-DD, UTC)")
		exportFormat       = flag.String("export", "", "Export analysis results (json|csv) to -out: <group>.json, or a row appended to <hierarchy>.csv")
		validateCache      = flag.Bool("validate-cache", false, "Only validate the cache file of each selected group (no analysis)")
		clearCache         = flag.Bool("clear-cache", false, "Only delete the cache file of each selected group (no analysis)")
		cacheStats         = flag.Bool("cache-stats", false, "Only show statistics from the cache file of each selected group (no XOVER fetch)")
		showHelp           = flag.Bool("help", false, "Show usage examples and exit")
		dataDir            = flag.String("data", "./data", "Data root: overview cache in <data>/cache/<host>/, '$all'/'prefix.*' mode reads the group list from the databases here")
		outDirFlag         = flag.String("out", "", "Directory for -export files and the -groups-file summary (default: <data>/"+defaultOutSubdir+")")
	)
	flag.Parse()
	if *dataDir == "" {
		fmt.Println("Error: -data must not be empty")
		os.Exit(1)
	}
	outDir := resolveOutDir(*outDirFlag, *dataDir)

	// Show help if requested
	if *showHelp {
		showUsageExamples()
		os.Exit(0)
	}
	if *exportFormat == "csv" {
		log.Printf("Exporting analysis results to CSV format:")
		fmt.Println(processor.GetAnalysisCSVHeader())
	}
	// Validate required parameters
	if *group == "" && *groupsFile == "" {
		fmt.Println("Error: Either -group or -groups-file parameter is required")
		fmt.Println("Use -help to see usage examples")
		os.Exit(1)
	}

	// Handle groups from active file
	if *groupsFile != "" {
		if err := analyzeGroupsFromFile(*groupsFile, host, port, username, password, ssl, timeout, compress,
			forceRefresh, maxAnalyzeArticles, startDate, endDate,
			exportFormat, validateCache, clearCache, cacheStats, dataDir, outDir); err != nil {
			log.Fatalf("Analysis of groups from file failed: %v", err)
		}
		return
	}

	// Handle case for analyzing all groups
	if *group == "$all" || strings.HasSuffix(*group, "*") {
		if err := analyzeAllGroups(group, host, port, username, password, ssl, timeout, compress,
			forceRefresh, maxAnalyzeArticles, startDate, endDate,
			exportFormat, validateCache, clearCache, cacheStats, dataDir, outDir); err != nil {
			log.Fatalf("Analysis of all groups failed: %v", err)
		}
		return
	}

	// Run analysis for single group
	if err := processor.AnalyzeModeStandalone(host, port, username, password, ssl, timeout, compress, group,
		forceRefresh, maxAnalyzeArticles, startDate, endDate,
		exportFormat, validateCache, clearCache, cacheStats, dataDir, &outDir); err != nil {
		log.Fatalf("Analysis failed: %v", err)
	}
}

// analyzeBackendConfig is the shared pool configuration of the '$all'/'prefix.*' and
// -groups-file modes: 5 connections, -timeout as the connect timeout and -compress.
func analyzeBackendConfig(host string, port int, username, password string, ssl bool, timeoutSec int, compress bool) *nntp.BackendConfig {
	return &nntp.BackendConfig{
		Host:           host,
		Port:           port,
		SSL:            ssl,
		Username:       username,
		Password:       password,
		MaxConns:       5,
		ConnectTimeout: time.Duration(timeoutSec) * time.Second,
		Compress:       compress,
		//ReadTimeout:    60 * time.Second,
		//WriteTimeout:   30 * time.Second,
	}
}

// analyzeAllGroups performs analysis on all newsgroups found in the database using a shared connection pool
func analyzeAllGroups(group *string, host *string, port *int, username *string, password *string, ssl *bool, timeout *int, compress *bool,
	forceRefresh *bool, maxAnalyzeArticles *int64, startDate *string, endDate *string,
	exportFormat *string, validateCache *bool, clearCache *bool, cacheStats *bool, dataDir *string, outDir string) error {

	fmt.Printf("=== Analyzing Newsgroups: %s ===", *group)
	suffixWildcard := strings.HasSuffix(*group, "*")
	var wildcardNG string
	if suffixWildcard {
		// cut string by final *
		wildcardNG = strings.TrimSuffix(*group, "*")
		log.Printf("Using wildcard newsgroup prefix: '%s'", wildcardNG)
	}
	// Initialize database to get list of newsgroups
	dbConfig := database.DefaultDBConfig()
	dbConfig.DataDir = *dataDir

	db, err := database.OpenDatabase(dbConfig)
	if err != nil {
		return fmt.Errorf("failed to initialize database: %w", err)
	}
	// Same shutdown order as every other tool (cmd/web, cmd/nntp-fetcher):
	// stop the workers, wait for them, then close the databases. Shutdown is what
	// marks the group databases closed, which is how CronDB's loop exits.
	defer func() {
		close(db.StopChan)
		db.WG.Wait()
		if err := db.Shutdown(); err != nil {
			log.Printf("Failed to shutdown database: %v", err)
		}
	}()

	// Get all newsgroups from database using admin function (includes empty groups)
	newsgroups, err := db.MainDBGetAllNewsgroups()
	if err != nil {
		return fmt.Errorf("failed to get newsgroups from database: %w", err)
	}

	fmt.Printf("Found %d newsgroups in database (fetched %d)\n", len(newsgroups), len(newsgroups))

	if len(newsgroups) == 0 {
		fmt.Println("No newsgroups found in database")
		return nil
	}

	// Create NNTP connection configuration (-timeout applies here too)
	backendConfig := analyzeBackendConfig(*host, *port, *username, *password, *ssl, *timeout, *compress)

	fmt.Printf("Creating shared NNTP connection pool for %s:%d (SSL: %v)\n", *host, *port, *ssl)

	// Create shared connection pool - this will be reused for all groups
	pool := nntp.NewPool(backendConfig)
	defer pool.ClosePool()                 // Only close when ALL analysis is done
	defer processor.PrintPoolTraffic(pool) // runs before ClosePool

	// Create processor instance that will be reused for all groups.
	// The overview cache lives below -data (A-tools-7).
	proc := &processor.Processor{
		DB:             db,
		Pool:           pool,
		AnalyzeDataDir: *dataDir,
	}

	var successCount, errorCount int
	var allGroupsResults []*processor.GroupAnalysis
	var totalArticles, totalBytes int64
	var errorDetails []string // Track the actual error messages with group names
	overallSizeStats := &processor.ArticleSizeStats{}

	// Analyze each newsgroup using the shared processor and pool
	skipped := 0
	var scanGroups []*models.Newsgroup
	for _, ng := range newsgroups {
		if suffixWildcard && !strings.HasPrefix(ng.Name, wildcardNG) {
			//fmt.Printf("Skipping group '%s' (does not match wildcard prefix '%s')\n", ng.Name, wildcardNG)
			skipped++
			continue
		}
		scanGroups = append(scanGroups, ng)
	}
	for i, ng := range scanGroups {

		fmt.Printf("\n--- Analyzing %d/%d: %s ---\n", i+1, len(scanGroups), ng.Name)

		// Use the processor method - no more pool creation/destruction per group!
		analysis, err := proc.AnalyzeMode(ng.Name, *forceRefresh, *maxAnalyzeArticles,
			*startDate, *endDate, *exportFormat, *validateCache, *clearCache, *cacheStats, outDir)

		if err != nil {
			fmt.Printf("⚠ Analysis failed for '%s': %v\n", ng.Name, err)
			errorCount++
			errorDetails = append(errorDetails, fmt.Sprintf("%s: %v", ng.Name, err))
		} else {
			fmt.Printf("✓ Analysis completed for '%s'\n", ng.Name)
			successCount++

			// Collect results for aggregate statistics
			if analysis != nil {
				allGroupsResults = append(allGroupsResults, analysis)
				totalArticles += analysis.CachedArticles
				totalBytes += analysis.TotalBytes

				// Aggregate size statistics
				if analysis.SizeStats != nil {
					overallSizeStats.Under4K += analysis.SizeStats.Under4K
					overallSizeStats.Size4to16K += analysis.SizeStats.Size4to16K
					overallSizeStats.Size16to32K += analysis.SizeStats.Size16to32K
					overallSizeStats.Size32to64K += analysis.SizeStats.Size32to64K
					overallSizeStats.Size64to128K += analysis.SizeStats.Size64to128K
					overallSizeStats.Size128to256K += analysis.SizeStats.Size128to256K
					overallSizeStats.Size256to512K += analysis.SizeStats.Size256to512K
					overallSizeStats.Over512K += analysis.SizeStats.Over512K
					overallSizeStats.TotalBytes += analysis.SizeStats.TotalBytes
					overallSizeStats.TotalCount += analysis.SizeStats.TotalCount
				}
			}
		}
	}

	// Summary
	fmt.Printf("\n=== Analysis Summary ===\n")
	fmt.Printf("Total groups: %d\n", len(newsgroups))
	fmt.Printf("Successful: %d\n", successCount)
	fmt.Printf("Errors: %d\n", errorCount)

	if successCount > 0 {
		fmt.Printf("\n=== Aggregate Statistics ===\n")
		fmt.Printf("Total Articles Analyzed: %s\n", formatNumberWithCommas(totalArticles))
		fmt.Printf("Total Size: %s\n", formatBytes(totalBytes))
		if totalArticles > 0 {
			fmt.Printf("Average Article Size: %s\n", formatBytes(totalBytes/totalArticles))
		}

		// Show overall size distribution
		if overallSizeStats.TotalCount > 0 {
			fmt.Printf("\n=== Overall Article Size Distribution ===\n")
			overallSizeStats.PrintSizeDistribution()
		}

		// Show top 10 largest groups by article count
		if len(allGroupsResults) > 0 {
			fmt.Printf("\n=== Top 10 Groups by Article Count ===\n")
			printTopGroupsByArticles(allGroupsResults, 10)
		}

		// Show top 10 largest groups by total size
		if len(allGroupsResults) > 0 {
			fmt.Printf("\n=== Top 10 Groups by Total Size ===\n")
			printTopGroupsBySize(allGroupsResults, 10)
		}
	}

	if errorCount > 0 {
		fmt.Printf("⚠ %d groups had analysis errors:\n", errorCount)
		for _, errorDetail := range errorDetails {
			fmt.Printf("  - %s\n", errorDetail)
		}
	} else {
		fmt.Println("✓ All groups analyzed successfully!")
	}

	if len(processor.InvalidDates) > 0 {
		fmt.Println("\n=== Invalid Dates Found ===")
		for msgID, date := range processor.InvalidDates {
			fmt.Printf("Message ID: %s, Date: %s\n", msgID, date)
		}
		if more := processor.InvalidDateCount - len(processor.InvalidDates); more > 0 {
			fmt.Printf("… and %d more\n", more)
		}
	} else {
		fmt.Println("No invalid dates found in analyzed groups.")
	}

	fmt.Println("\n✓ Shared NNTP pool will now be closed")
	if errorCount > 0 {
		return fmt.Errorf("%d of %d groups failed", errorCount, len(scanGroups))
	}
	return nil
}

// analyzeGroupsFromFile performs analysis on newsgroups listed in an active file
func analyzeGroupsFromFile(filePath string, host *string, port *int, username *string, password *string, ssl *bool, timeout *int, compress *bool,
	forceRefresh *bool, maxAnalyzeArticles *int64, startDate *string, endDate *string,
	exportFormat *string, validateCache *bool, clearCache *bool, cacheStats *bool, dataDir *string, outDir string) error {

	fmt.Printf("=== Analyzing Newsgroups from Active File: %s ===\n", filePath)

	// Read groups from active file
	groupNames, err := readGroupsFromActiveFile(filePath)
	if err != nil {
		return fmt.Errorf("failed to read groups from active file: %w", err)
	}

	fmt.Printf("Found %d newsgroups in active file\n", len(groupNames))

	if len(groupNames) == 0 {
		fmt.Println("No newsgroups found in active file")
		return nil
	}

	// Create NNTP connection configuration
	backendConfig := analyzeBackendConfig(*host, *port, *username, *password, *ssl, *timeout, *compress)

	fmt.Printf("Creating shared NNTP connection pool for %s:%d (SSL: %v)\n", *host, *port, *ssl)

	// Create shared connection pool - this will be reused for all groups
	pool := nntp.NewPool(backendConfig)
	defer pool.ClosePool()                 // Only close when ALL analysis is done
	defer processor.PrintPoolTraffic(pool) // runs before ClosePool

	// Create processor instance that will be reused for all groups.
	// The overview cache lives below -data (A-tools-7).
	proc := &processor.Processor{
		Pool:           pool,
		AnalyzeDataDir: *dataDir,
	}

	var successCount, errorCount int
	var allGroupsResults []*processor.GroupAnalysis
	var totalArticles, totalBytes int64
	var errorDetails []string // Track the actual error messages with group names
	overallSizeStats := &processor.ArticleSizeStats{}

	// Analyze each newsgroup using the shared processor and pool
	for i, groupName := range groupNames {
		fmt.Printf("\n--- Analyzing %d/%d: %s ---\n", i+1, len(groupNames), groupName)

		// Use the processor method - no more pool creation/destruction per group!
		analysis, err := proc.AnalyzeMode(groupName, *forceRefresh, *maxAnalyzeArticles,
			*startDate, *endDate, *exportFormat, *validateCache, *clearCache, *cacheStats, outDir)

		if err != nil {
			fmt.Printf("⚠ Analysis failed for '%s': %v\n", groupName, err)
			errorCount++
			errorDetails = append(errorDetails, fmt.Sprintf("%s: %v", groupName, err))
		} else {
			fmt.Printf("✓ Analysis completed for '%s'\n", groupName)
			successCount++

			// Collect results for aggregate statistics
			if analysis != nil {
				allGroupsResults = append(allGroupsResults, analysis)
				totalArticles += analysis.CachedArticles
				totalBytes += analysis.TotalBytes

				// Aggregate size statistics
				if analysis.SizeStats != nil {
					overallSizeStats.Under4K += analysis.SizeStats.Under4K
					overallSizeStats.Size4to16K += analysis.SizeStats.Size4to16K
					overallSizeStats.Size16to32K += analysis.SizeStats.Size16to32K
					overallSizeStats.Size32to64K += analysis.SizeStats.Size32to64K
					overallSizeStats.Size64to128K += analysis.SizeStats.Size64to128K
					overallSizeStats.Size128to256K += analysis.SizeStats.Size128to256K
					overallSizeStats.Size256to512K += analysis.SizeStats.Size256to512K
					overallSizeStats.Over512K += analysis.SizeStats.Over512K
					overallSizeStats.TotalBytes += analysis.SizeStats.TotalBytes
					overallSizeStats.TotalCount += analysis.SizeStats.TotalCount
				}
			}
		}
	}

	// Write summary to file
	summaryFile := summaryFileName(outDir, filePath)
	summaryErr := writeSummaryToFile(summaryFile, groupNames, successCount, errorCount, totalArticles, totalBytes,
		overallSizeStats, allGroupsResults, errorDetails)
	if summaryErr == nil {
		fmt.Printf("\n✓ Summary written to: %s\n", summaryFile)
	}

	// Summary
	fmt.Printf("\n=== Analysis Summary ===\n")
	fmt.Printf("Total groups: %d\n", len(groupNames))
	fmt.Printf("Successful: %d\n", successCount)
	fmt.Printf("Errors: %d\n", errorCount)

	if successCount > 0 {
		fmt.Printf("\n=== Aggregate Statistics ===\n")
		fmt.Printf("Total Articles Analyzed: %s\n", formatNumberWithCommas(totalArticles))
		fmt.Printf("Total Size: %s\n", formatBytes(totalBytes))
		if totalArticles > 0 {
			fmt.Printf("Average Article Size: %s\n", formatBytes(totalBytes/totalArticles))
		}

		// Show overall size distribution
		if overallSizeStats.TotalCount > 0 {
			fmt.Printf("\n=== Overall Article Size Distribution ===\n")
			overallSizeStats.PrintSizeDistribution()
		}

		// Show top 10 largest groups by article count
		if len(allGroupsResults) > 0 {
			fmt.Printf("\n=== Top 10 Groups by Article Count ===\n")
			printTopGroupsByArticles(allGroupsResults, 10)
		}

		// Show top 10 largest groups by total size
		if len(allGroupsResults) > 0 {
			fmt.Printf("\n=== Top 10 Groups by Total Size ===\n")
			printTopGroupsBySize(allGroupsResults, 10)
		}
	}

	if errorCount > 0 {
		fmt.Printf("⚠ %d groups had analysis errors:\n", errorCount)
		for _, errorDetail := range errorDetails {
			fmt.Printf("  - %s\n", errorDetail)
		}
	} else if summaryErr == nil {
		fmt.Println("✓ All groups analyzed successfully!")
	}

	if len(processor.InvalidDates) > 0 {
		fmt.Println("\n=== Invalid Dates Found ===")
		for msgID, date := range processor.InvalidDates {
			fmt.Printf("Message ID: %s, Date: %s\n", msgID, date)
		}
		if more := processor.InvalidDateCount - len(processor.InvalidDates); more > 0 {
			fmt.Printf("… and %d more\n", more)
		}
	} else {
		fmt.Println("No invalid dates found in analyzed groups.")
	}

	fmt.Println("\n✓ Shared NNTP pool will now be closed")
	if summaryErr != nil {
		return fmt.Errorf("write summary %s (%d groups failed): %w", summaryFile, errorCount, summaryErr)
	}
	if errorCount > 0 {
		return fmt.Errorf("%d of %d groups failed", errorCount, len(groupNames))
	}
	return nil
}

// writeSummaryToFile writes the analysis summary to a file
func writeSummaryToFile(filename string, groupNames []string, successCount, errorCount int,
	totalArticles, totalBytes int64, overallSizeStats *processor.ArticleSizeStats,
	allGroupsResults []*processor.GroupAnalysis, errorDetails []string) error {

	// Create output directory if it doesn't exist
	if err := os.MkdirAll(filepath.Dir(filename), 0o750); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}

	// Create the summary file
	out, err := os.Create(filename)
	if err != nil {
		return fmt.Errorf("failed to create summary file: %w", err)
	}
	// The buffered writer keeps the first write error, including one in a helper.
	file := bufio.NewWriter(out)

	// Write summary content to file
	fmt.Fprintf(file, "=== Analysis Summary ===\n")
	fmt.Fprintf(file, "Total groups: %d\n", len(groupNames))
	fmt.Fprintf(file, "Successful: %d\n", successCount)
	fmt.Fprintf(file, "Errors: %d\n", errorCount)

	if successCount > 0 {
		fmt.Fprintf(file, "\n=== Aggregate Statistics ===\n")
		fmt.Fprintf(file, "Total Articles Analyzed: %s\n", formatNumberWithCommas(totalArticles))
		fmt.Fprintf(file, "Total Size: %s\n", formatBytes(totalBytes))
		if totalArticles > 0 {
			fmt.Fprintf(file, "Average Article Size: %s\n", formatBytes(totalBytes/totalArticles))
		}

		// Show overall size distribution
		if overallSizeStats.TotalCount > 0 {
			fmt.Fprintf(file, "\n=== Overall Article Size Distribution ===\n")
			writeSizeDistributionToFile(file, overallSizeStats)
		}

		// Show top 10 largest groups by article count
		if len(allGroupsResults) > 0 {
			fmt.Fprintf(file, "\n=== Top 10 Groups by Article Count ===\n")
			writeTopGroupsByArticlesToFile(file, allGroupsResults, 10)
		}

		// Show top 10 largest groups by total size
		if len(allGroupsResults) > 0 {
			fmt.Fprintf(file, "\n=== Top 10 Groups by Total Size ===\n")
			writeTopGroupsBySizeToFile(file, allGroupsResults, 10)
		}
	}

	if errorCount > 0 {
		fmt.Fprintf(file, "\n⚠ %d groups had analysis errors:\n", errorCount)
		for _, errorDetail := range errorDetails {
			fmt.Fprintf(file, "  - %s\n", errorDetail)
		}
	} else {
		fmt.Fprintf(file, "\n✓ All groups analyzed successfully!\n")
	}

	if len(processor.InvalidDates) > 0 {
		fmt.Fprintf(file, "\n=== Invalid Dates Found ===\n")
		for msgID, date := range processor.InvalidDates {
			fmt.Fprintf(file, "Message ID: %s, Date: %s\n", msgID, date)
		}
		if more := processor.InvalidDateCount - len(processor.InvalidDates); more > 0 {
			fmt.Fprintf(file, "… and %d more\n", more)
		}
	} else {
		fmt.Fprintf(file, "\nNo invalid dates found in analyzed groups.\n")
	}

	if err := file.Flush(); err != nil {
		_ = out.Close()
		return fmt.Errorf("failed to write summary file: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("failed to close summary file: %w", err)
	}
	return nil
}

// writeSizeDistributionToFile writes article size distribution to file: the count and
// the percentage of all articles per size range, as PrintSizeDistribution does.
func writeSizeDistributionToFile(file io.Writer, stats *processor.ArticleSizeStats) {
	row := func(label string, n int64) {
		pct := 0.0
		if stats.TotalCount > 0 {
			pct = float64(n) * 100 / float64(stats.TotalCount)
		}
		fmt.Fprintf(file, "%-12s %8s articles (%5.1f%%)\n", label, formatNumberWithCommas(n), pct)
	}
	row("< 4KB:", stats.Under4K)
	row("4KB-16KB:", stats.Size4to16K)
	row("16KB-32KB:", stats.Size16to32K)
	row("32KB-64KB:", stats.Size32to64K)
	row("64KB-128KB:", stats.Size64to128K)
	row("128KB-256KB:", stats.Size128to256K)
	row("256KB-512KB:", stats.Size256to512K)
	row("> 512KB:", stats.Over512K)
}

// writeTopGroupsByArticlesToFile writes top groups by article count to file
func writeTopGroupsByArticlesToFile(file io.Writer, results []*processor.GroupAnalysis, topN int) {
	// Sort by cached articles descending
	sorted := make([]*processor.GroupAnalysis, len(results))
	copy(sorted, results)

	for i := 0; i < len(sorted)-1; i++ {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[i].CachedArticles < sorted[j].CachedArticles {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}

	if topN > len(sorted) {
		topN = len(sorted)
	}

	for i := 0; i < topN; i++ {
		fmt.Fprintf(file, "%2d. %-50s %12s articles (%s)\n",
			i+1,
			sorted[i].GroupName,
			formatNumberWithCommas(sorted[i].CachedArticles),
			formatBytes(sorted[i].TotalBytes))
	}
}

// writeTopGroupsBySizeToFile writes top groups by total size to file
func writeTopGroupsBySizeToFile(file io.Writer, results []*processor.GroupAnalysis, topN int) {
	// Sort by total bytes descending
	sorted := make([]*processor.GroupAnalysis, len(results))
	copy(sorted, results)

	for i := 0; i < len(sorted)-1; i++ {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[i].TotalBytes < sorted[j].TotalBytes {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}

	if topN > len(sorted) {
		topN = len(sorted)
	}

	for i := 0; i < topN; i++ {
		avgSize := int64(0)
		if sorted[i].CachedArticles > 0 {
			avgSize = sorted[i].TotalBytes / sorted[i].CachedArticles
		}
		fmt.Fprintf(file, "%2d. %-50s %12s (%s articles, avg %s)\n",
			i+1,
			sorted[i].GroupName,
			formatBytes(sorted[i].TotalBytes),
			formatNumberWithCommas(sorted[i].CachedArticles),
			formatBytes(avgSize))
	}
}

// Helper functions for formatting and displaying results

// formatBytes formats byte counts in human readable format
func formatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	if n < 1024*1024 {
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	}
	if n < 1024*1024*1024 {
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1024*1024*1024))
}

// formatNumberWithCommas formats numbers with comma separators
func formatNumberWithCommas(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}

	// Convert to string and add commas
	str := fmt.Sprintf("%d", n)
	result := ""

	for i, char := range str {
		if i > 0 && (len(str)-i)%3 == 0 {
			result += ","
		}
		result += string(char)
	}

	return result
}

// printTopGroupsByArticles prints the top N groups by article count
func printTopGroupsByArticles(results []*processor.GroupAnalysis, topN int) {
	// Sort by cached articles descending
	sorted := make([]*processor.GroupAnalysis, len(results))
	copy(sorted, results)

	for i := 0; i < len(sorted)-1; i++ {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[i].CachedArticles < sorted[j].CachedArticles {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}

	if topN > len(sorted) {
		topN = len(sorted)
	}

	for i := 0; i < topN; i++ {
		fmt.Printf("%2d. %-50s %12s articles (%s)\n",
			i+1,
			sorted[i].GroupName,
			formatNumberWithCommas(sorted[i].CachedArticles),
			formatBytes(sorted[i].TotalBytes))
	}
}

// printTopGroupsBySize prints the top N groups by total size
func printTopGroupsBySize(results []*processor.GroupAnalysis, topN int) {
	// Sort by total bytes descending
	sorted := make([]*processor.GroupAnalysis, len(results))
	copy(sorted, results)

	for i := 0; i < len(sorted)-1; i++ {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[i].TotalBytes < sorted[j].TotalBytes {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}

	if topN > len(sorted) {
		topN = len(sorted)
	}

	for i := 0; i < topN; i++ {
		avgSize := int64(0)
		if sorted[i].CachedArticles > 0 {
			avgSize = sorted[i].TotalBytes / sorted[i].CachedArticles
		}
		fmt.Printf("%2d. %-50s %12s (%s articles, avg %s)\n",
			i+1,
			sorted[i].GroupName,
			formatBytes(sorted[i].TotalBytes),
			formatNumberWithCommas(sorted[i].CachedArticles),
			formatBytes(avgSize))
	}
}
