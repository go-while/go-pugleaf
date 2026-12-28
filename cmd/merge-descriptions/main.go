package main

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "Usage: %s <active_files_dir>\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Example: %s active_files/isc\n", os.Args[0])
		os.Exit(1)
	}

	activeFilesDir := os.Args[1]

	descriptions, err := mergeDescriptionFiles(activeFilesDir)
	if err != nil {
		log.Fatalf("%v", err)
	}

	// Write merged descriptions to output file
	outputFile := filepath.Join(activeFilesDir, "newsgroups.descriptions")
	if err := writeDescriptions(outputFile, descriptions); err != nil {
		log.Fatalf("Error writing output file: %v", err)
	}

	log.Printf("Successfully wrote %d newsgroup descriptions to %s", len(descriptions), outputFile)
}

// The explicit latest file wins. Order update.sh's Unix timestamps and
// historical year files together, treating a year as January 1 UTC.
func mergeDescriptionFiles(activeFilesDir string) (map[string]string, error) {
	entries, err := os.ReadDir(activeFilesDir)
	if err != nil {
		return nil, fmt.Errorf("list description inputs: %w", err)
	}
	type source struct {
		name string
		date int64
	}
	var files []source
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), "newsgroups.isc.")
		if !ok {
			continue
		}
		var date int64
		if suffix == "latest" {
			date = 1<<63 - 1
		} else if year, ok := strings.CutPrefix(suffix, "year."); ok {
			y, err := strconv.Atoi(year)
			if err != nil || len(year) != 4 {
				continue
			}
			date = time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
		} else {
			stamp, err := strconv.ParseUint(suffix, 10, 63)
			if err != nil {
				continue
			}
			date = int64(stamp)
		}
		files = append(files, source{entry.Name(), date})
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].date > files[j].date })

	descriptions := make(map[string]string)
	for _, file := range files {
		initialCount := len(descriptions)
		// A scan can fail after modifying the map. Do not publish a mixture
		// of the partial input and older fallback descriptions.
		if err := readNewsgroupsFile(filepath.Join(activeFilesDir, file.name), descriptions); err != nil {
			return nil, fmt.Errorf("read %s: %w", file.name, err)
		}
		log.Printf("Read %s: added %d new descriptions (total: %d)",
			file.name, len(descriptions)-initialCount, len(descriptions))
	}
	if len(descriptions) == 0 {
		return nil, fmt.Errorf("no usable newsgroup descriptions in %s", activeFilesDir)
	}
	return descriptions, nil
}

// readNewsgroupsFile reads a newsgroups file and adds entries to the descriptions map
// Only adds entries that don't already exist in the map
func readNewsgroupsFile(filename string, descriptions map[string]string) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	lineNum := 0

	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())

		// Skip empty lines and comments
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Parse the line: newsgroup\t\tdescription
		// The format appears to use tabs as separators
		parts := strings.Split(line, "\t")
		if len(parts) < 2 {
			// Try splitting by multiple spaces as fallback
			fields := strings.Fields(line)
			if len(fields) < 2 {
				log.Printf("Warning: Skipping malformed line %d in %s: %s", lineNum, filename, line)
				continue
			}
			// First field is newsgroup, rest is description
			newsgroup := fields[0]
			description := strings.Join(fields[1:], " ")

			// Only add if not already present
			if _, exists := descriptions[newsgroup]; !exists {
				descriptions[newsgroup] = description
			}
			continue
		}

		// Standard tab-separated format
		newsgroup := strings.TrimSpace(parts[0])
		description := strings.TrimSpace(strings.Join(parts[1:], "\t"))

		// Skip empty newsgroup names
		if newsgroup == "" {
			continue
		}

		// Only add if not already present (latest file takes precedence)
		if _, exists := descriptions[newsgroup]; !exists {
			descriptions[newsgroup] = description
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error reading file: %w", err)
	}

	return nil
}

// writeDescriptions writes the merged descriptions to an output file
// The output is sorted by newsgroup name for consistency.
// Write, flush and close errors are returned, so a full disk does not leave a
// silently truncated file behind a success message.
func writeDescriptions(filename string, descriptions map[string]string) error {
	file, err := os.CreateTemp(filepath.Dir(filename), ".newsgroups.descriptions-*")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())
	mode := os.FileMode(0644)
	if info, err := os.Stat(filename); err == nil {
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(err) {
		_ = file.Close()
		return err
	}
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return err
	}

	// Sort newsgroup names for consistent output
	newsgroups := make([]string, 0, len(descriptions))
	for newsgroup := range descriptions {
		newsgroups = append(newsgroups, newsgroup)
	}
	sort.Strings(newsgroups)

	writer := bufio.NewWriter(file)

	// Write each newsgroup and description
	for _, newsgroup := range newsgroups {
		description := descriptions[newsgroup]
		// Use tab separation to match input format
		if _, err := fmt.Fprintf(writer, "%s\t%s\n", newsgroup, description); err != nil {
			_ = file.Close()
			return fmt.Errorf("write %s: %w", filename, err)
		}
	}

	if err := writer.Flush(); err != nil {
		_ = file.Close()
		return fmt.Errorf("flush %s: %w", filename, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close %s: %w", filename, err)
	}
	return os.Rename(file.Name(), filename)
}
