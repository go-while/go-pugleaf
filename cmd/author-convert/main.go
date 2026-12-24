// Command author-convert is the one pass per group database of the From search (plan
// archive-author-and-text-search): renumber the articles by date, rebuild the threads, add the
// author_key column and its index, and put the group's author bloom filter into the bloom file
// (<data>/cfg/author-bloom.bin). Without that file the web has no From search; every group
// needs its filter before the file goes live (all or nothing).
//
// Stop every writer of the data directory first (web, NNTP server, fetcher, importers): a group
// database another process has open is skipped as busy. A run can be repeated: converted groups
// only have their keys read again. The filters go to <bloom>.partial during a run; the bloom
// file itself is written only when every selected group succeeded.
//
// The renumbering makes the article numbers the history index holds for a converted group
// wrong (Xref, history locations): rebuild the history (cmd/history-rebuild) before the NNTP
// server serves these groups again. -force needs -ack-history-rebuild to say so.
package main

import (
	"bufio"
	"context"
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
)

var appVersion = "-unset-"

func main() {
	os.Exit(run())
}

// groupNames resolves -group (a name, a comma separated list, prefix* or $all) and -groups-file
// (one name per line, # comments) against the main database; unknown names are an error.
func groupNames(db *database.Database, groupArg, groupsFile string) ([]string, error) {
	var names []string
	if groupsFile != "" {
		f, err := os.Open(groupsFile)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if line := strings.TrimSpace(sc.Text()); line != "" && !strings.HasPrefix(line, "#") {
				names = append(names, line)
			}
		}
		err = sc.Err()
		f.Close()
		if err != nil {
			return nil, err
		}
	}
	if groupArg == "$all" || strings.HasSuffix(groupArg, "*") {
		all, err := db.MainDBGetAllNewsgroups()
		if err != nil {
			return nil, err
		}
		prefix := strings.TrimSuffix(groupArg, "*")
		for _, g := range all {
			if groupArg == "$all" || strings.HasPrefix(g.Name, prefix) {
				names = append(names, g.Name)
			}
		}
		return dedupe(names), nil
	}
	for _, n := range strings.Split(groupArg, ",") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	var unknown []string
	for _, n := range names {
		if _, err := db.MainDBGetNewsgroup(n); err != nil {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("unknown newsgroup(s): %s", strings.Join(unknown, ", "))
	}
	return dedupe(names), nil
}

// dedupe drops repeated names, keeping the first of each: two workers must never convert the
// same group at the same time.
func dedupe(names []string) []string {
	seen := make(map[string]bool, len(names))
	out := names[:0:0]
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// flagError checks the mode flags; "" = fine.
func flagError(dryRun, force, ackHistory bool) string {
	switch {
	case dryRun:
		return ""
	case !force:
		return "Refusing to convert without -force (it renumbers the articles of every listed group); -dry-run only counts"
	case !ackHistory:
		return "Refusing to convert without -ack-history-rebuild: the renumbering leaves the history index with wrong article numbers for these groups (Xref, history locations); run cmd/history-rebuild before the NNTP server serves them again"
	}
	return ""
}

// finishBloom writes the filters at the end of a run: to bloomPath when every selected group
// succeeded (complete) and the checkpoint <bloomPath>.partial is removed, else to the checkpoint
// only, so an incomplete set is never published.
func finishBloom(bloom *database.AuthorBloom, bloomPath string, complete bool) error {
	partial := bloomPath + ".partial"
	if !complete {
		return bloom.Save(partial)
	}
	if err := bloom.Save(bloomPath); err != nil {
		return err
	}
	if err := os.Remove(partial); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func mb(n int64) float64 { return float64(n) / (1 << 20) }

func ms(d time.Duration) int64 { return d.Milliseconds() }

func run() int {
	config.AppVersion = appVersion
	database.NO_CACHE_BOOT = true
	var (
		dataDir    = flag.String("data", "", "data directory (required; never a live one: stop every writer first)")
		groupArg   = flag.String("group", "", "newsgroup name, comma separated list, prefix* or $all")
		groupsFile = flag.String("groups-file", "", "file with one newsgroup name per line (a batch); used together with -group")
		dryRun     = flag.Bool("dry-run", false, "only count articles and distinct author keys per group and estimate the bloom size: reads the group databases, writes no group or bloom file (the main database is opened like by every tool)")
		force      = flag.Bool("force", false, "required to convert (renumbers the articles of every listed group)")
		ackHistory = flag.Bool("ack-history-rebuild", false, "required with -force: the history index must be rebuilt (cmd/history-rebuild) before the NNTP server serves the converted groups again")
		par        = flag.Int("par", 1, "groups converted at the same time")
		bloomPath  = flag.String("bloom", "", "bloom file, written only when every selected group succeeded; checkpoints go to <bloom>.partial (default <data>/cfg/"+database.AuthorBloomFileName+")")
		bitsPerKey = flag.Int("bloom-bits-per-key", database.DefaultAuthorBloomBitsPerKey, "bloom filter bits per distinct author key of a group (20 = ~0.007% false positives)")
		saveEvery  = flag.Duration("save-every", 5*time.Minute, "write the checkpoint <bloom>.partial at least this often during a run")
		pageSize   = flag.Int("sqlite-page-size", database.DefaultSQLitePageSize, "page size of the converted group databases")
	)
	flag.Parse()
	if *dataDir == "" || (*groupArg == "" && *groupsFile == "") {
		fmt.Fprintf(os.Stderr, "Usage: %s -data <dir> (-group <name|list|prefix*|$all> | -groups-file <file>) (-dry-run | -force) [options]\n", os.Args[0])
		flag.PrintDefaults()
		return 2
	}
	if msg := flagError(*dryRun, *force, *ackHistory); msg != "" {
		fmt.Fprintln(os.Stderr, msg)
		return 2
	}
	if *par < 1 || *bitsPerKey < 1 || !database.ValidSQLitePageSize(*pageSize) {
		fmt.Fprintln(os.Stderr, "-par and -bloom-bits-per-key must be at least 1, -sqlite-page-size a power of two in 4096-65536")
		return 2
	}
	if *bloomPath == "" {
		*bloomPath = database.AuthorBloomPath(*dataDir)
	}
	log.Printf("[AUTHOR-CONVERT] go-pugleaf author-convert %s, data %s, dry run %v", appVersion, *dataDir, *dryRun)
	// the renumbering sorts in SQLite temp files: keep them on the filesystem of the databases
	if !*dryRun {
		if err := database.SetSQLiteTempDir(filepath.Join(*dataDir, "db.new")); err != nil {
			log.Printf("[AUTHOR-CONVERT] %v", err)
			return 1
		}
	}

	dbConfig := database.DefaultDBConfig()
	dbConfig.DataDir = *dataDir
	dbConfig.PageSize = *pageSize
	db, err := database.OpenDatabase(dbConfig)
	if err != nil {
		log.Printf("[AUTHOR-CONVERT] open database: %v", err)
		return 1
	}
	defer closeDB(db)

	names, err := groupNames(db, *groupArg, *groupsFile)
	if err != nil {
		log.Printf("[AUTHOR-CONVERT] %v", err)
		return 1
	}
	bloom := database.NewAuthorBloom()
	partialPath := *bloomPath + ".partial"
	if !*dryRun {
		// resume from the checkpoint, else extend the published file
		for _, p := range []string{partialPath, *bloomPath} {
			b, err := database.LoadAuthorBloom(p)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				log.Printf("[AUTHOR-CONVERT] %v", err)
				return 1
			}
			bloom = b
			log.Printf("[AUTHOR-CONVERT] loaded %s: %d groups, %.1f MB", p, b.Len(), mb(b.Bytes()))
			break
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	start := time.Now()
	lastSave := start
	var (
		mu                     sync.Mutex
		done, failed           int
		articles, keys, sizeIn int64
		status                 = map[string]int{}
		failures               []string
	)
	save := func() {
		if *dryRun || !bloom.Dirty() {
			return
		}
		t := time.Now()
		if err := bloom.Save(partialPath); err != nil {
			log.Printf("[AUTHOR-CONVERT] save checkpoint: %v", err)
			return
		}
		log.Printf("[AUTHOR-CONVERT] checkpoint %s saved: %d groups, %.1f MB in %d ms", partialPath, bloom.Len(), mb(bloom.Bytes()), ms(time.Since(t)))
	}

	work := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < *par; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for name := range work {
				res, err := db.ConvertGroupForAuthorSearch(ctx, name, *dryRun)
				if err == nil && !*dryRun {
					bloom.SetGroup(name, res.HighWater, res.Keys, *bitsPerKey)
				}
				mu.Lock()
				done++
				if err != nil {
					failed++
					failures = append(failures, name)
					log.Printf("[AUTHOR-CONVERT] [%d/%d] %s: FAILED after %d ms: %v", done, len(names), name, ms(res.Total), err)
				} else {
					status[res.Status]++
					articles += res.Articles
					keys += res.DistinctKeys
					sizeIn += res.SizeBefore
					log.Printf("[AUTHOR-CONVERT] [%d/%d] %s: %s articles=%d keys=%d bloom=%dB size=%.1f->%.1fMB copy=%d idx=%d threads=%d author=%d keyread=%d swap=%d total=%d ms",
						done, len(names), name, res.Status, res.Articles, res.DistinctKeys, (res.DistinctKeys*int64(*bitsPerKey)+7)/8,
						mb(res.SizeBefore), mb(res.SizeAfter), ms(res.Copy), ms(res.Indexes), ms(res.Threads), ms(res.AuthorIndex), ms(res.KeyRead), ms(res.Swap), ms(res.Total))
				}
				if done%100 == 0 {
					el := time.Since(start)
					log.Printf("[AUTHOR-CONVERT] progress %d/%d groups (%d failed), %d articles, %.0f articles/s, %.1f MB/s, elapsed %s",
						done, len(names), failed, articles, float64(articles)/el.Seconds(), mb(sizeIn)/el.Seconds(), el.Round(time.Second))
				}
				saveNow := time.Since(lastSave) >= *saveEvery
				if saveNow {
					lastSave = time.Now()
				}
				mu.Unlock()
				if saveNow {
					save()
				}
			}
		}()
	}
feed:
	for _, name := range names {
		select {
		case work <- name:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	complete := failed == 0 && ctx.Err() == nil && done == len(names)
	saveErr := error(nil)
	if !*dryRun {
		if saveErr = finishBloom(bloom, *bloomPath, complete); saveErr != nil {
			log.Printf("[AUTHOR-CONVERT] save bloom: %v", saveErr)
		}
	}

	el := time.Since(start)
	var st []string
	for k, v := range status {
		st = append(st, fmt.Sprintf("%s=%d", k, v))
	}
	sort.Strings(st)
	log.Printf("[AUTHOR-CONVERT] done: %d/%d groups in %s (%s, failed=%d), %d articles, %d (address, group) pairs, %.1f MB of group databases, %.0f articles/s",
		done, len(names), el.Round(time.Second), strings.Join(st, " "), failed, articles, keys, mb(sizeIn), float64(articles)/el.Seconds())
	log.Printf("[AUTHOR-CONVERT] bloom estimate at %d bits per key: %.1f MB for these groups", *bitsPerKey, mb((keys*int64(*bitsPerKey)+7)/8))
	if !*dryRun && saveErr == nil {
		if complete {
			log.Printf("[AUTHOR-CONVERT] bloom file %s published: %d groups, %.1f MB", *bloomPath, bloom.Len(), mb(bloom.Bytes()))
		} else {
			log.Printf("[AUTHOR-CONVERT] not every group succeeded: filters kept in the checkpoint %s (%d groups), %s not written; run again for the failed groups", partialPath, bloom.Len(), *bloomPath)
		}
	}
	if !*dryRun && status["converted"] > 0 {
		log.Printf("[AUTHOR-CONVERT] %d groups renumbered: rebuild the history index (cmd/history-rebuild) before the NNTP server serves them again", status["converted"])
	}
	if len(failures) > 0 {
		sort.Strings(failures)
		log.Printf("[AUTHOR-CONVERT] failed groups: %s", strings.Join(failures, ","))
	}
	if !complete || saveErr != nil {
		return 1
	}
	return 0
}

// closeDB stops the background goroutines of the database and closes it.
func closeDB(db *database.Database) {
	if db.StopChan != nil {
		close(db.StopChan)
	}
	if db.WG != nil {
		waited := make(chan struct{})
		go func() {
			db.WG.Wait()
			close(waited)
		}()
		select {
		case <-waited:
		case <-time.After(60 * time.Second):
			log.Printf("[AUTHOR-CONVERT] background goroutines did not stop within 60 s")
		}
	}
	if err := db.Shutdown(); err != nil {
		log.Printf("[AUTHOR-CONVERT] database shutdown: %v", err)
	}
}
