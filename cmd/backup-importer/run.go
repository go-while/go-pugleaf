package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/processor"
)

// errStopped: the run was stopped by a signal while it waited.
var errStopped = errors.New("stopped by shutdown signal")

// progressEvery is after how many pages of a group a progress line is logged.
const progressEvery = 50

// maxLoggedIDs is how many message-ids a "not stored" line names at most.
const maxLoggedIDs = 5

// groupResult is the outcome of one backup group.
type groupResult struct {
	Group     string
	InMain    bool // the installed main database has the group (after -create-missing-groups: created)
	Created   bool // created by -create-missing-groups
	Creatable bool // check: not in the installed main database, with articles -create-missing-groups would store
	HasDB     bool // check: the installed group database exists
	Skipped   bool // not in the installed main database and not created
	Rows      int  // rows read from the backup's articles table
	NoArticle int  // rows without an article (overview data only, or no message-id)
	Present   int  // articles the installed group already stores
	Missing   int  // articles the installed group does not store (import: those handled)
	Stored    int  // import: handed to the batch writer and found stored after the commit
	Rejected  int  // refused by the article build or the processor's article checks (check: of the missing, would be)
	NotStored int  // import: handed over (or failed to be) but not stored
	Stopped   bool
	Err       error
	Took      time.Duration
}

// runSummary adds up the group results of a run.
type runSummary struct {
	Groups    int // groups selected
	Done      int // groups finished
	Skipped   int // groups not in the installed main database (not created)
	Created   int
	Creatable int // check: groups -create-missing-groups would create
	Failed    int // groups that ended with an error
	Unmapped  int // backup group databases without a known name
	Rows      int
	NoArticle int
	Present   int
	Missing   int
	Stored    int
	Rejected  int
	NotStored int
	Stopped   bool
	Fatal     bool // the run could not start or shut down cleanly
	Results   []groupResult
}

// add counts r into the summary.
func (s *runSummary) add(r groupResult) {
	s.Results = append(s.Results, r)
	s.Rows += r.Rows
	s.NoArticle += r.NoArticle
	s.Present += r.Present
	s.Missing += r.Missing
	s.Stored += r.Stored
	s.Rejected += r.Rejected
	s.NotStored += r.NotStored
	switch {
	case r.Err != nil:
		s.Failed++
	case r.Skipped:
		s.Skipped++
	case !r.Stopped:
		s.Done++
	}
	if r.Created {
		s.Created++
	}
	if r.Creatable {
		s.Creatable++
	}
	if r.Stopped {
		s.Stopped = true
	}
}

// exitCode is the process exit code of the run: 130 when stopped by a signal, 1 when the run
// could not start, a group failed or an article handed over was not stored, else 0. Refused
// articles (rejected) are counted, not errors.
func (s *runSummary) exitCode() int {
	switch {
	case s.Stopped:
		return 130
	case s.Fatal || s.Failed > 0 || s.NotStored > 0:
		return 1
	}
	return 0
}

// logTotals logs the totals of the run.
func logTotals(s *runSummary, check bool) {
	if check {
		log.Printf("[BACKUP-IMPORT] check totals: groups=%d not-in-main-db=%d (would-create=%d) failed=%d unmapped-files=%d rows=%d overview-only=%d present=%d missing=%d (refused=%d importable=%d) stopped=%t",
			s.Groups, s.Skipped, s.Creatable, s.Failed, s.Unmapped, s.Rows, s.NoArticle, s.Present, s.Missing, s.Rejected, s.Missing-s.Rejected, s.Stopped)
		return
	}
	log.Printf("[BACKUP-IMPORT] import totals: groups=%d done=%d skipped-not-in-main-db=%d created=%d failed=%d unmapped-files=%d rows=%d overview-only=%d present=%d missing=%d stored=%d rejected=%d not-stored=%d stopped=%t",
		s.Groups, s.Done, s.Skipped, s.Created, s.Failed, s.Unmapped, s.Rows, s.NoArticle, s.Present, s.Missing, s.Stored, s.Rejected, s.NotStored, s.Stopped)
}

// stopped reports whether stop is closed.
func stopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// runGroups runs fn for every group, parallel at a time, and adds the results to sum in group
// order. After stop no further group is started.
func runGroups(groups []backupGroup, parallel int, stop <-chan struct{}, sum *runSummary, fn func(backupGroup) groupResult) {
	sum.Groups = len(groups)
	results := make([]*groupResult, len(groups))
	next := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < parallel; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				r := fn(groups[i])
				results[i] = &r
			}
		}()
	}
	for i := range groups {
		if stopped(stop) {
			break
		}
		select {
		case next <- i:
		case <-stop:
		}
	}
	close(next)
	wg.Wait()
	for _, r := range results {
		if r == nil {
			// never started: the run was stopped
			sum.Stopped = true
			continue
		}
		sum.add(*r)
	}
}

// yesNo formats a bool for the log lines.
func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// fileExists reports whether path exists.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// openInstalledRO opens a database of the installed data directory read-only: plainly
// ("mode=ro") when a -wal is beside it (a process has it open in WAL mode: an immutable read
// could miss its log or see a page change), else "mode=ro&immutable=1", so that the check
// creates no -shm/-wal file next to it either.
func openInstalledRO(path string) (*sql.DB, error) {
	dsn, err := readOnlyDSN(path, !fileExists(path+"-wal"))
	if err != nil {
		return nil, err
	}
	return openSQLite(dsn)
}

// installedMaxCrossPosts reads the MaxCrossPosts setting of the installed main database
// (read-only), the default when it is not set or invalid (as database.MaxCrossPosts).
func installedMaxCrossPosts(dataDir string) (int, error) {
	db, err := openInstalledRO(filepath.Join(dataDir, "cfg", "pugleaf.sq3"))
	if err != nil {
		return 0, err
	}
	var v string
	err = database.RetryableQueryRowScan(db, "SELECT value FROM config WHERE key = ?", []interface{}{config.CFG_KEY_MAXCROSSPOSTS}, &v)
	if cerr := db.Close(); cerr != nil && err == nil {
		err = cerr
	}
	if errors.Is(err, sql.ErrNoRows) {
		return config.DefaultMaxCrossPosts, nil
	}
	if err != nil {
		return 0, err
	}
	n, perr := strconv.Atoi(strings.TrimSpace(v))
	if perr != nil || n < 1 || n > config.MaxCrossPostsLimit {
		return config.DefaultMaxCrossPosts, nil
	}
	return n, nil
}

// installedGroups returns the names in the installed main database (read-only).
func installedGroups(dataDir string) (map[string]bool, error) {
	path := filepath.Join(dataDir, "cfg", "pugleaf.sq3")
	if !fileExists(path) {
		return nil, fmt.Errorf("installed main database %s does not exist", path)
	}
	db, err := openInstalledRO(path)
	if err != nil {
		return nil, fmt.Errorf("installed main database: %w", err)
	}
	names := make(map[string]bool)
	err = func() error {
		rows, err := database.RetryableQuery(db, "SELECT name FROM newsgroups")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			names[name] = true
		}
		return rows.Err()
	}()
	if cerr := db.Close(); cerr != nil {
		err = errors.Join(err, cerr)
	}
	if err != nil {
		return nil, fmt.Errorf("installed main database: newsgroups: %w", err)
	}
	return names, nil
}

// runCheck reports, per group, the articles of the backup the installed data directory is
// missing. Every database is opened read-only and no data is written (SQLite may create the
// -shm file of an installed group database with a -wal next to it, openInstalledRO).
func runCheck(groups []backupGroup, opts *options, stop <-chan struct{}) *runSummary {
	sum := &runSummary{}
	inMain, err := installedGroups(opts.dataDir)
	if err != nil {
		log.Printf("[BACKUP-IMPORT] %v", err)
		sum.Fatal = true
		sum.Groups = len(groups)
		return sum
	}
	if v, err := installedMaxCrossPosts(opts.dataDir); err != nil {
		log.Printf("[BACKUP-IMPORT] note: the installed MaxCrossPosts setting could not be read (%v): refused counts use the default %d", err, config.DefaultMaxCrossPosts)
	} else if v != config.DefaultMaxCrossPosts {
		log.Printf("[BACKUP-IMPORT] note: the installed MaxCrossPosts setting is %d: refused counts use the default %d, the import the setting", v, config.DefaultMaxCrossPosts)
	}
	checker := &processor.Processor{} // no database, no history: only CheckBulkArticle is used
	runGroups(groups, opts.parallel, stop, sum, func(g backupGroup) groupResult {
		r := checkGroup(g, opts, inMain[g.Name], checker, stop)
		if r.Err != nil {
			log.Printf("[BACKUP-IMPORT] check '%s' failed: %v", g.Name, r.Err)
		}
		r.Skipped = r.Err == nil && !r.InMain
		// the import creates a missing group only for its first article that passes the
		// checks (-create-missing-groups), so a group with nothing importable is never created
		r.Creatable = r.Skipped && r.Missing > r.Rejected
		created := ""
		if r.Skipped {
			created = " would-create=" + yesNo(r.Creatable)
		}
		log.Printf("[BACKUP-IMPORT] check '%s': rows=%d overview-only=%d present=%d missing=%d (refused=%d importable=%d) main-db=%s%s group-db=%s%s",
			g.Name, r.Rows, r.NoArticle, r.Present, r.Missing, r.Rejected, r.Missing-r.Rejected, yesNo(r.InMain), created, yesNo(r.HasDB), stoppedNote(r.Stopped))
		return r
	})
	return sum
}

// stoppedNote is the suffix of a group line that ended early.
func stoppedNote(s bool) string {
	if s {
		return " (stopped, counts incomplete)"
	}
	return ""
}

// checkGroup counts the backup articles of g and how many of them the installed group stores
// (all missing when its database does not exist), and of the missing ones how many the import
// would refuse: the article build fails or the processor's article-only checks refuse it
// (checker.CheckBulkArticle, with the default crosspost limit). Only the missing rows are read
// with their data.
func checkGroup(g backupGroup, opts *options, inMain bool, checker *processor.Processor, stop <-chan struct{}) (r groupResult) {
	r = groupResult{Group: g.Name, InMain: inMain}
	bdb, closeBackup, err := openBackupDB(g.File, opts.tmpDir)
	if err != nil {
		r.Err = fmt.Errorf("backup database %s: %w", g.File, err)
		return r
	}
	defer func() {
		if cerr := closeBackup(); cerr != nil && r.Err == nil {
			r.Err = fmt.Errorf("close backup database: %w", cerr)
		}
	}()
	var installed *database.GroupDB
	if file := database.GroupDBFile(opts.dataDir, g.Name); fileExists(file) {
		idb, err := openInstalledRO(file)
		if err != nil {
			r.Err = fmt.Errorf("installed group database %s: %w", file, err)
			return r
		}
		defer func() {
			if cerr := idb.Close(); cerr != nil && r.Err == nil {
				r.Err = fmt.Errorf("close installed group database: %w", cerr)
			}
		}()
		installed = &database.GroupDB{Newsgroup: g.Name, DB: idb}
		r.HasDB = true
	}
	var after int64
	for pages := 1; ; pages++ {
		if stopped(stop) {
			r.Stopped = true
			return r
		}
		page, err := readBackupPage(bdb, after, opts.maxBatch, false)
		if err != nil {
			r.Err = fmt.Errorf("read backup articles after %d: %w", after, err)
			return r
		}
		if len(page) == 0 {
			return r
		}
		after = page[len(page)-1].Num
		ids := make([]string, 0, len(page))
		for _, row := range page {
			r.Rows++
			if !row.Article {
				r.NoArticle++
				continue
			}
			ids = append(ids, row.MsgID)
		}
		present := map[string]bool{}
		if installed != nil && len(ids) > 0 {
			if present, err = installed.LookupMsgIdsInArticlesDB(ids); err != nil {
				r.Err = err
				return r
			}
		}
		r.Present += len(present)
		var missing []int64
		for _, row := range page {
			if row.Article && !present[row.MsgID] {
				missing = append(missing, row.Num)
			}
		}
		r.Missing += len(missing)
		rows, err := readBackupRows(bdb, missing)
		if err != nil {
			r.Err = fmt.Errorf("read backup articles: %w", err)
			return r
		}
		for _, row := range rows {
			if art, err := buildArticle(row); err != nil || checker.CheckBulkArticle(art) != nil {
				r.Rejected++
			}
		}
		if pages%progressEvery == 0 {
			log.Printf("[BACKUP-IMPORT] check '%s': %d rows so far, %d missing", g.Name, r.Rows, r.Missing)
		}
	}
}

// importer is the state of an import run shared by its group workers.
type importer struct {
	db   *database.Database
	proc *processor.Processor
	stop <-chan struct{}
	opts *options
	mu   sync.Mutex // EnsureNewsgroup
}

// runImport imports the missing articles of every group.
func runImport(groups []backupGroup, opts *options, im *importer) *runSummary {
	sum := &runSummary{}
	runGroups(groups, opts.parallel, im.stop, sum, func(g backupGroup) groupResult {
		start := time.Now()
		r := im.importGroup(g)
		r.Took = time.Since(start)
		switch {
		case r.Err != nil:
			log.Printf("[BACKUP-IMPORT] import '%s' failed: %v", g.Name, r.Err)
		case r.Skipped:
			log.Printf("[BACKUP-IMPORT] skipped '%s': not in the installed main database (-create-missing-groups creates it)", g.Name)
			return r
		}
		log.Printf("[BACKUP-IMPORT] import '%s': rows=%d overview-only=%d present=%d missing=%d stored=%d rejected=%d not-stored=%d created=%s in %v%s",
			g.Name, r.Rows, r.NoArticle, r.Present, r.Missing, r.Stored, r.Rejected, r.NotStored, yesNo(r.Created), r.Took.Round(time.Millisecond), stoppedNote(r.Stopped))
		return r
	})
	return sum
}

// inMainDB reports whether the installed main database has the group.
func (im *importer) inMainDB(group string) (bool, error) {
	_, err := im.db.MainDBGetNewsgroup(group)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	}
	return false, fmt.Errorf("installed main database: %w", err)
}

// createGroup creates g in the installed main database (-create-missing-groups): active,
// posting allowed, the backup's description (processor.EnsureNewsgroup, as mbox-importer and
// rslight-importer do). It is called for the first article of g that passed the checks, never
// before, so a group without an importable article is not created (plan importer-empty-groups,
// processor.CheckBulkArticle).
func (im *importer) createGroup(g backupGroup, r *groupResult) error {
	im.mu.Lock()
	defer im.mu.Unlock()
	if err := processor.EnsureNewsgroup(im.db, g.Name, g.Description); err != nil {
		return fmt.Errorf("create newsgroup: %w", err)
	}
	log.Printf("[BACKUP-IMPORT] created newsgroup '%s'", g.Name)
	r.InMain, r.Created = true, true
	return nil
}

// lookup returns the set of ids the installed group stores (one query per chunk,
// GroupDB.LookupMsgIdsInArticlesDB), waiting while the group database is temporarily not
// available (being initialized or converted, or locked by another process).
func (im *importer) lookup(group string, ids []string) (map[string]bool, error) {
	for attempt := 1; ; attempt++ {
		groupDB, err := im.db.GetGroupDB(group)
		if err == nil {
			var present map[string]bool
			present, err = groupDB.LookupMsgIdsInArticlesDB(ids)
			groupDB.Return()
			if err == nil {
				return present, nil
			}
		} else if groupDB != nil {
			groupDB.Return()
		}
		if !database.IsGroupDBTemporary(err) {
			return nil, err
		}
		if attempt == 1 || attempt%60 == 0 {
			log.Printf("[BACKUP-IMPORT] group database '%s' not available yet (attempt %d), waiting: %v", group, attempt, err)
		}
		select {
		case <-im.stop:
			return nil, errStopped
		case <-time.After(time.Second):
		}
	}
}

// importGroup imports the articles of g the installed group does not store, one page of
// -max-batch backup rows at a time: the page's message-ids, one batched lookup, the data of the
// missing rows only, those articles to the processor, then the wait for their commit and a
// batched lookup that counts what was stored. The page order is the backup's article number
// order; a re-run skips what is stored (the lookup is the resume). A group the installed main
// database does not have is skipped, or with -create-missing-groups created at its first article
// that passes the checks (importPage).
func (im *importer) importGroup(g backupGroup) (r groupResult) {
	r = groupResult{Group: g.Name}
	inMain, err := im.inMainDB(g.Name)
	if err != nil {
		r.Err = err
		return r
	}
	r.InMain = inMain
	if !inMain && !im.opts.createMissing {
		r.Skipped = true
		return r
	}
	bdb, closeBackup, err := openBackupDB(g.File, im.opts.tmpDir)
	if err != nil {
		r.Err = fmt.Errorf("backup database %s: %w", g.File, err)
		return r
	}
	defer func() {
		if cerr := closeBackup(); cerr != nil && r.Err == nil {
			r.Err = fmt.Errorf("close backup database: %w", cerr)
		}
	}()
	gi := &groupImport{g: g, bdb: bdb, r: &r}
	if !inMain {
		// a group database left behind (the group was removed from the main database): its
		// articles are present; read it read-only until the group is created
		if file := database.GroupDBFile(im.opts.dataDir, g.Name); fileExists(file) {
			idb, err := openInstalledRO(file)
			if err != nil {
				r.Err = fmt.Errorf("installed group database %s: %w", file, err)
				return r
			}
			gi.leftover = &database.GroupDB{Newsgroup: g.Name, DB: idb}
		}
	}
	defer func() {
		if cerr := gi.closeLeftover(); cerr != nil && r.Err == nil {
			r.Err = cerr
		}
	}()
	var after int64
	for pages := 1; ; pages++ {
		if stopped(im.stop) {
			r.Stopped = true
			return r
		}
		page, err := readBackupPage(bdb, after, im.opts.maxBatch, false)
		if err != nil {
			r.Err = fmt.Errorf("read backup articles after %d: %w", after, err)
			return r
		}
		if len(page) == 0 {
			return r
		}
		after = page[len(page)-1].Num
		if err := im.importPage(gi, page); err != nil {
			if errors.Is(err, errStopped) {
				r.Stopped = true
			} else {
				r.Err = err
			}
			return r
		}
		if r.Stopped {
			return r
		}
		if pages%progressEvery == 0 {
			log.Printf("[BACKUP-IMPORT] import '%s': %d rows so far, stored=%d present=%d rejected=%d", g.Name, r.Rows, r.Stored, r.Present, r.Rejected)
		}
	}
}

// groupImport is the state of one group's import.
type groupImport struct {
	g        backupGroup
	bdb      *sql.DB           // the backup's group database
	leftover *database.GroupDB // read-only: the installed group database of a group not in the installed main database, until the group is created
	r        *groupResult
}

// closeLeftover closes the read-only leftover group database (before the group is created and
// the batch writer opens it, and at the end).
func (gi *groupImport) closeLeftover() error {
	if gi.leftover == nil {
		return nil
	}
	err := gi.leftover.DB.Close()
	gi.leftover = nil
	if err != nil {
		return fmt.Errorf("close installed group database: %w", err)
	}
	return nil
}

// importPage handles one page of backup rows without their data (see importGroup): only the
// rows the installed group is missing are read with header block and body, so the memory of a
// page is bounded by its missing articles. Every article is built and run through the
// processor's article-only checks (CheckBulkArticle) first; a group not yet in the installed
// main database is created only for the first article that passes them. A stop signal ends the
// page after the current article; the articles handed over until then are still waited for.
func (im *importer) importPage(gi *groupImport, page []backupRow) error {
	g, r, group := gi.g, gi.r, gi.g.Name
	ids := make([]string, 0, len(page))
	for _, row := range page {
		r.Rows++
		if !row.Article {
			r.NoArticle++
			continue
		}
		ids = append(ids, row.MsgID)
	}
	if len(ids) == 0 {
		return nil
	}
	// a group not in the installed main database is looked up only in a group database left
	// behind, read-only (GetGroupDB would create the file of a group not yet created)
	present := map[string]bool{}
	var err error
	switch {
	case r.InMain:
		present, err = im.lookup(group, ids)
	case gi.leftover != nil:
		present, err = gi.leftover.LookupMsgIdsInArticlesDB(ids)
	}
	if err != nil {
		return err
	}
	r.Present += len(present)
	var missing []int64
	for _, row := range page {
		if row.Article && !present[row.MsgID] {
			missing = append(missing, row.Num)
		}
	}
	rows, err := readBackupRows(gi.bdb, missing)
	if err != nil {
		return fmt.Errorf("read backup articles: %w", err)
	}

	mark := im.db.Batch.CommitMark(group)
	var handed []string
	var procErr error
	for _, row := range rows {
		if stopped(im.stop) {
			r.Stopped = true
			break
		}
		r.Missing++
		art, err := buildArticle(row)
		if err != nil {
			r.Rejected++
			log.Printf("[BACKUP-IMPORT] rejected '%s' in '%s' (article %d of the backup): %v", row.MsgID, group, row.Num, err)
			continue
		}
		if err := im.proc.CheckBulkArticle(art); err != nil {
			// ProcessImportedArticle refuses it the same way and remembers the id as rejected
			im.proc.RememberReject(art.MessageID)
			r.Rejected++
			log.Printf("[BACKUP-IMPORT] rejected '%s' in '%s' (article %d of the backup): %v", row.MsgID, group, row.Num, err)
			continue
		}
		if !r.InMain {
			if err := gi.closeLeftover(); err != nil {
				r.Missing--
				procErr = err
				break
			}
			if err := im.createGroup(g, r); err != nil {
				r.Missing--
				procErr = err
				break
			}
		}
		slot, err := im.proc.History.ReserveArticle(im.stop)
		if errors.Is(err, context.Canceled) {
			r.Missing--
			r.Stopped = true
			break
		}
		if err != nil {
			r.NotStored++
			procErr = fmt.Errorf("reserve article history: %w", err)
			break
		}
		// the capture goroutine owns the article and its slot after the call
		res, err := im.proc.ProcessImportedArticle(art, group, slot)
		switch {
		case res == history.CasePass && err == nil:
			handed = append(handed, row.MsgID)
		case res == history.CaseError:
			r.Rejected++
			log.Printf("[BACKUP-IMPORT] rejected '%s' in '%s' (article %d of the backup): %v", row.MsgID, group, row.Num, err)
		default:
			r.NotStored++
			log.Printf("[BACKUP-IMPORT] not stored '%s' in '%s' (case %d): %v", row.MsgID, group, res, err)
		}
	}
	if len(handed) == 0 {
		return procErr
	}
	// nil stop: the articles handed over are waited for also after a shutdown signal,
	// bounded by -commit-timeout
	waitErr := im.db.Batch.WaitCommitted(mark, nil, im.opts.commitTimeout)
	stored, err := im.lookup(group, handed)
	if err != nil {
		r.NotStored += len(handed)
		return errors.Join(procErr, waitErr, fmt.Errorf("count the stored articles: %w", err))
	}
	r.Stored += len(stored)
	if notStored := len(handed) - len(stored); notStored > 0 {
		r.NotStored += notStored
		var names []string
		for _, id := range handed {
			if !stored[id] && len(names) < maxLoggedIDs {
				names = append(names, id)
			}
		}
		log.Printf("[BACKUP-IMPORT] %d of %d articles handed over in '%s' are not stored (e.g. %v)", notStored, len(handed), group, names)
	}
	if waitErr != nil {
		return errors.Join(procErr, fmt.Errorf("commit: %w", waitErr))
	}
	return procErr
}
