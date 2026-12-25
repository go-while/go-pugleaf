package main

// Date start (plan fetcher-date-start-nonmonotone): -download-start-date, a group with local
// articles and no progress on this provider (its newest local article date), and the first run
// of a group with expiry_days fetch from the first article dated on or after a date. The start
// is found by listing the Dates from the group's first article upward (XHDR Date), not by a
// bisection: in archives and backfills the Dates are not in number order, and a bisection could
// start above articles on/after the date, which the progress then passed for good.

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/processor"
)

// dateStartChunk is how many article numbers findDateStart lists at most per XHDR Date call
// (each call is read to its end; the provider gets one request per 1000 numbers), and how far
// it reads on after the first start it found. A variable for tests.
var dateStartChunk int64 = 10000

// findDateStart returns the lowest article number in first..last whose Date is on or after
// target, cannot be read or is missing: no article below it is on/after target (every number
// below it was listed completely). When a chunk drops a reply line (malformed, or outside its
// request) the start is that chunk's first number, or the number of a record dropped below it
// (a record an earlier chunk's reply missed): the line may stand for any article there.
// Once a start is found the search reads dateStartChunk numbers more and takes the lowest
// start of all: a later reply may name a record that an earlier one left out. Without any
// start it returns last (everything is before target). Any XHDR failure ends the search with
// the error, so the caller writes no progress. A chunk is at most width numbers (the
// download's range size: -max-batch or a smaller -fetch-articles-per-group): a provider that
// serves only part of a wider request (and 423 to the rest when it is empty) would otherwise
// make numbers look empty that it never listed.
func findDateStart(pool *nntp.Pool, group string, target time.Time, first, last, width int64, stop <-chan struct{}) (int64, error) {
	if first < 1 {
		first = 1
	}
	chunk := dateStartChunk
	if width > 0 && width < chunk {
		chunk = width
	}
	var found, readTo int64 // the lowest start so far (0: none) and how far to read before taking it
	for from := first; from <= last; {
		if common.WantShutdown() {
			return 0, fmt.Errorf("date start '%s': shutdown", group)
		}
		to := last
		if last-from >= chunk { // from+chunk-1 < last, no overflow
			to = from + chunk - 1
		}
		lines := make(chan nntp.HeaderLine, 1000)
		errc := make(chan error, 1)
		var stats nntp.XHdrRangeStats
		go func() {
			errc <- pool.XHdrListRange(group, "Date", from, to, lines, stop, &stats)
		}()
		var hit int64 // lowest number in the chunk dated on/after target or undated; 0: none
		for h := range lines {
			if hit != 0 && h.ArticleNum >= hit {
				continue
			}
			if d := processor.ParseNNTPDate(h.Value); d.IsZero() || !d.Before(target) {
				hit = h.ArticleNum
			}
		}
		err := <-errc // XHdrListRange closed lines and returned: stats is final
		covered := to
		var limited *nntp.XHdrContinuationLimit
		if errors.As(err, &limited) {
			covered = limited.Last // complete up to there; the next chunk starts above it
		} else if err != nil {
			return 0, fmt.Errorf("date start '%s': XHDR Date %d-%d: %w", group, from, to, err)
		}
		if stats.Dropped > 0 {
			start := from
			if m := stats.OutsideMin; m > 0 && m < start {
				start = max(m, first) // a record named in a later reply: the earlier listing missed it
			}
			log.Printf("[FETCHER]: '%s': date start: XHDR Date %d-%d dropped %d reply lines, start at most %d", group, from, to, stats.Dropped, start)
			hit = start // from or below: lower than any hit of this chunk
		}
		if covered < from {
			return 0, fmt.Errorf("date start '%s': XHDR Date %d-%d covered nothing", group, from, to)
		}
		if hit > 0 && (found == 0 || hit < found) {
			if found == 0 {
				readTo = last
				if last-covered > dateStartChunk { // no overflow
					readTo = covered + dateStartChunk
				}
			}
			found = hit
		}
		if covered >= last || (found > 0 && covered >= readTo) {
			break
		}
		from = covered + 1
	}
	if found > 0 {
		return found, nil
	}
	return last, nil
}

// downloadFromDate fetches gi's first range of this run from the first article dated on or
// after startDate (less two days, as before), for the provider of proc.Pool. Progress steps as
// processor.DownloadArticlesFromDate (which it replaces): the cursor is set to start-1 (-1 for
// article 1), DownloadArticles fetches start..start+range-1, a run that did not move the cursor
// is an error, and a failed run restores a higher cursor it replaced. The range is at most
// processor.MaxBatchSize numbers, or gi.FetchStart-FetchEnd when that is smaller (the fetcher's
// -fetch-articles-per-group below -max-batch). On return gi.FetchStart-FetchEnd is the range
// it fetched (or tried). A group without articles is processor.ErrIsEmptyGroup.
func downloadFromDate(proc *processor.Processor, progressDB *database.ProgressDB, gi *nntp.GroupInfo, startDate time.Time, DLParChan chan struct{}) error {
	if gi.Last == 0 {
		return processor.ErrIsEmptyGroup
	}
	if proc.Pool == nil || proc.Pool.Backend == nil || proc.Pool.Backend.Provider == nil || proc.Pool.Backend.Provider.Name == "" {
		return fmt.Errorf("date start '%s': provider name is unknown", gi.Name)
	}
	providerName := proc.Pool.Backend.Provider.Name
	rangeSize := processor.MaxBatchSize
	if gi.FetchStart > 0 && gi.FetchEnd >= gi.FetchStart && gi.FetchEnd-gi.FetchStart+1 < rangeSize {
		rangeSize = gi.FetchEnd - gi.FetchStart + 1
	}
	start, err := findDateStart(proc.Pool, gi.Name, startDate.AddDate(0, 0, -2), gi.First, gi.Last, rangeSize, common.ShutdownChan)
	if err != nil {
		return fmt.Errorf("failed to find start article for date %s: %w", startDate.Format("2006-01-02"), err)
	}
	log.Printf("[FETCHER]: '%s': date start %s: first article on/after it (or undated): %d (group %d-%d)", gi.Name, startDate.Format("2006-01-02"), start, gi.First, gi.Last)
	current, err := progressDB.GetLastArticle(providerName, gi.Name)
	if err != nil {
		return fmt.Errorf("date start '%s': could not get current progress for %s: %w", gi.Name, providerName, err)
	}
	temp := start - 1
	if temp == 0 {
		temp = -1 // a date rescan from article 1 (0 would be "no progress")
	}
	if err := progressDB.UpdateProgress(providerName, gi.Name, temp); err != nil {
		return fmt.Errorf("date start '%s': failed to set temporary progress: %w", gi.Name, err)
	}
	end := start + rangeSize - 1
	if end > gi.Last {
		end = gi.Last
	}
	gi.FetchStart, gi.FetchEnd = start, end // the range of this run, for the caller
	if common.WantShutdown() {
		return fmt.Errorf("shutdown requested")
	}
	err = proc.DownloadArticles(gi.Name, DLParChan, progressDB, start, end, common.ShutdownChan)
	if common.WantShutdown() {
		return fmt.Errorf("shutdown requested")
	}
	if err == nil {
		// a run without error that did not move the cursor (a range that listed nothing but
		// dropped a reply line) must not leave the temporary cursor behind
		after, perr := progressDB.GetLastArticle(providerName, gi.Name)
		switch {
		case perr != nil:
			err = fmt.Errorf("range %d-%d from date %s: reading the progress afterwards: %w", start, end, startDate.Format("2006-01-02"), perr)
		case after <= temp:
			err = fmt.Errorf("range %d-%d from date %s not passed", start, end, startDate.Format("2006-01-02"))
		}
	}
	if err != nil && err != processor.ErrUpToDate {
		after, perr := progressDB.GetLastArticle(providerName, gi.Name)
		// without an earlier progress (0) the start stays: articles of the range may be stored
		// already, and the next run would then start at their date, past the ones that failed
		if perr == nil && after <= temp && current > temp && current != 0 {
			if rerr := progressDB.UpdateProgress(providerName, gi.Name, current); rerr != nil {
				log.Printf("[FETCHER]: '%s': failed to restore the progress %d: %v", gi.Name, current, rerr)
			} else {
				log.Printf("[FETCHER]: '%s': restored the progress %d after a failed date start", gi.Name, current)
			}
		}
		return fmt.Errorf("date start '%s' failed: %w", gi.Name, err)
	}
	return err
}
