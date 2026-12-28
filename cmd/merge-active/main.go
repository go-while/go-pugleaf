// Tool to merge and process NNTP active files
package main

import (
	"bufio"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/preloader"
	"github.com/go-while/go-pugleaf/internal/processor"
)

// ActiveEntry represents a newsgroup entry from an active file
type ActiveEntry struct {
	GroupName  string
	HighWater  string // Keep as string to preserve original format
	LowWater   string // Keep as string to preserve original format
	Status     string
	Source     string // Which file this entry came from
	LineNumber int
}

// OverviewEntry represents a single overview line
type OverviewEntry struct {
	ArticleNumber string
	Subject       string
	From          string
	Date          string
	MessageID     string
	References    string
	Bytes         string
	Lines         string
	GroupName     string // Added for tracking which group this came from
}

// ActiveMap holds all newsgroup entries by name
type ActiveMap map[string]*ActiveEntry

// OverviewMap holds overview entries by message ID, allowing multiple entries per message ID
type OverviewMap map[string][]*OverviewEntry

var appVersion = "-unset-"

func main() {
	config.AppVersion = appVersion

	// Disable strict group validation to allow legitimate groups with + and _ characters
	common.UseStrictGroupValidation = false

	// Command line flags
	var filterMalformed bool
	var processOverview bool
	var activeDir, primaryFile, overviewDir, overviewActive string
	flag.BoolVar(&filterMalformed, "filter", false, "Filter out malformed group names and write to active.file.new")
	flag.BoolVar(&processOverview, "overview", false, "Process overview files for groups with <100 messages from -overview-active (needs -overview-dir)")
	flag.StringVar(&activeDir, "dir", "active_files", "Directory with the active files to merge (output: <dir>/"+mergedActiveName+")")
	flag.StringVar(&primaryFile, "primary", "active.isc", "Primary active file name inside -dir; its entries win")
	flag.StringVar(&overviewDir, "overview-dir", "", "Directory with <sha256(group)>.overview files (required with -overview)")
	flag.StringVar(&overviewActive, "overview-active", "", "Active file for -overview (default: <dir>/local-mode.active)")
	flag.Parse()

	// Handle filter mode
	if filterMalformed {
		if flag.NArg() < 1 {
			log.Fatalf("Filter mode requires an input file. Usage: %s -filter <input_file>", os.Args[0])
		}
		inputFile := flag.Arg(0)
		if err := filterAndWriteCleanFile(inputFile); err != nil {
			log.Fatalf("Failed to filter file: %v", err)
		}
		return
	}

	// Handle overview processing mode
	if processOverview {
		if overviewActive == "" {
			overviewActive = filepath.Join(activeDir, "local-mode.active")
		}
		if overviewDir == "" {
			log.Fatalf("-overview requires -overview-dir <directory with .overview files>")
		}
		if err := processOverviewFiles(overviewActive, overviewDir); err != nil {
			log.Fatalf("Failed to process overview files: %v", err)
		}
		return
	}

	// Check if the active files directory exists
	if _, err := os.Stat(activeDir); os.IsNotExist(err) {
		log.Fatalf("Active files directory not found: %s", activeDir)
	}

	primaryPath := filepath.Join(activeDir, primaryFile)

	// Load primary active.isc file
	fmt.Printf("Loading primary active file: %s\n", primaryPath)
	primaryMap, err := loadActiveFile(primaryPath)
	if err != nil {
		log.Fatalf("Failed to load primary active file: %v", err)
	}
	fmt.Printf("Loaded %d newsgroups from primary file\n", len(primaryMap))

	// Find all other *.active and active.* files (not the primary, not our own output)
	activeFiles, err := collectActiveFiles(activeDir, primaryFile)
	if err != nil {
		log.Fatalf("%v", err)
	}

	fmt.Printf("Found %d additional active files to process\n", len(activeFiles))

	addedCount := 0
	processedFiles := 0
	failedFiles := 0

	// Process each additional active file
	for _, filePath := range activeFiles {
		fileName := filepath.Base(filePath)

		// Skip the primary file if it appears in the glob
		if fileName == primaryFile {
			continue
		}

		fmt.Printf("Processing: %s\n", fileName)

		fileMap, err := loadActiveFile(filePath)
		if err != nil {
			log.Printf("Warning: Failed to load %s: %v", fileName, err)
			failedFiles++
			continue
		}

		processedFiles++
		fileAddedCount := 0

		// Check each entry in this file
		for groupName, entry := range fileMap {
			if _, exists := primaryMap[groupName]; !exists {
				// This group is not in primary map, add it
				primaryMap[groupName] = entry
				fileAddedCount++
				addedCount++
			}
		}

		fmt.Printf("  Added %d new newsgroups from %s (file had %d total)\n",
			fileAddedCount, fileName, len(fileMap))
	}

	// Write merged active file
	outputPath := filepath.Join(activeDir, mergedActiveName)
	fmt.Printf("Writing merged active file to: %s\n", outputPath)

	if err := writeMergedActiveFile(outputPath, primaryMap); err != nil {
		log.Fatalf("Failed to write merged file: %v", err)
	}

	if failedFiles > 0 {
		log.Fatalf("Merge incomplete: %d file(s) could not be read (see the warnings above), their groups are missing in %s", failedFiles, outputPath)
	}

	fmt.Printf("=== MERGE COMPLETE ===\n")
	fmt.Printf("Primary file: %s (%d groups)\n", primaryFile, len(primaryMap)-addedCount)
	fmt.Printf("Processed files: %d\n", processedFiles)
	fmt.Printf("Added newsgroups: %d\n", addedCount)
	fmt.Printf("Total newsgroups: %d\n", len(primaryMap))
	fmt.Printf("Output written to: %s\n", outputPath)
	fmt.Println("Done.")
}

func writeMergedActiveFile(outputPath string, primaryMap ActiveMap) error {
	if err := writeActiveMap(outputPath, primaryMap, "merged active file"); err != nil {
		return err
	}
	fmt.Printf("Merged active file written successfully: %s\n", outputPath)
	return nil
}

// writeActiveMap writes the entries sorted by group name in active file format
// (<group> <high> <low> <status>) and reports write, flush and close errors.
func writeActiveMap(outputPath string, activeMap ActiveMap, what string) error {
	file, err := os.Create(outputPath)
	if err != nil {
		return fmt.Errorf("failed to create %s: %w", what, err)
	}

	names := make([]string, 0, len(activeMap))
	for name := range activeMap {
		names = append(names, name)
	}
	sort.Strings(names)

	writer := bufio.NewWriter(file)
	for _, name := range names {
		entry := activeMap[name]
		line := fmt.Sprintf("%s %s %s %s\n", entry.GroupName, entry.HighWater, entry.LowWater, entry.Status)
		if _, err := writer.WriteString(line); err != nil {
			_ = file.Close()
			return fmt.Errorf("failed to write line for group '%s': %w", entry.GroupName, err)
		}
	}

	if err := writer.Flush(); err != nil {
		_ = file.Close()
		return fmt.Errorf("failed to flush %s: %w", what, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("failed to close %s: %w", what, err)
	}
	return nil
}

// ReadDir treats the directory literally and returns entries in name order.
// Exclude the primary, the last merge and -filter output sets.
func collectActiveFiles(activeDir, primaryFile string) ([]string, error) {
	entries, err := os.ReadDir(activeDir)
	if err != nil {
		return nil, fmt.Errorf("list active files: %w", err)
	}
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		names[entry.Name()] = true
	}
	var out []string
	for _, entry := range entries {
		name := entry.Name()
		if name == primaryFile || name == mergedActiveName {
			continue
		}
		if !strings.HasSuffix(name, ".active") && !strings.HasPrefix(name, "active.") {
			continue
		}
		if isFilterOutput(name, names) {
			continue
		}
		out = append(out, filepath.Join(activeDir, name))
	}
	return out, nil
}

func isFilterOutput(name string, names map[string]bool) bool {
	for _, suffix := range []string{".new", ".filtered", ".filtered.moreThan1000"} {
		if input, ok := strings.CutSuffix(name, suffix); ok {
			// A lone active.*.new can be an ordinary input. After the
			// clean file is promoted, the two reports still form a pair.
			return names[input+".filtered"] &&
				(names[input+".new"] || names[input+".filtered.moreThan1000"])
		}
	}
	return false
}

// mergedActiveName is the output file of the default (merge) mode.
const mergedActiveName = "active.merged"

// loadActiveFile loads an NNTP active file into a map
// File format: <groupname> <highwater> <lowwater> <status>
func loadActiveFile(filePath string) (ActiveMap, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open active file: %w", err)
	}
	defer file.Close()

	activeMap := make(ActiveMap)
	scanner := bufio.NewScanner(file)
	lineNum := 0

	fmt.Printf("Loading active file: %s...\n", filePath)

	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())

		// Skip empty lines
		if line == "" {
			continue
		}

		// Parse the line
		entry, err := parseActiveLine(line, lineNum, filePath)
		if err != nil {
			log.Printf("Warning: %v", err)
			continue
		}

		// Check for duplicates
		if existing, exists := activeMap[entry.GroupName]; exists {
			log.Printf("Warning: Duplicate group '%s' found at line %d (previous at line %d)",
				entry.GroupName, lineNum, existing.LineNumber)
			// Keep the later entry
		}

		activeMap[entry.GroupName] = entry

		// Progress logging every 10000 lines
		if lineNum%10000 == 0 {
			fmt.Printf("Processed %d lines, loaded %d unique groups...\n", lineNum, len(activeMap))
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading file: %w", err)
	}

	fmt.Printf("Finished loading: processed %d lines, loaded %d unique newsgroups\n", lineNum, len(activeMap))
	return activeMap, nil
}

// parseActiveLine parses a single line from an active file
func parseActiveLine(line string, lineNum int, source string) (*ActiveEntry, error) {
	// Split by whitespace - format: groupname highwater lowwater status
	parts := strings.Fields(line)
	if len(parts) < 4 {
		return nil, fmt.Errorf("invalid active line format at line %d: %s", lineNum, line)
	}

	groupName := strings.TrimSpace(parts[0])
	highWater := strings.TrimSpace(parts[1])
	lowWater := strings.TrimSpace(parts[2])
	status := strings.TrimSpace(parts[3])

	// Validate group name
	if groupName == "" {
		return nil, fmt.Errorf("empty group name at line %d", lineNum)
	}

	// Validate status (y, n, m, j, x or an alias =group, as the import accepts)
	if !preloader.ValidActiveStatus(status) {
		return nil, fmt.Errorf("invalid status '%s' at line %d (should be y, n, m, j, x or =group)", status, lineNum)
	}

	return &ActiveEntry{
		GroupName:  groupName,
		HighWater:  highWater,
		LowWater:   lowWater,
		Status:     status,
		LineNumber: lineNum,
		Source:     source,
	}, nil
}

// filterAndWriteCleanFile filters out malformed group names and writes a clean active file
// filterAndWriteCleanFile filters malformed group names from a single input file
func filterAndWriteCleanFile(inputFile string) error {
	fmt.Printf("=== FILTERING MALFORMED GROUP NAMES ===\n")
	fmt.Printf("Input file: %s\n", inputFile)

	// Load the input file
	activeMap, err := loadActiveFile(inputFile)
	if err != nil {
		return fmt.Errorf("failed to load input file: %w", err)
	}

	fmt.Printf("Starting with %d newsgroups\n", len(activeMap))

	validGroups := make(ActiveMap)
	invalidGroups := make(ActiveMap)
	invalidCount := 0

	// Filter groups using IsValidGroupName
	for groupName, entry := range activeMap {
		if processor.IsValidGroupName(groupName) {
			validGroups[groupName] = entry
		} else {
			fmt.Printf("Filtered out malformed group name: '%s' (from %s:%d)\n",
				groupName, entry.Source, entry.LineNumber)
			invalidGroups[groupName] = entry
			invalidCount++
		}
	}

	fmt.Printf("Filtered out %d malformed group names\n", invalidCount)

	// Create output file names
	outputPath := inputFile + ".new"
	filteredPath := inputFile + ".filtered"
	fmt.Printf("Writing %d valid groups to: %s\n", len(validGroups), outputPath)
	fmt.Printf("Writing %d filtered groups to: %s\n", len(invalidGroups), filteredPath)

	// Write the clean active file
	if err := writeCleanActiveFile(outputPath, validGroups); err != nil {
		return fmt.Errorf("failed to write clean active file: %w", err)
	}

	// Refresh empty results too, otherwise a later run leaves stale groups.
	if err := writeFilteredGroupsFile(filteredPath, invalidGroups); err != nil {
		return fmt.Errorf("failed to write filtered groups file: %w", err)
	}
	large := printGroupStatistics(validGroups, false)
	if err := writeFilteredGroupsFile(filteredPath+".moreThan1000", large); err != nil {
		return fmt.Errorf("failed to write moreThan1000 groups file: %w", err)
	}
	if len(invalidGroups) > 0 {
		printGroupStatistics(invalidGroups, true)
	}

	fmt.Printf("=== FILTERING COMPLETE ===\n")
	fmt.Printf("Original groups: %d\n", len(activeMap))
	fmt.Printf("Valid groups: %d\n", len(validGroups))
	fmt.Printf("Filtered out: %d\n", invalidCount)
	fmt.Printf("Clean file written to: %s\n", outputPath)
	if len(invalidGroups) > 0 {
		fmt.Printf("Filtered groups written to: %s\n", filteredPath)
	}
	fmt.Println("Done.")

	return nil
}

// writeCleanActiveFile writes the filtered active file in standard format
func writeCleanActiveFile(outputPath string, activeMap ActiveMap) error {
	if err := writeActiveMap(outputPath, activeMap, "clean active file"); err != nil {
		return err
	}

	fmt.Printf("Clean active file written successfully: %s\n", outputPath)
	return nil
}

// writeFilteredGroupsFile writes the filtered (invalid) groups to a file for reference
func writeFilteredGroupsFile(outputPath string, invalidGroups ActiveMap) error {
	if err := writeActiveMap(outputPath, invalidGroups, "filtered groups file"); err != nil {
		return err
	}

	fmt.Printf("Filtered groups file written successfully: %s\n", outputPath)
	return nil
}

// printGroupStatistics reports disjoint ranges and returns the large valid
// groups for the current run's .moreThan1000 file.
func printGroupStatistics(groups ActiveMap, filtered bool) ActiveMap {
	var large ActiveMap
	label := "Groups"
	if filtered {
		fmt.Println("\n=== FILTERED GROUPS STATISTICS ===")
		label = "Filtered groups"
	} else {
		fmt.Println("=== GROUP STATISTICS ===")
		large = make(ActiveMap)
	}
	var counts, messages [4]int64
	var total int64
	var parseErrors int
	for _, entry := range groups {
		high, err1 := strconv.ParseInt(entry.HighWater, 10, 64)
		low, err2 := strconv.ParseInt(entry.LowWater, 10, 64)
		if err1 != nil || err2 != nil {
			parseErrors++
			continue
		}
		n := max(high-low+1, 0)
		bucket := 0
		switch {
		case n >= 1000:
			bucket = 3
			if !filtered {
				large[entry.GroupName] = entry
			}
		case n >= 100:
			bucket = 2
		case n >= 10:
			bucket = 1
		}
		counts[bucket]++
		messages[bucket] += n
		total += n
	}
	fmt.Printf("Total %s analyzed: %d\n", strings.ToLower(label), len(groups))
	fmt.Printf("Total estimated messages: %d\n", total)
	if parseErrors > 0 {
		fmt.Printf("Parse errors (skipped): %d\n", parseErrors)
	}
	for i, span := range []string{"<10", "10-99", "100-999", ">=1000"} {
		fmt.Printf("%s with %s messages: %d (%.1f%%) - %d messages (%.1f%%)\n",
			label, span, counts[i], percentage(counts[i], int64(len(groups))),
			messages[i], percentage(messages[i], total))
	}
	return large
}

func percentage(count, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(count) / float64(total) * 100
}

// processOverviewFiles processes overview files for groups with <100 messages.
// A group without an overview file is skipped and counted, not fatal.
func processOverviewFiles(activeFile, overviewDir string) error {
	fmt.Printf("=== PROCESSING OVERVIEW FILES ===\n")

	fmt.Printf("Loading active file: %s\n", activeFile)

	activeMap, err := loadActiveFile(activeFile)
	if err != nil {
		return fmt.Errorf("failed to load active file: %w", err)
	}

	fmt.Printf("Loaded %d newsgroups from active file\n", len(activeMap))

	// Filter groups with <100 messages
	smallGroups := make(ActiveMap)
	for groupName, entry := range activeMap {
		highWater, err1 := strconv.ParseInt(entry.HighWater, 10, 64)
		lowWater, err2 := strconv.ParseInt(entry.LowWater, 10, 64)

		if err1 != nil || err2 != nil {
			continue // Skip groups with parse errors
		}

		messageCount := highWater - lowWater + 1
		if messageCount < 100 {
			smallGroups[groupName] = entry
		}
	}

	fmt.Printf("Found %d groups with <100 messages\n", len(smallGroups))

	// Process overview files
	info, err := os.Stat(overviewDir)
	if err != nil {
		return fmt.Errorf("stat overview directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("not an overview directory: %s", overviewDir)
	}

	overviewMap := make(OverviewMap)
	processedGroups := 0
	missingFiles := 0
	totalOverviewEntries := 0

	for groupName := range smallGroups {
		overviewFile := overviewFilePath(overviewDir, groupName)

		entries, err := loadOverviewFile(overviewFile, groupName)
		if errors.Is(err, os.ErrNotExist) {
			missingFiles++
			continue
		}
		if err != nil {
			return fmt.Errorf("load overview for %s: %w", groupName, err)
		}

		// Add entries to overview map
		for _, entry := range entries {
			overviewMap[entry.MessageID] = append(overviewMap[entry.MessageID], entry)
		}

		processedGroups++
		totalOverviewEntries += len(entries)

		if processedGroups%100 == 0 {
			fmt.Printf("Processed %d groups, loaded %d overview entries...\n", processedGroups, totalOverviewEntries)
		}
	}

	fmt.Printf("=== OVERVIEW PROCESSING COMPLETE ===\n")
	fmt.Printf("Groups with <100 messages: %d\n", len(smallGroups))
	fmt.Printf("Overview files processed: %d\n", processedGroups)
	fmt.Printf("Overview files missing (skipped): %d\n", missingFiles)
	fmt.Printf("Total overview entries loaded: %d\n", totalOverviewEntries)
	fmt.Printf("Unique message IDs: %d\n", len(overviewMap))

	// Analyze for duplicates
	analyzeDuplicates(overviewMap)

	return nil
}

// overviewFilePath returns <overviewDir>/<sha256(groupName) hex>.overview.
func overviewFilePath(overviewDir, groupName string) string {
	hash := sha256.Sum256([]byte(groupName))
	return filepath.Join(overviewDir, fmt.Sprintf("%x", hash)+".overview")
}

// loadOverviewFile loads an overview file and parses the entries
func loadOverviewFile(filePath, groupName string) ([]*OverviewEntry, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to open overview file: %w", err)
	}
	defer file.Close()

	var entries []*OverviewEntry
	scanner := bufio.NewScanner(file)

	// Increase buffer size to handle very long lines
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024) // 1MB max token size

	lineNum := 0

	for scanner.Scan() {
		lineNum++
		line := scanner.Text()

		// Skip the first line (header)
		if lineNum == 1 {
			continue
		}

		// Stop if we hit NULL bytes (footer section)
		if strings.Contains(line, "\x00") {
			break
		}

		line = strings.TrimSpace(line)

		// Skip empty lines
		if line == "" {
			continue
		}

		entry, err := parseOverviewLine(line, groupName, lineNum)
		if err != nil {
			continue // Skip malformed lines
		}

		entries = append(entries, entry)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading overview file: %w", err)
	}

	return entries, nil
}

// parseOverviewLine parses a single overview line
// Format: article_number<TAB>subject<TAB>from<TAB>date<TAB>message-id<TAB>references<TAB>bytes<TAB>lines
func parseOverviewLine(line, groupName string, lineNum int) (*OverviewEntry, error) {
	parts := strings.Split(line, "\t")
	if len(parts) < 8 {
		return nil, fmt.Errorf("invalid overview line format at line %d: expected 8 fields, got %d", lineNum, len(parts))
	}

	return &OverviewEntry{
		ArticleNumber: strings.TrimSpace(parts[0]),
		Subject:       strings.TrimSpace(parts[1]),
		From:          strings.TrimSpace(parts[2]),
		Date:          strings.TrimSpace(parts[3]),
		MessageID:     strings.TrimSpace(parts[4]),
		References:    strings.TrimSpace(parts[5]),
		Bytes:         strings.TrimSpace(parts[6]),
		Lines:         strings.TrimSpace(parts[7]),
		GroupName:     groupName,
	}, nil
}

// analyzeDuplicates analyzes the overview map for duplicate message IDs across groups
func analyzeDuplicates(overviewMap OverviewMap) {
	fmt.Printf("\n=== DUPLICATE ANALYSIS ===\n")

	// Count message IDs that appear in multiple groups
	messageIDGroups := make(map[string][]string)

	for messageID, entries := range overviewMap {
		for _, entry := range entries {
			messageIDGroups[messageID] = append(messageIDGroups[messageID], entry.GroupName)
		}
	}

	duplicateCount := 0
	crossPostCount := 0
	totalEntries := 0

	// Count total entries
	for _, entries := range overviewMap {
		totalEntries += len(entries)
	}

	for messageID, groups := range messageIDGroups {
		if len(groups) > 1 {
			duplicateCount++
			// Remove duplicates from groups slice
			uniqueGroups := make(map[string]bool)
			for _, group := range groups {
				uniqueGroups[group] = true
			}
			if len(uniqueGroups) > 1 {
				crossPostCount++
				if crossPostCount <= 10 { // Show first 10 examples
					fmt.Printf("Cross-posted message: %s in groups: %v\n", messageID, keys(uniqueGroups))
				}
			}
		}
	}

	fmt.Printf("Total overview entries loaded: %d\n", totalEntries)
	fmt.Printf("Total unique message IDs: %d\n", len(messageIDGroups))
	fmt.Printf("Duplicate message IDs: %d\n", duplicateCount)
	fmt.Printf("Cross-posted messages: %d\n", crossPostCount)

	if crossPostCount > 10 {
		fmt.Printf("... and %d more cross-posted messages\n", crossPostCount-10)
	}
}

// keys returns the keys of a map as a slice
func keys(m map[string]bool) []string {
	var result []string
	for k := range m {
		result = append(result, k)
	}
	return result
}

/*
// printStats prints statistics about the loaded active map
func printStats(activeMap ActiveMap) {
	if len(activeMap) == 0 {
		log.Println("No newsgroups loaded")
		return
	}

	statusCounts := make(map[string]int)
	totalArticles := 0
	maxArticles := 0
	var largestGroup string

	for _, entry := range activeMap {
		statusCounts[entry.Status]++
	}

	log.Printf("=== Active File Statistics ===")
	log.Printf("Total newsgroups: %d", len(activeMap))
	log.Printf("Total estimated articles: %d", totalArticles)
	if largestGroup != "" {
		log.Printf("Largest group: %s (%d articles)", largestGroup, maxArticles)
	}

	log.Printf("Status distribution:")
	for status, count := range statusCounts {
		percentage := float64(count) / float64(len(activeMap)) * 100
		statusDesc := getStatusDescription(status)
		log.Printf("  %s (%s): %d groups (%.1f%%)", status, statusDesc, count, percentage)
	}
}

// getStatusDescription returns a human-readable description of the status code
func getStatusDescription(status string) string {
	switch status {
	case "y":
		return "posting allowed"
	case "n":
		return "no posting allowed"
	case "m":
		return "moderated"
	case "j":
		return "articles filed in junk group"
	case "x":
		return "articles not filed"
	case "=":
		return "aliased group"
	default:
		return "unknown status"
	}
}
*/
