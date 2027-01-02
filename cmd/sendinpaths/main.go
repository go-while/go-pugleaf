// Command sendinpaths previews a cumulative report from daily inpaths dumps.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/inpaths"
)

const (
	reportDay = 24 * time.Hour

	maxDumpSize        = 16 << 20
	maxDumpBytes int64 = 2 << 30
	maxDumpFiles       = 65_536
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, time.Now()))
}

func run(args []string, stdout, stderr io.Writer, now time.Time) int {
	flags := flag.NewFlagSet("sendinpaths", flag.ContinueOnError)
	flags.SetOutput(stderr)
	preview := flags.Bool("n", false, "Print the report to stdout (required)")
	data := flags.String("data", "./data", "Data root containing logs/path")
	host := flags.String("host", "", "Reporting server's Path identity (required)")
	days := flags.Int("r", 1, "Report on dumps modified in the past N days")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 || !*preview || *data == "" || strings.TrimSpace(*host) == "" {
		fmt.Fprintln(stderr, "Usage: sendinpaths -n -host <pathhost> [-data <root>] [-r <report-days>]")
		return 2
	}
	if !inpaths.ValidSite(*host) {
		fmt.Fprintln(stderr, "sendinpaths: -host must be a valid Path identity")
		return 2
	}
	if *days <= 0 || int64(*days) > int64(math.MaxInt64/reportDay) {
		fmt.Fprintln(stderr, "sendinpaths: -r must be a positive number of days within the duration range")
		return 2
	}

	haveDumps, err := previewReport(stdout, *data, *host, now.Add(-time.Duration(*days)*reportDay), now)
	if err != nil {
		fmt.Fprintln(stderr, "sendinpaths: preview report:", err)
		return 1
	}
	if !haveDumps {
		fmt.Fprintln(stderr, "sendinpaths: no inpaths dumps in the reporting window")
	}
	return 0
}

type dumpFile struct {
	name string
	info os.FileInfo
}

func previewReport(w io.Writer, data, host string, start, end time.Time) (bool, error) {
	info, err := os.Stat(data)
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("data root %q must be a directory", data)
	}
	// The writer and preview resolve the same operator-selected log
	// directory, including symlinks. Dump entries stay confined to it.
	path, err := os.OpenRoot(filepath.Join(data, "logs", "path"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer path.Close()

	files, err := findDumps(path, start, end)
	if err != nil {
		return false, err
	}
	dumps := func(yield func(inpaths.Snapshot, error) bool) {
		for _, file := range files {
			dump, err := readDump(path, file)
			if err != nil {
				yield(inpaths.Snapshot{}, fmt.Errorf("read %q: %w", file.name, err))
				return
			}
			if !yield(dump, nil) {
				return
			}
		}
	}
	return len(files) > 0, inpaths.WriteReport(w, host, end, dumps)
}

func findDumps(path *os.Root, start, end time.Time) ([]dumpFile, error) {
	dir, err := path.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var files []dumpFile
	var totalSize int64
	for {
		entries, err := dir.ReadDir(128)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "inpaths.") || !entry.Type().IsRegular() {
				continue
			}
			info, err := path.Lstat(name)
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() || info.Size() == 0 || info.ModTime().Before(start) || info.ModTime().After(end) {
				continue
			}
			if info.Size() > maxDumpSize {
				return nil, fmt.Errorf("dump %q exceeds %d bytes", name, maxDumpSize)
			}
			if len(files) == maxDumpFiles || totalSize+info.Size() > maxDumpBytes {
				return nil, fmt.Errorf("report window exceeds %d dumps or %d bytes", maxDumpFiles, maxDumpBytes)
			}
			totalSize += info.Size()
			files = append(files, dumpFile{name: name, info: info})
		}
		if err != nil {
			break
		}
	}
	slices.SortFunc(files, func(a, b dumpFile) int { return strings.Compare(a.name, b.name) })
	return files, nil
}

func readDump(path *os.Root, file dumpFile) (inpaths.Snapshot, error) {
	f, err := path.Open(file.name)
	if err != nil {
		return inpaths.Snapshot{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return inpaths.Snapshot{}, err
	}
	if !sameDump(file.info, info) {
		return inpaths.Snapshot{}, errors.New("dump changed while opening")
	}
	current, err := path.Lstat(file.name)
	if err != nil {
		return inpaths.Snapshot{}, err
	}
	if !sameDump(file.info, current) {
		return inpaths.Snapshot{}, errors.New("dump changed while opening")
	}

	r := &io.LimitedReader{R: f, N: info.Size() + 1}
	dump, err := inpaths.ReadDump(r)
	if err != nil {
		return inpaths.Snapshot{}, err
	}
	if r.N != 1 {
		return inpaths.Snapshot{}, errors.New("dump size changed or the parser did not consume the entire file")
	}
	info, err = f.Stat()
	if err != nil {
		return inpaths.Snapshot{}, err
	}
	if !sameDump(file.info, info) {
		return inpaths.Snapshot{}, errors.New("dump changed while reading")
	}
	return dump, nil
}

func sameDump(found, opened os.FileInfo) bool {
	return opened.Mode().IsRegular() && os.SameFile(found, opened) && found.Size() == opened.Size() && found.ModTime().Equal(opened.ModTime())
}
