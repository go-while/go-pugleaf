package main

// -merge-case-variants (plan case-variant-group-merge): newsgroups whose names differ only in
// case are merged into one target group, the lowercase spelling when it exists, else the
// spelling with the most articles. Without -force it is a dry run that lists every lowercase
// name with more than one spelling. With -force each variant is backed up (VACUUM INTO below
// <data>/case-merge-backup/), its articles are copied into the target through the database
// batch writer (message-ids the target already stores are skipped), the target's threads are
// rebuilt, the history index is re-pointed and only then the variant is removed: its
// newsgroups row with the rows keyed on it, its fetch progress and its group database files.
// A variant that fails at any step before that removal is left in place; a re-run continues
// where the last one stopped (the copy skips what the target already has).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/processor"
	"github.com/go-while/go-pugleaf/internal/utils"
)

const (
	// caseMergeBackupRoot is the directory below the data directory the variant databases are
	// backed up to, one subdirectory per run (UTC time stamp) in the layout of db/.
	caseMergeBackupRoot = "case-merge-backup"
	// caseMergePage is how many articles of a variant are read, looked up and stored at a time.
	caseMergePage = 1000
	// caseMergePageBytes ends a copy page early once its headers and bodies reach this size.
	caseMergePageBytes = 32 << 20
	// caseMergeFinishPage is how many (article number, message-id) pairs or pending history
	// trims of a variant the steps after the copy read, check and re-point at a time.
	caseMergeFinishPage = 5000
	// caseMergeLookupChunk is how many message-ids one article number query binds.
	caseMergeLookupChunk = 500
	// caseMergeHistoryPoll is the pause between two looks at the history writer's queue (and
	// at the batch writer's task of a group, waitCaseBatchIdle).
	caseMergeHistoryPoll = 25 * time.Millisecond
)

// caseMergeCommitTimeout bounds the wait for the batch writer to commit one page of copies.
var caseMergeCommitTimeout = 10 * time.Minute

// errCaseMergeStopped is returned when SIGINT/SIGTERM stopped a variant before it was done.
var errCaseMergeStopped = errors.New("stopped by signal")

// caseMember is one spelling of a lowercase newsgroup name.
type caseMember struct {
	ID        int64
	Name      string
	Hierarchy string // newsgroups.hierarchy ("" when NULL)
	Articles  int64  // rows of its group database (0 without a database file)
	HasDB     bool   // its group database file exists
	CountErr  error  // its group database could not be read
}

// caseSet is a lowercase name with more than one spelling.
type caseSet struct {
	Lower    string
	Target   caseMember
	Variants []caseMember
}

// caseMergeMatcher returns the -group filter of -merge-case-variants, applied to lowercase
// names in recover-db's -group syntax: "$all" (or empty) matches every name, "prefix*" the
// names starting with the lowercased prefix, anything else a name, compared lowercased (so
// "NET.general" and "net.general" select the same set). A comma separated list may mix both
// ("net.*,comp.lang.go,alt.*"): a name matches when one item matches it.
func caseMergeMatcher(arg string) func(lower string) bool {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return func(string) bool { return true }
	}
	var prefixes []string
	want := make(map[string]bool)
	for _, item := range splitGroupNames(arg) {
		switch {
		case item == "$all":
			return func(string) bool { return true }
		case strings.HasSuffix(item, "*"):
			prefixes = append(prefixes, strings.ToLower(strings.TrimSuffix(item, "*")))
		default:
			want[strings.ToLower(item)] = true
		}
	}
	return func(lower string) bool {
		if want[lower] {
			return true
		}
		for _, p := range prefixes {
			if strings.HasPrefix(lower, p) {
				return true
			}
		}
		return false
	}
}

// findCaseVariantGroups returns, keyed by lowercase name, the spellings of every name match
// accepts that more than one newsgroup has, each list sorted by name. Names with a single
// spelling (digitalmars.D, D.gnu, ...) are not in the result.
func findCaseVariantGroups(groups []*models.Newsgroup, match func(string) bool) map[string][]*models.Newsgroup {
	byLower := make(map[string][]*models.Newsgroup)
	for _, g := range groups {
		if g == nil {
			continue
		}
		lower := strings.ToLower(g.Name)
		if !match(lower) {
			continue
		}
		byLower[lower] = append(byLower[lower], g)
	}
	for lower, members := range byLower {
		if len(members) < 2 {
			delete(byLower, lower)
			continue
		}
		sort.Slice(members, func(i, j int) bool { return members[i].Name < members[j].Name })
	}
	return byLower
}

// chooseCaseTarget splits the spellings of lower into the target and the variants: the
// lowercase spelling when it is one of them, else the best by caseTargetBetter.
func chooseCaseTarget(lower string, members []caseMember) caseSet {
	best := -1
	for i, m := range members {
		if m.Name == lower {
			best = i
			break
		}
	}
	if best < 0 {
		for i, m := range members {
			if best < 0 || caseTargetBetter(m, members[best]) {
				best = i
			}
		}
	}
	set := caseSet{Lower: lower, Target: members[best]}
	for i, m := range members {
		if i != best {
			set.Variants = append(set.Variants, m)
		}
	}
	return set
}

// caseTargetBetter orders the candidates of a name without a lowercase spelling: a readable
// group database before an unreadable one, then more articles, then the name that sorts last
// (in ASCII a lowercase letter sorts after its capital, so "Net.Foo" wins over "NET.FOO").
func caseTargetBetter(a, b caseMember) bool {
	if (a.CountErr == nil) != (b.CountErr == nil) {
		return a.CountErr == nil
	}
	if a.Articles != b.Articles {
		return a.Articles > b.Articles
	}
	return a.Name > b.Name
}

// readOnlyDSN is the DSN of a group database file opened read-only (escaped like the
// progress database's DSN: the driver hands "file:" names to SQLite's URI parser).
func readOnlyDSN(path string) string {
	return "file:" + (&url.URL{Path: filepath.Clean(path)}).EscapedPath() + "?mode=ro&_busy_timeout=30000"
}

// noSideFilesDSN is the DSN the plan reads a database with. A read-only open of a WAL
// database creates its -wal and -shm files and cannot remove them again, so a file without a
// -wal beside it (closed cleanly, nobody has it open in WAL mode) is opened immutable=1: no
// locks, no side files, a snapshot of the file. A file with a -wal gets readOnlyDSN (its side
// files exist already).
func noSideFilesDSN(path string) string {
	if _, err := os.Lstat(path + "-wal"); err == nil {
		return readOnlyDSN(path)
	}
	return readOnlyDSN(path) + "&immutable=1"
}

// openGroupDBReadOnly opens the group database file of name read-only (readOnlyDSN), never
// through GetGroupDB (that creates a missing database and migrates an existing one). exists
// is false when there is no file; the caller closes db.
func openGroupDBReadOnly(dataDir, name string) (db *sql.DB, path string, exists bool, err error) {
	return openGroupDBWith(dataDir, name, readOnlyDSN)
}

// openGroupDBWith is openGroupDBReadOnly with the DSN of dsn (readOnlyDSN, noSideFilesDSN).
func openGroupDBWith(dataDir, name string, dsn func(string) string) (db *sql.DB, path string, exists bool, err error) {
	path = database.GroupDBFile(dataDir, name)
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, path, false, nil
	}
	if err != nil {
		return nil, path, true, err
	}
	if !st.Mode().IsRegular() {
		return nil, path, true, fmt.Errorf("%s is not a regular file", path)
	}
	db, err = sql.Open("sqlite3", dsn(path))
	if err != nil {
		return nil, path, true, err
	}
	return db, path, true, nil
}

// countGroupArticles counts the rows of name's group database (read-only, no side files).
func countGroupArticles(dataDir, name string) (n int64, exists bool, err error) {
	src, _, exists, err := openGroupDBWith(dataDir, name, noSideFilesDSN)
	if err != nil || !exists {
		return 0, exists, err
	}
	defer src.Close()
	if _, err := articleColumns(src); err != nil {
		return 0, true, err
	}
	if n, err = countArticleRows(src); err != nil {
		return 0, true, err
	}
	return n, true, nil
}

// countArticleRows counts the rows of the articles table of src.
func countArticleRows(src *sql.DB) (int64, error) {
	var n int64
	err := database.RetryableQueryRowScan(src, "SELECT COUNT(*) FROM articles", nil, &n)
	return n, err
}

// errNoArticlesTable: a group database file without an articles table (never migrated, or
// not a group database). Its group is left in place.
var errNoArticlesTable = errors.New("has no articles table (not a group database, or never opened by go-pugleaf: open it once with a current tool, or remove the group by hand)")

// articleColumns returns the column names of the articles table of src (PRAGMA table_info)
// and errNoArticlesTable when there is no such table.
func articleColumns(src *sql.DB) (map[string]bool, error) {
	rows, err := database.RetryableQuery(src, `SELECT name FROM pragma_table_info('articles')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, errNoArticlesTable
	}
	return cols, nil
}

// planCaseMerge reads the newsgroups of db and plans them (planCaseMergeGroups).
func planCaseMerge(db *database.Database, dataDir string, match func(string) bool) ([]caseSet, error) {
	groups, err := db.MainDBGetAllNewsgroups()
	if err != nil {
		return nil, fmt.Errorf("read newsgroups: %w", err)
	}
	return planCaseMergeGroups(groups, dataDir, match), nil
}

// planCaseMergeGroups finds the lowercase names (filtered by match) with more than one
// spelling among groups, counts the articles of every spelling (read-only) and picks each
// name's target. It writes nothing.
func planCaseMergeGroups(groups []*models.Newsgroup, dataDir string, match func(string) bool) []caseSet {
	byLower := findCaseVariantGroups(groups, match)
	lowers := make([]string, 0, len(byLower))
	for lower := range byLower {
		lowers = append(lowers, lower)
	}
	sort.Strings(lowers)
	sets := make([]caseSet, 0, len(lowers))
	for _, lower := range lowers {
		members := make([]caseMember, 0, len(byLower[lower]))
		for _, g := range byLower[lower] {
			m := caseMember{ID: g.ID, Name: g.Name, Hierarchy: g.Hierarchy}
			m.Articles, m.HasDB, m.CountErr = countGroupArticles(dataDir, g.Name)
			members = append(members, m)
		}
		sets = append(sets, chooseCaseTarget(lower, members))
	}
	return sets
}

// describeCaseMember is the plan line part of one spelling.
func describeCaseMember(m caseMember) string {
	switch {
	case m.CountErr != nil:
		return fmt.Sprintf("'%s' (id %d, unreadable: %v)", m.Name, m.ID, m.CountErr)
	case !m.HasDB:
		return fmt.Sprintf("'%s' (id %d, 0 articles, no database file)", m.Name, m.ID)
	default:
		return fmt.Sprintf("'%s' (id %d, %d articles)", m.Name, m.ID, m.Articles)
	}
}

// printCaseMergePlan logs every lowercase name with more than one spelling, its target and
// the article counts.
func printCaseMergePlan(sets []caseSet) {
	variants := 0
	for _, s := range sets {
		variants += len(s.Variants)
	}
	log.Printf("[RECOVER] -merge-case-variants: %d lowercase names with more than one spelling, %d groups to merge", len(sets), variants)
	for _, s := range sets {
		parts := make([]string, 0, len(s.Variants))
		for _, v := range s.Variants {
			parts = append(parts, describeCaseMember(v))
		}
		log.Printf("[RECOVER]   %s: target %s <- %s", s.Lower, describeCaseMember(s.Target), strings.Join(parts, ", "))
	}
}

// caseHistory is the part of *history.History the merge uses (tests may record the calls).
type caseHistory interface {
	AddArticleAt(messageID string, groupID, articleNum int64)
	RemoveArticleAt(messageID string, groupID, articleNum int64)
	GetStats() history.HistoryStats
}

// caseProgress is the part of *database.ProgressDB the merge uses.
type caseProgress interface {
	DeleteNewsgroup(newsgroup string) (int64, error)
}

// caseMerger runs the -force part of -merge-case-variants.
type caseMerger struct {
	db        *database.Database
	dataDir   string
	backupDir string       // this run's backup directory, made on the first backup
	hist      caseHistory  // nil: no history index
	progress  caseProgress // nil: no progress.db
	verbose   bool
}

// caseMergeTotals counts the outcome of a -force run.
type caseMergeTotals struct {
	Sets, Variants  int
	Merged, Failed  int
	Leftovers       int   // merged variants whose database files could not be removed
	Copied, Present int64 // articles stored in a target / found there already
	Interrupted     bool
}

// variantArticle is one article (or pending history trim) of a variant: its number there and
// its message-id.
type variantArticle struct {
	MessageID string
	SrcNum    int64
}

// caseVariantCopy is what copyCaseVariant did for one variant. It holds counts only: the
// later steps read the variant again page by page (repointCaseVariant), so the memory of a
// merge does not grow with the number of articles.
type caseVariantCopy struct {
	variant caseMember
	rows    int64  // article rows of the variant (== copied + present)
	copied  int64  // stored in the target by this run
	present int64  // the target had them already
	backup  string // backup file ("" without a database file)
}

// run merges the sets in order; SIGINT/SIGTERM (ctx) stops between variants.
func (m *caseMerger) run(ctx context.Context, sets []caseSet) caseMergeTotals {
	var tot caseMergeTotals
	for i, set := range sets {
		if ctx.Err() != nil {
			log.Printf("[RECOVER] -merge-case-variants stopped before name %d/%d", i+1, len(sets))
			tot.Interrupted = true
			break
		}
		tot.Sets++
		log.Printf("[RECOVER] [%d/%d] %s: merging %d variants into '%s'", i+1, len(sets), set.Lower, len(set.Variants), set.Target.Name)
		m.mergeSet(ctx, set, &tot)
		if tot.Interrupted {
			break
		}
	}
	return tot
}

// mergeSet copies every variant of set into the target, rebuilds the target's threads once
// and then finishes (history, progress, rows, files) each variant whose copy succeeded.
func (m *caseMerger) mergeSet(ctx context.Context, set caseSet, tot *caseMergeTotals) {
	var copies []caseVariantCopy
	stored := false
	for _, v := range set.Variants {
		if ctx.Err() != nil {
			tot.Interrupted = true
			break
		}
		tot.Variants++
		c, err := m.copyCaseVariant(ctx, set.Target, v)
		tot.Copied += c.copied
		tot.Present += c.present
		if c.copied > 0 {
			stored = true
		}
		if err != nil {
			tot.Failed++
			log.Printf("[RECOVER] '%s' -> '%s' failed: %v; '%s' is left in place (nothing of it was deleted)", v.Name, set.Target.Name, err, v.Name)
			if errors.Is(err, errCaseMergeStopped) {
				tot.Interrupted = true
				break
			}
			continue
		}
		log.Printf("[RECOVER] '%s' -> '%s': %d articles copied, %d already there", v.Name, set.Target.Name, c.copied, c.present)
		copies = append(copies, c)
	}
	for _, c := range copies {
		if c.rows > 0 {
			stored = true
		}
	}
	if stored {
		report, err := m.db.RebuildThreadsFromScratch(set.Target.Name, m.verbose, nil)
		if err != nil {
			for _, c := range copies {
				tot.Failed++
				log.Printf("[RECOVER] '%s' -> '%s': thread rebuild of the target failed: %v; '%s' is left in place (re-run to finish)", c.variant.Name, set.Target.Name, err, c.variant.Name)
			}
			return
		}
		log.Printf("[RECOVER] '%s': threads rebuilt (%d threads from %d articles)", set.Target.Name, report.ThreadsRebuilt, report.TotalArticles)
	}
	for _, c := range copies {
		leftover, err := m.finishCaseVariant(set.Target, c)
		if err != nil {
			tot.Failed++
			log.Printf("[RECOVER] '%s' -> '%s' failed: %v; '%s' is left in place (re-run to finish)", c.variant.Name, set.Target.Name, err, c.variant.Name)
			continue
		}
		tot.Merged++
		if leftover {
			tot.Leftovers++
		}
	}
}

// copyCaseVariant backs the variant's group database up and copies its articles into target
// (storeMissingArticles), page by page in article_num order from the lowest number (0 and
// negative numbers included). It changes nothing of the variant. Afterwards the variant's
// row count must equal the articles copied plus those the target had: else the variant is
// left in place.
func (m *caseMerger) copyCaseVariant(ctx context.Context, target, v caseMember) (caseVariantCopy, error) {
	c := caseVariantCopy{variant: v}
	src, path, exists, err := openGroupDBReadOnly(m.dataDir, v.Name)
	if err != nil {
		return c, fmt.Errorf("open %s: %w", path, err)
	}
	if !exists {
		log.Printf("[RECOVER] '%s': no database file (%s), nothing to copy", v.Name, path)
		return c, nil
	}
	defer src.Close()
	cols, err := articleColumns(src)
	if err != nil {
		return c, fmt.Errorf("%s %w", path, err)
	}
	pageQuery, err := caseMergePageQuery(cols)
	if err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}

	if c.backup, err = m.backupGroupDB(src, v.Name); err != nil {
		return c, fmt.Errorf("backup of %s: %w", path, err)
	}
	log.Printf("[RECOVER] '%s': backup %s", v.Name, c.backup)

	from := int64(math.MinInt64)
	for {
		if ctx.Err() != nil {
			return c, errCaseMergeStopped
		}
		page, err := readCaseMergePage(src, pageQuery, from, caseMergePage, caseMergePageBytes)
		if err != nil {
			return c, fmt.Errorf("read %s: %w", path, err)
		}
		if len(page) == 0 {
			break
		}
		last := page[len(page)-1].DBArtNum
		// storeMissingArticles hands the articles to the batch writer, which clears them:
		// keep what is needed afterwards
		type kept struct {
			mid        string
			spam, hide int
		}
		keep := make([]kept, len(page))
		for i, a := range page {
			if a.MessageID == "" {
				return c, fmt.Errorf("article %d of %s has no message-id", a.DBArtNum, path)
			}
			keep[i] = kept{mid: a.MessageID, spam: a.Spam, hide: a.Hide}
		}
		nums, stored, err := storeMissingArticles(ctx, m.db, target.Name, page)
		if err != nil {
			return c, err
		}
		c.copied += int64(stored)
		c.present += int64(len(keep) - stored)
		var flags []articleFlags
		for _, k := range keep {
			if k.spam > 0 || k.hide > 0 {
				flags = append(flags, articleFlags{num: nums[k.mid], spam: k.spam, hide: k.hide})
			}
		}
		if err := applyArticleFlags(m.db, target.Name, flags); err != nil {
			return c, fmt.Errorf("spam/hide flags in '%s': %w", target.Name, err)
		}
		if last == math.MaxInt64 {
			break
		}
		from = last + 1
	}
	if c.rows, err = countArticleRows(src); err != nil {
		return c, fmt.Errorf("count %s: %w", path, err)
	}
	if c.rows != c.copied+c.present {
		return c, fmt.Errorf("%s has %d article rows, but %d were copied and %d found in '%s' (rows without a readable article number or message-id?)",
			path, c.rows, c.copied, c.present, target.Name)
	}
	return c, nil
}

// backupGroupDB writes a consistent copy of src (its WAL included) to this run's backup
// directory with VACUUM INTO and returns the file name. An existing file is never replaced.
func (m *caseMerger) backupGroupDB(src *sql.DB, name string) (string, error) {
	if err := m.makeBackupDir(); err != nil {
		return "", err
	}
	dir := filepath.Join(m.backupDir, "db", database.MD5Hash(name))
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, database.SanitizeGroupName(name)+".db")
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("%s exists already", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if _, err := database.RetryableExec(src, "VACUUM INTO ?", path); err != nil {
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			log.Printf("[RECOVER] could not remove the partial backup %s: %v", path, rmErr)
		}
		return "", err
	}
	return path, nil
}

// makeBackupDir creates this run's backup directory once. A directory of an earlier run with
// the same time stamp is never reused: a "-2", "-3", ... suffix is added instead.
func (m *caseMerger) makeBackupDir() error {
	if m.backupDir != "" {
		return nil
	}
	root := filepath.Join(m.dataDir, caseMergeBackupRoot)
	if err := os.MkdirAll(root, 0755); err != nil {
		return err
	}
	base := filepath.Join(root, time.Now().UTC().Format("20060102-150405"))
	for i := 1; ; i++ {
		dir := base
		if i > 1 {
			dir = fmt.Sprintf("%s-%d", base, i)
		}
		err := os.Mkdir(dir, 0755)
		if err == nil {
			m.backupDir = dir
			log.Printf("[RECOVER] backups of this run: %s", dir)
			return nil
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
}

// readPendingTrimPage returns up to limit expire_history_pending rows of groupID in src with a
// rowid above afterRowid (articles expire-news already deleted whose history token is removed
// later: the variant goes, so the merge removes their tokens) and the rowid of the last one.
// A database without the table has none.
func readPendingTrimPage(src *sql.DB, groupID, afterRowid int64, limit int) ([]variantArticle, int64, error) {
	var exists bool
	if err := database.RetryableQueryRowScan(src,
		`SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'expire_history_pending')`, nil, &exists); err != nil {
		return nil, 0, err
	}
	if !exists {
		return nil, 0, nil
	}
	rows, err := database.RetryableQuery(src,
		`SELECT rowid, message_id, article_num FROM expire_history_pending WHERE group_id = ? AND rowid > ? ORDER BY rowid LIMIT ?`,
		groupID, afterRowid, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []variantArticle
	last := afterRowid
	for rows.Next() {
		var t variantArticle
		if err := rows.Scan(&last, &t.MessageID, &t.SrcNum); err != nil {
			return nil, 0, err
		}
		out = append(out, t)
	}
	return out, last, rows.Err()
}

// caseMergePageColumns are the columns a copy page reads after article_num and message_id,
// each with the value a variant database without the column (one made before the migration
// that added it, never opened by a current binary) reads as.
var caseMergePageColumns = []struct{ name, missing string }{
	{"subject", "NULL"}, {"from_header", "NULL"}, {"date_sent", "NULL"}, {"date_string", "NULL"},
	{"references", "NULL"}, {"bytes", "0"}, {"lines", "0"}, {"path", "NULL"},
	{"headers_json", "NULL"}, {"body_text", "NULL"}, {"spam", "0"}, {"hide", "0"},
}

// caseMergePageQuery builds the page query of a variant with the columns cols (articleColumns)
// it has: a missing optional column reads as its default. Only the fixed names above go into
// the statement. It reads the articles numbered from ? on, in article_num order (keyset).
func caseMergePageQuery(cols map[string]bool) (string, error) {
	for _, need := range []string{"article_num", "message_id"} {
		if !cols[need] {
			return "", fmt.Errorf("its articles table has no %s column", need)
		}
	}
	sel := []string{"article_num", "message_id"}
	for _, c := range caseMergePageColumns {
		if cols[c.name] {
			sel = append(sel, `"`+c.name+`"`)
		} else {
			sel = append(sel, c.missing)
		}
	}
	return "SELECT " + strings.Join(sel, ", ") + " FROM articles WHERE article_num >= ? ORDER BY article_num LIMIT ?", nil
}

// readCaseMergePage reads, with the query of caseMergePageQuery, up to limit articles numbered
// start on, and stops early after the article that brings the headers and bodies read to
// maxBytes (at least one article per page). The articles keep the stored headers, body and
// columns as they are; only a date_sent that is NULL or unreadable is taken from date_string
// (the batch writer stores a date for every row).
func readCaseMergePage(src *sql.DB, query string, start int64, limit, maxBytes int) ([]*models.Article, error) {
	rows, err := database.RetryableQuery(src, query, start, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*models.Article
	size := 0
	for rows.Next() {
		var (
			num                                                  int64
			mid                                                  string
			subject, from, dateString, refs, path, headers, body sql.NullString
			dateSent                                             sql.NullTime
			bytes, lines, spam, hide                             sql.NullInt64
		)
		if err := rows.Scan(&num, &mid, &subject, &from, &dateSent, &dateString, &refs, &bytes, &lines, &path, &headers, &body, &spam, &hide); err != nil {
			return nil, err
		}
		a := &models.Article{
			DBArtNum:    num,
			MessageID:   mid,
			Subject:     subject.String,
			FromHeader:  from.String,
			DateString:  dateString.String,
			References:  refs.String,
			Bytes:       int(bytes.Int64),
			Lines:       int(lines.Int64),
			Path:        path.String,
			HeadersJSON: headers.String,
			BodyText:    body.String,
			Spam:        int(spam.Int64),
			Hide:        int(hide.Int64),
		}
		if dateSent.Valid {
			a.DateSent = dateSent.Time
		}
		if a.DateSent.IsZero() && a.DateString != "" {
			a.DateSent = processor.ParseNNTPDate(a.DateString)
		}
		a.RefSlice = utils.ParseReferences(a.References)
		out = append(out, a)
		size += len(a.HeadersJSON) + len(a.BodyText)
		if size >= maxBytes {
			break
		}
	}
	return out, rows.Err()
}

// readCaseMergeIDs reads up to limit (article number, message-id) pairs of src numbered from
// on, in article_num order.
func readCaseMergeIDs(src *sql.DB, from int64, limit int) ([]variantArticle, error) {
	rows, err := database.RetryableQuery(src, `SELECT article_num, message_id FROM articles WHERE article_num >= ? ORDER BY article_num LIMIT ?`, from, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []variantArticle
	for rows.Next() {
		var a variantArticle
		if err := rows.Scan(&a.SrcNum, &a.MessageID); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// storeMissingArticles stores the articles of arts that the newsgroup group does not store
// yet and returns the article number every message-id of arts has in group afterwards and how
// many articles this call stored. It is the copy core of -merge-case-variants and knows
// nothing of the merge, so another copy tool (a backup importer) can share it: read the
// articles from any source into models.Article (MessageID, the overview columns, Path,
// HeadersJSON, BodyText, DateSent, RefSlice) and pass them in pages.
//
// The presence check is one batched lookup per call (GroupDB.LookupMsgIdsInArticlesDB), never
// a SELECT per message-id. The missing articles go to the database batch writer (SQ3batch:
// the store path that ProcessArticle hands fetched and imported articles to after its intake
// checks), which numbers and threads them and counts them in the newsgroups row; headers and
// body are stored as given. The call waits until they are committed (the commit barrier,
// stopped by ctx) and reads the numbers back with batched queries: an article the batch
// writer did not store is an error. The batch writer adds history entries only in a process
// that set a processor on it (recover-db sets none). The articles of arts belong to the batch
// writer after the call, which clears their fields: the caller must not read them afterwards.
func storeMissingArticles(ctx context.Context, db *database.Database, group string, arts []*models.Article) (map[string]int64, int, error) {
	if len(arts) == 0 {
		return map[string]int64{}, 0, nil
	}
	mids := make([]string, len(arts))
	for i, a := range arts {
		mids[i] = a.MessageID
	}
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		return nil, 0, fmt.Errorf("open group database '%s': %w", group, err)
	}
	present, err := groupDB.LookupMsgIdsInArticlesDB(mids)
	groupDB.Return()
	if err != nil {
		return nil, 0, err
	}

	stored := 0
	ptr := db.Batch.GetNewsgroupPointer(group)
	if ptr == nil {
		return nil, 0, fmt.Errorf("no batch pointer for '%s'", group)
	}
	mark := db.Batch.CommitMark(group)
	queued := make(map[string]bool, len(arts))
	for _, a := range arts {
		if present[a.MessageID] || queued[a.MessageID] {
			continue
		}
		queued[a.MessageID] = true
		a.ArticleNums = make(map[*string]int64, 1)
		a.ProcessQueue = make(chan *string, 1)
		a.NewsgroupsPtr = nil
		a.ReplyCount = 0 // the threading of the batch (and a rebuild) counts the replies
		a.MsgIdItem = nil
		a.HistoryReservation = nil
		a.IsReply = len(a.RefSlice) > 0
		a.IsThrRoot = !a.IsReply
		db.Batch.NoteCaptured([]*string{ptr})
		db.Batch.BatchCaptureOverviewForLater(ptr, a)
		stored++
	}
	if stored > 0 {
		if err := db.Batch.WaitCommitted(mark, ctx.Done(), caseMergeCommitTimeout); err != nil {
			if ctx.Err() != nil {
				return nil, 0, fmt.Errorf("%w: %v", errCaseMergeStopped, err)
			}
			return nil, 0, fmt.Errorf("store into '%s': %w", group, err)
		}
		// WaitCommitted returns once the rows are inserted, before the batch writes their
		// threads rows, history and newsgroup counters: wait for the whole batch, so the
		// thread rebuild and the main database changes that follow never run beside it.
		if err := waitCaseBatchIdle(ctx, db, group, caseMergeCommitTimeout); err != nil {
			return nil, 0, err
		}
	}

	groupDB, err = db.GetGroupDB(group)
	if err != nil {
		return nil, stored, fmt.Errorf("open group database '%s': %w", group, err)
	}
	nums, err := lookupArticleNums(groupDB.DB, mids)
	groupDB.Return()
	if err != nil {
		return nil, stored, fmt.Errorf("read article numbers in '%s': %w", group, err)
	}
	missing := 0
	for _, mid := range mids {
		if _, ok := nums[mid]; !ok { // an article the target had may have any number, 0 too
			missing++
		}
	}
	if missing > 0 {
		return nil, stored, fmt.Errorf("%d of %d articles are not in '%s' after the commit", missing, len(mids), group)
	}
	return nums, stored, nil
}

// waitCaseBatchIdle waits until the batch writer has no article of group queued and no batch
// of it running (BatchTasks.BATCHprocessing is cleared only after the threading, history and
// counter phases of processNewsgroupBatch). It is called after WaitCommitted, when every
// article handed over has left the queue.
func waitCaseBatchIdle(ctx context.Context, db *database.Database, group string, timeout time.Duration) error {
	task := db.Batch.GetOrCreateTasksMapKey(group)
	if task == nil {
		return fmt.Errorf("no batch task for '%s'", group)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	tick := time.NewTicker(caseMergeHistoryPoll)
	defer tick.Stop()
	for {
		task.Mux.RLock()
		idle := !task.BATCHprocessing && len(task.BATCHchan) == 0
		task.Mux.RUnlock()
		if idle {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: waiting for the batch writer of '%s'", errCaseMergeStopped, group)
		case <-timer.C:
			return fmt.Errorf("batch writer of '%s' still busy after %v", group, timeout)
		case <-tick.C:
		}
	}
}

// lookupArticleNums returns message-id -> article_num for those of mids that gdb stores, one
// query per caseMergeLookupChunk ids.
func lookupArticleNums(gdb *sql.DB, mids []string) (map[string]int64, error) {
	nums := make(map[string]int64, len(mids))
	for start := 0; start < len(mids); start += caseMergeLookupChunk {
		chunk := mids[start:min(start+caseMergeLookupChunk, len(mids))]
		args := make([]any, len(chunk))
		for i, mid := range chunk {
			args[i] = mid
		}
		q := "SELECT message_id, article_num FROM articles WHERE message_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",") + ")"
		if err := scanArticleNums(gdb, q, args, nums); err != nil {
			return nil, err
		}
	}
	return nums, nil
}

// scanArticleNums runs one lookupArticleNums query and adds its rows to nums.
func scanArticleNums(gdb *sql.DB, q string, args []any, nums map[string]int64) error {
	rows, err := database.RetryableQuery(gdb, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var mid string
		var num int64
		if err := rows.Scan(&mid, &num); err != nil {
			return err
		}
		nums[mid] = num
	}
	return rows.Err()
}

// articleFlags are the spam and hide counters of a variant article, to apply to its copy.
type articleFlags struct {
	num        int64 // article number in the target
	spam, hide int
}

// applyArticleFlags raises the spam and hide counters of the target articles to at least the
// variant's (the batch writer stores new rows with 0). Idempotent: a re-run sets the same.
func applyArticleFlags(db *database.Database, group string, flags []articleFlags) error {
	if len(flags) == 0 {
		return nil
	}
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		return err
	}
	defer groupDB.Return()
	return database.RetryableTransactionExec(groupDB.DB, func(tx *sql.Tx) error {
		for _, f := range flags {
			if _, err := tx.Exec(`UPDATE articles SET spam = MAX(spam, ?), hide = MAX(hide, ?) WHERE article_num = ?`, f.spam, f.hide, f.num); err != nil {
				return err
			}
		}
		return nil
	})
}

// finishCaseVariant runs the steps after a successful copy and thread rebuild: the check that
// every article of the variant is in the target and the history index (repointCaseVariant),
// the fetch progress rows, the main database rows (one transaction: the commit point) and the
// variant's database files. An error before the main database commit leaves the variant in
// place. leftover reports files that could not be removed after the commit.
func (m *caseMerger) finishCaseVariant(target caseMember, c caseVariantCopy) (leftover bool, err error) {
	if c.backup != "" {
		if err := m.repointCaseVariant(target, c); err != nil {
			return false, err
		}
	}
	nums, err := m.resolveFlaggedNums(target, c.variant)
	if err != nil {
		return false, fmt.Errorf("spam rows: %w", err)
	}
	if m.progress != nil {
		n, err := m.progress.DeleteNewsgroup(c.variant.Name)
		if err != nil {
			return false, err
		}
		if n > 0 {
			log.Printf("[RECOVER] '%s': %d fetch progress/retry/stall rows removed", c.variant.Name, n)
		}
	}
	del, err := deleteCaseVariantRows(m.db.GetMainDB(), target, c.variant, nums)
	if err != nil {
		return false, fmt.Errorf("main database: %w", err)
	}
	log.Printf("[RECOVER] '%s' removed (id %d): sections moved %d, dropped %d; favorites moved %d; spam rows %d, user spam flags %d, post_queue rows %d re-pointed to '%s'",
		c.variant.Name, c.variant.ID, del.SectionsMoved, del.SectionsDropped, del.Favorites, del.Spam, del.SpamFlags, del.PostQueue, target.Name)
	if err := removeGroupDBFiles(m.dataDir, c.variant.Name); err != nil {
		log.Printf("[RECOVER] '%s' is merged and removed from the main database, but its database files are left: %v (remove them by hand)", c.variant.Name, err)
		return true, nil
	}
	return false, nil
}

// repointCaseVariant reads the variant again, caseMergeFinishPage articles (number and
// message-id) at a time, and looks every message-id up in the target: each must be there, and
// the variant must still have the rows the copy counted, else nothing is deleted. With a
// history index every article gets the target's token with its number there and loses the
// variant's, and the tokens of articles expire-news already deleted from the variant (pending
// trims) go as well; the history writer must have committed each page before the next is
// read. Every step is idempotent, so a re-run after a later failure writes the same.
func (m *caseMerger) repointCaseVariant(target caseMember, c caseVariantCopy) error {
	src, path, exists, err := openGroupDBReadOnly(m.dataDir, c.variant.Name)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	if !exists {
		return fmt.Errorf("%s went away after the copy", path)
	}
	defer src.Close()
	gdb, err := m.db.GetGroupDB(target.Name)
	if err != nil {
		return fmt.Errorf("open group database '%s': %w", target.Name, err)
	}
	defer gdb.Return()

	var seen int64
	from := int64(math.MinInt64)
	for {
		page, err := readCaseMergeIDs(src, from, caseMergeFinishPage)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if len(page) == 0 {
			break
		}
		mids := make([]string, len(page))
		for i, a := range page {
			mids[i] = a.MessageID
		}
		nums, err := lookupArticleNums(gdb.DB, mids)
		if err != nil {
			return fmt.Errorf("read article numbers in '%s': %w", target.Name, err)
		}
		var before history.HistoryStats
		if m.hist != nil {
			before = m.hist.GetStats()
		}
		var ops int64
		for _, a := range page {
			dst, ok := nums[a.MessageID]
			if !ok {
				return fmt.Errorf("article %d %s of '%s' is not in '%s' after the copy", a.SrcNum, a.MessageID, c.variant.Name, target.Name)
			}
			if m.hist != nil {
				m.hist.AddArticleAt(a.MessageID, target.ID, dst)
				m.hist.RemoveArticleAt(a.MessageID, c.variant.ID, a.SrcNum)
				ops += 2
			}
		}
		if ops > 0 {
			if err := waitCaseHistory(m.hist, before, ops); err != nil {
				return fmt.Errorf("history index: %w", err)
			}
		}
		seen += int64(len(page))
		last := page[len(page)-1].SrcNum
		if last == math.MaxInt64 {
			break
		}
		from = last + 1
	}
	if seen != c.rows {
		return fmt.Errorf("%s has %d articles now, the copy counted %d (was it written to during the merge?)", path, seen, c.rows)
	}
	if m.hist == nil {
		return nil
	}
	var afterRowid int64
	for {
		trims, last, err := readPendingTrimPage(src, c.variant.ID, afterRowid, caseMergeFinishPage)
		if err != nil {
			return fmt.Errorf("read expire_history_pending of %s: %w", path, err)
		}
		if len(trims) == 0 {
			return nil
		}
		before := m.hist.GetStats()
		for _, t := range trims {
			m.hist.RemoveArticleAt(t.MessageID, c.variant.ID, t.SrcNum)
		}
		if err := waitCaseHistory(m.hist, before, int64(len(trims))); err != nil {
			return fmt.Errorf("history index: %w", err)
		}
		afterRowid = last
	}
}

// caseNumMap maps the variant's article numbers that spam or user_spam_flags rows name to the
// numbers of the same articles (by message-id) in the target. asked holds every number that
// was looked up; a number asked for but not in dst is no article of the variant.
type caseNumMap struct {
	asked map[int64]bool
	dst   map[int64]int64
}

// resolveFlaggedNums reads the article numbers the variant's spam and user_spam_flags rows
// name and maps them to the target (caseNumMap). It needs memory for those rows only.
func (m *caseMerger) resolveFlaggedNums(target, variant caseMember) (caseNumMap, error) {
	res := caseNumMap{asked: make(map[int64]bool), dst: make(map[int64]int64)}
	var list []int64
	for _, q := range []string{query_caseMergeSpamNums, query_caseMergeSpamFlagNums} {
		nums, err := queryNumsDB(m.db.GetMainDB(), q, variant.ID)
		if err != nil {
			return res, err
		}
		for _, n := range nums {
			if !res.asked[n] {
				res.asked[n] = true
				list = append(list, n)
			}
		}
	}
	if len(list) == 0 {
		return res, nil
	}
	src, path, exists, err := openGroupDBReadOnly(m.dataDir, variant.Name)
	if err != nil {
		return res, fmt.Errorf("open %s: %w", path, err)
	}
	if !exists {
		return res, nil // no articles: the rows are dropped
	}
	defer src.Close()
	numMid := make(map[int64]string, len(list))
	for start := 0; start < len(list); start += caseMergeLookupChunk {
		chunk := list[start:min(start+caseMergeLookupChunk, len(list))]
		args := make([]any, len(chunk))
		for i, n := range chunk {
			args[i] = n
		}
		if err := scanNumMids(src, "SELECT article_num, message_id FROM articles WHERE article_num IN ("+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+")", args, numMid); err != nil {
			return res, fmt.Errorf("read %s: %w", path, err)
		}
	}
	mids := make([]string, 0, len(numMid))
	for _, mid := range numMid {
		mids = append(mids, mid)
	}
	gdb, err := m.db.GetGroupDB(target.Name)
	if err != nil {
		return res, fmt.Errorf("open group database '%s': %w", target.Name, err)
	}
	tnums, err := lookupArticleNums(gdb.DB, mids)
	gdb.Return()
	if err != nil {
		return res, fmt.Errorf("read article numbers in '%s': %w", target.Name, err)
	}
	for n, mid := range numMid {
		if dst, ok := tnums[mid]; ok {
			res.dst[n] = dst
		}
	}
	return res, nil
}

// scanNumMids runs one query of article_num, message_id rows and adds them to out.
func scanNumMids(src *sql.DB, q string, args []any, out map[int64]string) error {
	rows, err := database.RetryableQuery(src, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n int64
		var mid string
		if err := rows.Scan(&n, &mid); err != nil {
			return err
		}
		out[n] = mid
	}
	return rows.Err()
}

// waitCaseHistory waits until the history writer has nothing pending and checks that it
// committed ops more updates than in before, without a new error. The writer flushes every
// BatchTimeout and gives up a failing flush itself, so the wait ends.
func waitCaseHistory(h caseHistory, before history.HistoryStats, ops int64) error {
	tick := time.NewTicker(caseMergeHistoryPoll)
	defer tick.Stop()
	for {
		s := h.GetStats()
		if s.Pending == 0 {
			if s.Errors != before.Errors {
				return fmt.Errorf("the history writer reported %d errors", s.Errors-before.Errors)
			}
			if got := s.TotalCommitted - before.TotalCommitted; got < ops {
				return fmt.Errorf("the history writer committed %d of %d updates", got, ops)
			}
			return nil
		}
		<-tick.C
	}
}

// caseDeleteCounts counts what deleteCaseVariantRows changed besides the newsgroups row.
type caseDeleteCounts struct {
	SectionsMoved, SectionsDropped int64 // section_groups rows renamed to the target / dropped (target already listed)
	Favorites                      int64 // user_favorite_groups rows moved to the target
	Spam, SpamFlags                int64 // spam / user_spam_flags rows copied to the target's article numbers
	PostQueue                      int64 // post_queue rows re-pointed to the target
}

// The statements of deleteCaseVariantRows. Every table of the main database that names a
// newsgroup (schema and migrations 0001-0040): newsgroups (the row), section_groups (by
// name), user_favorite_groups and post_queue (by id, ON DELETE CASCADE), spam and
// user_spam_flags (by id and article number, no foreign key), hierarchies (group_count of the
// top level, from newsgroups.hierarchy). group_routes and the peers/providers patterns are
// wildmat strings, not keys: they are not changed.
const (
	query_caseMergeVariantID       = `SELECT id FROM newsgroups WHERE name = ?`
	query_caseMergeMoveSections    = `UPDATE section_groups SET newsgroup_name = ? WHERE newsgroup_name = ? AND section_id NOT IN (SELECT section_id FROM section_groups WHERE newsgroup_name = ?)`
	query_caseMergeDeleteSections  = `DELETE FROM section_groups WHERE newsgroup_name = ?`
	query_caseMergeMoveFavorites   = `INSERT OR IGNORE INTO user_favorite_groups (user_id, newsgroup_id, position, created_at) SELECT user_id, ?, position, created_at FROM user_favorite_groups WHERE newsgroup_id = ?`
	query_caseMergeDeleteFavorites = `DELETE FROM user_favorite_groups WHERE newsgroup_id = ?`
	query_caseMergeSpamNums        = `SELECT DISTINCT article_num FROM spam WHERE newsgroup_id = ?`
	query_caseMergeCopySpam        = `INSERT OR IGNORE INTO spam (newsgroup_id, article_num) VALUES (?, ?)`
	query_caseMergeDeleteSpam      = `DELETE FROM spam WHERE newsgroup_id = ?`
	query_caseMergeSpamFlagNums    = `SELECT DISTINCT article_num FROM user_spam_flags WHERE newsgroup_id = ?`
	query_caseMergeCopySpamFlags   = `INSERT OR IGNORE INTO user_spam_flags (user_id, newsgroup_id, article_num, flagged_at) SELECT user_id, ?, ?, flagged_at FROM user_spam_flags WHERE newsgroup_id = ? AND article_num = ?`
	query_caseMergeDeleteSpamFlags = `DELETE FROM user_spam_flags WHERE newsgroup_id = ?`
	query_caseMergeMovePostQueue   = `UPDATE post_queue SET newsgroup_id = ? WHERE newsgroup_id = ?`
	query_caseMergeDeleteGroup     = `DELETE FROM newsgroups WHERE id = ?`
	// the statement of database.query_HierarchyRecount: one hierarchies row set to its real
	// number of active groups
	query_caseMergeHierarchyRecount = `INSERT INTO hierarchies (name, description, group_count, last_updated, created_at)
		VALUES (?, '', (SELECT COUNT(*) FROM newsgroups WHERE hierarchy = ? AND active = 1), CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		ON CONFLICT(name) DO UPDATE SET group_count = excluded.group_count, last_updated = CURRENT_TIMESTAMP`
)

// deleteCaseVariantRows removes the variant from the main database in one transaction: its
// section links and favorites move to the target (where the target is not listed already),
// its spam rows and user spam flags are copied to the target's article numbers (nums, from
// resolveFlaggedNums: rows of numbers that are no article of the variant are dropped), its
// post_queue rows are re-pointed to the target, then the newsgroups row goes and the hierarchy
// count of the variant's top level is recounted. It refuses when the variant's row is gone or
// has another id than planned, or when a spam row names a number nums was not built for (a row
// added since: re-run).
func deleteCaseVariantRows(mainDB *sql.DB, target, variant caseMember, nums caseNumMap) (caseDeleteCounts, error) {
	var cnt caseDeleteCounts
	err := database.RetryableTransactionExec(mainDB, func(tx *sql.Tx) error {
		cnt = caseDeleteCounts{} // the body runs again after a retryable error
		var id int64
		if err := tx.QueryRow(query_caseMergeVariantID, variant.Name).Scan(&id); err != nil {
			return fmt.Errorf("look up '%s': %w", variant.Name, err)
		}
		if id != variant.ID {
			return fmt.Errorf("'%s' has id %d now, planned %d", variant.Name, id, variant.ID)
		}
		var err error
		if cnt.SectionsMoved, err = execCount(tx, query_caseMergeMoveSections, target.Name, variant.Name, target.Name); err != nil {
			return fmt.Errorf("section_groups: %w", err)
		}
		if cnt.SectionsDropped, err = execCount(tx, query_caseMergeDeleteSections, variant.Name); err != nil {
			return fmt.Errorf("section_groups: %w", err)
		}
		if cnt.Favorites, err = execCount(tx, query_caseMergeMoveFavorites, target.ID, variant.ID); err != nil {
			return fmt.Errorf("user_favorite_groups: %w", err)
		}
		if _, err = execCount(tx, query_caseMergeDeleteFavorites, variant.ID); err != nil {
			return fmt.Errorf("user_favorite_groups: %w", err)
		}
		spamNums, err := queryNums(tx, query_caseMergeSpamNums, variant.ID)
		if err != nil {
			return fmt.Errorf("spam: %w", err)
		}
		for _, n := range spamNums {
			if !nums.asked[n] {
				return fmt.Errorf("spam: a row for article %d was added during the merge (re-run)", n)
			}
			if dst, ok := nums.dst[n]; ok {
				c, err := execCount(tx, query_caseMergeCopySpam, target.ID, dst)
				if err != nil {
					return fmt.Errorf("spam: %w", err)
				}
				cnt.Spam += c
			}
		}
		if _, err = execCount(tx, query_caseMergeDeleteSpam, variant.ID); err != nil {
			return fmt.Errorf("spam: %w", err)
		}
		flagNums, err := queryNums(tx, query_caseMergeSpamFlagNums, variant.ID)
		if err != nil {
			return fmt.Errorf("user_spam_flags: %w", err)
		}
		for _, n := range flagNums {
			if !nums.asked[n] {
				return fmt.Errorf("user_spam_flags: a row for article %d was added during the merge (re-run)", n)
			}
			if dst, ok := nums.dst[n]; ok {
				c, err := execCount(tx, query_caseMergeCopySpamFlags, target.ID, dst, variant.ID, n)
				if err != nil {
					return fmt.Errorf("user_spam_flags: %w", err)
				}
				cnt.SpamFlags += c
			}
		}
		if _, err = execCount(tx, query_caseMergeDeleteSpamFlags, variant.ID); err != nil {
			return fmt.Errorf("user_spam_flags: %w", err)
		}
		if cnt.PostQueue, err = execCount(tx, query_caseMergeMovePostQueue, target.ID, variant.ID); err != nil {
			return fmt.Errorf("post_queue: %w", err)
		}
		n, err := execCount(tx, query_caseMergeDeleteGroup, variant.ID)
		if err != nil {
			return fmt.Errorf("newsgroups: %w", err)
		}
		if n != 1 {
			return fmt.Errorf("newsgroups: %d rows deleted for id %d, want 1", n, variant.ID)
		}
		top := variant.Hierarchy
		if top == "" {
			top = database.ExtractHierarchyFromGroupName(variant.Name)
		}
		if top != "" {
			if _, err := tx.Exec(query_caseMergeHierarchyRecount, top, top); err != nil {
				return fmt.Errorf("hierarchies '%s': %w", top, err)
			}
		}
		return nil
	})
	return cnt, err
}

// execCount runs one statement in tx and returns the rows it changed.
func execCount(tx *sql.Tx, q string, args ...any) (int64, error) {
	res, err := tx.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// queryNums reads one integer column; the rows are closed before the caller's next statement.
func queryNums(tx *sql.Tx, q string, args ...any) ([]int64, error) {
	rows, err := tx.Query(q, args...)
	if err != nil {
		return nil, err
	}
	return scanNums(rows)
}

// queryNumsDB is queryNums outside a transaction (RetryableQuery).
func queryNumsDB(db *sql.DB, q string, args ...any) ([]int64, error) {
	rows, err := database.RetryableQuery(db, q, args...)
	if err != nil {
		return nil, err
	}
	return scanNums(rows)
}

// scanNums reads the integer column of rows and closes them.
func scanNums(rows *sql.Rows) ([]int64, error) {
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// removeGroupDBFiles removes the group database of name (the file, its -wal, -shm and
// -journal) and its db/<md5> directory when that is empty then.
func removeGroupDBFiles(dataDir, name string) error {
	path := database.GroupDBFile(dataDir, name)
	var errs []error
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	dir := filepath.Dir(path)
	if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 {
		if err := os.Remove(dir); err != nil {
			return err
		}
	}
	return nil
}

// openCaseMergeHistory opens the history index of dataDir when there is one (nil, nil
// without: nothing to update). The index maps a message-id to "groupID:articleNum" tokens,
// so the moved articles must be re-pointed.
func openCaseMergeHistory(dataDir string) (*history.History, error) {
	dir := filepath.Join(dataDir, "history")
	if _, err := os.Stat(filepath.Join(dir, "hashdb_0.sqlite3")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("[RECOVER] no history index in %s: nothing to update there", dir)
			return nil, nil
		}
		return nil, err
	}
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.HistoryDir = dir
	cfg.BatchTimeout = 50 // milliseconds: the merge waits for every flush
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		return nil, fmt.Errorf("open history index %s: %w", dir, err)
	}
	log.Printf("[RECOVER] history index %s: moved articles are re-pointed to their target", dir)
	return h, nil
}

// openCaseMergeProgress opens <dataDir>/progress.db when it is a file (nil, nil without one:
// NewProgressDB would create it).
func openCaseMergeProgress(dataDir string) (*database.ProgressDB, error) {
	path := filepath.Join(dataDir, "progress.db")
	st, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		log.Printf("[RECOVER] %s is not a file: fetch progress rows are not touched", path)
		return nil, nil
	}
	return database.NewProgressDB(dataDir)
}

// runCaseMergeDryRun is -merge-case-variants without -force: the plan, read with the main
// database and the group databases opened read-only. It never calls OpenDatabase, which
// migrates and initializes the main database; a main database with pending migrations is not
// read (exit code 1 with a note), nor is a missing one created; a cleanly closed database is
// read without creating side files (noSideFilesDSN). It returns the exit code.
func runCaseMergeDryRun(dataDir, groupArg string) int {
	path := database.MainDBFile(dataDir)
	st, err := os.Stat(path)
	if err != nil {
		log.Printf("[RECOVER] -merge-case-variants: main database: %v (nothing was changed)", err)
		return 1
	}
	if !st.Mode().IsRegular() {
		log.Printf("[RECOVER] -merge-case-variants: main database %s is not a file (nothing was changed)", path)
		return 1
	}
	mainDB, err := sql.Open("sqlite3", noSideFilesDSN(path))
	if err != nil {
		log.Printf("[RECOVER] -merge-case-variants: open %s: %v", path, err)
		return 1
	}
	defer mainDB.Close()
	pending, err := database.PendingMainMigrations(mainDB)
	if err != nil {
		log.Printf("[RECOVER] -merge-case-variants: read the migrations of %s: %v (nothing was changed)", path, err)
		return 1
	}
	if len(pending) > 0 {
		log.Printf("[RECOVER] -merge-case-variants: the main database %s has %d migrations pending (first %s); the dry run reads only a current schema and stops here (nothing was changed): any go-pugleaf tool of this version applies them on its next start, the merge with -force too",
			path, len(pending), pending[0])
		return 1
	}
	groups, err := readCaseMergeNewsgroups(mainDB)
	if err != nil {
		log.Printf("[RECOVER] -merge-case-variants: read newsgroups of %s: %v", path, err)
		return 1
	}
	printCaseMergePlan(planCaseMergeGroups(groups, dataDir, caseMergeMatcher(groupArg)))
	log.Printf("[RECOVER] -merge-case-variants: dry run, nothing was changed (merge with -force and an explicit -data)")
	return 0
}

// readCaseMergeNewsgroups reads id, name and hierarchy of every newsgroups row of mainDB.
func readCaseMergeNewsgroups(mainDB *sql.DB) ([]*models.Newsgroup, error) {
	rows, err := database.RetryableQuery(mainDB, `SELECT id, name, COALESCE(hierarchy, '') FROM newsgroups`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*models.Newsgroup
	for rows.Next() {
		g := &models.Newsgroup{}
		if err := rows.Scan(&g.ID, &g.Name, &g.Hierarchy); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// runCaseMergeMode is -merge-case-variants -force: the plan and the merge. It returns the exit
// code: 1 when the plan could not be made, a variant failed or was interrupted, or files of a
// merged variant were left.
func runCaseMergeMode(db *database.Database, dataDir, groupArg string, verbose bool) int {
	sets, err := planCaseMerge(db, dataDir, caseMergeMatcher(groupArg))
	if err != nil {
		log.Printf("[RECOVER] -merge-case-variants: %v", err)
		return 1
	}
	printCaseMergePlan(sets)
	if len(sets) == 0 {
		return 0
	}

	hist, err := openCaseMergeHistory(dataDir)
	if err != nil {
		log.Printf("[RECOVER] -merge-case-variants: %v (nothing was changed)", err)
		return 1
	}
	progress, err := openCaseMergeProgress(dataDir)
	if err != nil {
		log.Printf("[RECOVER] -merge-case-variants: progress.db: %v (nothing was changed)", err)
		if hist != nil {
			if cerr := hist.Close(); cerr != nil {
				log.Printf("[RECOVER] history close: %v", cerr)
			}
		}
		return 1
	}

	m := &caseMerger{db: db, dataDir: dataDir, verbose: verbose}
	if hist != nil {
		m.hist = hist
	}
	if progress != nil {
		m.progress = progress
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	tot := m.run(ctx, sets)
	stop()

	code := 0
	if hist != nil {
		hs := hist.GetStats()
		if err := hist.Close(); err != nil {
			log.Printf("[RECOVER] history close: %v", err)
			code = 1
		}
		log.Printf("[RECOVER] history index: %d adds, %d removes, %d committed, %d errors", hs.TotalAdds, hs.TotalRemoves, hs.TotalCommitted, hs.Errors)
	}
	if progress != nil {
		if err := progress.Close(); err != nil {
			log.Printf("[RECOVER] progress.db close: %v", err)
		}
	}
	log.Printf("[RECOVER] -merge-case-variants: %d names, %d variants: %d merged, %d failed and left in place, %d merged with files left; %d articles copied, %d already in their target",
		tot.Sets, tot.Variants, tot.Merged, tot.Failed, tot.Leftovers, tot.Copied, tot.Present)
	if m.backupDir != "" {
		log.Printf("[RECOVER] -merge-case-variants: backups in %s", m.backupDir)
	}
	if tot.Merged > 0 {
		log.Printf("[RECOVER] -merge-case-variants: restart the web server and the NNTP server so their caches drop the removed groups")
	}
	if tot.Interrupted {
		log.Printf("[RECOVER] -merge-case-variants: interrupted; run it again to merge the rest")
	}
	if tot.Failed > 0 || tot.Leftovers > 0 || tot.Interrupted {
		code = 1
	}
	return code
}
