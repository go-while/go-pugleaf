package main

// -merge-case-variants: newsgroups whose names differ only in case (NET.general, Net.General,
// net.general) are merged into the lowercase spelling. Without -force it lists them; with
// -force, per variant: copy its articles into the target (message-ids the target has are
// skipped), re-point its history entries, rebuild the target's threads, move its section,
// favorite and post_queue rows to the target, remove its database files and its newsgroups
// row. Every step can run again, so after a crash the operator runs it again.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// findCaseVariants returns lowercase name -> its spellings, for every name -group (groupArg:
// "$all", "prefix*" or a name, compared lowercased) selects that more than one newsgroup has.
func findCaseVariants(groups []*models.Newsgroup, groupArg string) map[string][]*models.Newsgroup {
	arg := strings.ToLower(strings.TrimSpace(groupArg))
	match := func(lower string) bool {
		if arg == "" || arg == "$all" {
			return true
		}
		if strings.HasSuffix(arg, "*") {
			return strings.HasPrefix(lower, strings.TrimSuffix(arg, "*"))
		}
		return lower == arg
	}
	sets := make(map[string][]*models.Newsgroup)
	for _, g := range groups {
		if lower := strings.ToLower(g.Name); match(lower) {
			sets[lower] = append(sets[lower], g)
		}
	}
	for lower, spellings := range sets {
		if len(spellings) < 2 {
			delete(sets, lower)
		}
	}
	return sets
}

// runCaseMergeMode lists the case variants and, with force, merges each into its lowercase
// spelling. It returns the exit code.
func runCaseMergeMode(db *database.Database, dataDir, groupArg string, force, verbose bool) int {
	groups, err := db.MainDBGetAllNewsgroups()
	if err != nil {
		log.Printf("[RECOVER] -merge-case-variants: %v", err)
		return 1
	}
	sets := findCaseVariants(groups, groupArg)
	lowers := make([]string, 0, len(sets))
	for lower := range sets {
		lowers = append(lowers, lower)
	}
	sort.Strings(lowers)
	var variants, articles, created int64
	for _, lower := range lowers {
		target, names := "", []string{}
		for _, g := range sets[lower] {
			if g.Name == lower {
				target = fmt.Sprintf("%s (%d articles, active %v)", lower, g.MessageCount, g.Active)
				continue
			}
			variants, articles = variants+1, articles+g.MessageCount
			names = append(names, fmt.Sprintf("%s (%d, active %v)", g.Name, g.MessageCount, g.Active))
		}
		if target == "" {
			target, created = lower+" (would be created)", created+1
		}
		log.Printf("[RECOVER] %s <- %s", target, strings.Join(names, ", "))
	}
	log.Printf("[RECOVER] -merge-case-variants: %d names with more than one spelling: %d variants with %d articles (newsgroups.message_count) to merge, %d targets to create",
		len(lowers), variants, articles, created)
	if !force {
		log.Printf("[RECOVER] -merge-case-variants: dry run: no group was merged, created or removed and no group database was opened; -force merges (snapshot first, stop every writer)")
		return 0
	}
	if len(lowers) == 0 {
		return 0
	}
	histDir := filepath.Join(dataDir, "history")
	// a history index exists when VERSION (v3) or any of the 16 v2 files does (as the history
	// backend decides); only a history that is really absent is skipped: a probe that fails
	// otherwise (no permission, I/O error) would merge without updating the index and leave its
	// entries pointing at the removed variants; refused before any group database is opened
	probes := []string{history.V3VersionFile}
	for i := 0; i < 16; i++ {
		probes = append(probes, history.V2FileName(i))
	}
	remote, err := db.HistoryRemote()
	if err != nil {
		log.Printf("[RECOVER] history settings: %v", err)
		return 1
	}
	haveHistory := remote.Address != ""
	if haveHistory {
		probes = nil
	}
	for _, name := range probes {
		_, perr := os.Stat(filepath.Join(histDir, name))
		switch {
		case perr == nil:
			haveHistory = true
		case !errors.Is(perr, os.ErrNotExist):
			log.Printf("[RECOVER] -merge-case-variants: cannot check the history index in %s: %v: refused, nothing was changed", histDir, perr)
			return 1
		}
	}
	// the merge removes a variant's file and with it the history trims expire-news scheduled
	// there: refuse before any change while one is pending
	refused := false
	for _, lower := range lowers {
		for _, v := range sets[lower] {
			if v.Name == lower {
				continue
			}
			n, err := pendingHistoryTrims(db, dataDir, v.Name)
			if err != nil {
				log.Printf("[RECOVER] '%s': check pending history trims: %v", v.Name, err)
				return 1
			}
			if n > 0 {
				log.Printf("[RECOVER] '%s' has %d pending history trims: run expire-news -trim-history after their 24-hour hold, then merge again", v.Name, n)
				refused = true
			}
		}
	}
	if refused {
		log.Printf("[RECOVER] -merge-case-variants: refused, nothing was changed")
		return 1
	}

	var hist *history.History
	var before history.HistoryStats
	if haveHistory {
		history.ENABLE_HISTORY = true
		cfg := history.DefaultConfig()
		cfg.HistoryDir = histDir
		cfg.Remote = remote
		if hist, err = history.NewHistory(cfg, nil); err != nil {
			log.Printf("[RECOVER] open history %s: %v", histDir, err)
			return 1
		}
		before = hist.GetStats()
	}
	// copy every variant first and close the history (that flushes its writes), so no
	// variant is deleted before its articles and history entries are in the target
	for _, lower := range lowers {
		if err := copyCaseVariants(db, dataDir, lower, sets[lower], hist, verbose); err != nil {
			log.Printf("[RECOVER] %s: %v (run it again)", lower, err)
			if hist != nil {
				if cerr := hist.Close(); cerr != nil {
					log.Printf("[RECOVER] close history: %v", cerr)
				}
			}
			return 1
		}
	}
	if hist != nil {
		// Close returns write errors only in admission mode; a dropped op is missing from the
		// committed counter
		err := hist.Close()
		after := hist.GetStats()
		queued := after.TotalAdds + after.TotalRemoves - before.TotalAdds - before.TotalRemoves
		if committed := after.TotalCommitted - before.TotalCommitted; err == nil && committed != queued {
			err = fmt.Errorf("%d of %d ops committed", committed, queued)
		}
		if err != nil {
			log.Printf("[RECOVER] history: %v; nothing was removed (run it again)", err)
			return 1
		}
	}
	for _, lower := range lowers {
		target, err := db.MainDBGetNewsgroup(lower)
		if err != nil {
			log.Printf("[RECOVER] %s: %v (run it again)", lower, err)
			return 1
		}
		for _, v := range sets[lower] {
			if v.Name == lower {
				continue
			}
			if err := removeCaseVariant(db, dataDir, target, v); err != nil {
				log.Printf("[RECOVER] remove '%s': %v (run it again)", v.Name, err)
				return 1
			}
			log.Printf("[RECOVER] '%s' merged into '%s' and removed", v.Name, lower)
		}
	}
	log.Printf("[RECOVER] -merge-case-variants: done; start the stopped writers again (web server, NNTP server, fetcher, importers)")
	return 0
}

// pendingHistoryTrims counts the rows of expire_history_pending in the group file of name
// (0 without a file or table).
func pendingHistoryTrims(db *database.Database, dataDir, name string) (int64, error) {
	if _, err := os.Stat(database.GroupDBFile(dataDir, name)); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	gdb, err := db.GetGroupDB(name)
	if err != nil {
		return 0, err
	}
	// close it again: the variant's file is removed later, so no cache entry outlives the check
	defer func() {
		if cerr := db.ForceCloseGroupDB(gdb); cerr != nil {
			log.Printf("[RECOVER] '%s': close: %v", name, cerr)
		}
	}()
	var n int64
	err = database.RetryableQueryRowScan(gdb.DB, `SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name = 'expire_history_pending'`, nil, &n)
	if err != nil || n == 0 {
		return 0, err
	}
	err = database.RetryableQueryRowScan(gdb.DB, `SELECT COUNT(*) FROM expire_history_pending`, nil, &n)
	return n, err
}

// copyCaseVariants creates the lowercase group lower when it is missing, copies the articles
// of every other spelling into it, rebuilds its threads and sets its counters.
func copyCaseVariants(db *database.Database, dataDir, lower string, spellings []*models.Newsgroup, hist *history.History, verbose bool) error {
	tmpl := spellings[0] // the settings of the target: an active spelling, if there is one
	for _, s := range spellings {
		if s.Active {
			tmpl = s
			break
		}
	}
	target, err := db.MainDBGetNewsgroup(lower)
	if err != nil {
		g := *tmpl
		g.ID, g.Name, g.Hierarchy, g.MessageCount, g.LastArticle, g.HighWater, g.LowWater = 0, lower, "", 0, 0, 0, 1
		if err := db.InsertNewsgroup(&g); err != nil {
			return fmt.Errorf("create '%s': %w", lower, err)
		}
		if target, err = db.MainDBGetNewsgroup(lower); err != nil {
			return err
		}
	}
	tgdb, err := db.GetGroupDB(lower)
	if err != nil {
		return err
	}
	defer tgdb.Return()
	for _, v := range spellings {
		if v.Name == lower {
			continue
		}
		n, err := copyCaseVariant(db, dataDir, tgdb, target.ID, v, hist)
		if err != nil {
			return fmt.Errorf("copy '%s': %w", v.Name, err)
		}
		log.Printf("[RECOVER] '%s' -> '%s': %d articles copied", v.Name, lower, n)
	}
	if _, err := db.RebuildThreadsFromScratch(lower, verbose, nil); err != nil {
		return fmt.Errorf("rebuild threads: %w", err)
	}
	if !target.Active && tmpl.Active { // the group stays listed when any spelling was active
		if err := db.UpdateNewsgroupActive(lower, true); err != nil {
			return err
		}
		if err := db.UpdateNewsgroupStatus(lower, tmpl.Status); err != nil {
			return err
		}
	}
	var count, last, high int64
	if err := database.RetryableQueryRowScan(tgdb.DB, `SELECT COUNT(*), COALESCE(MAX(article_num), 0),
		MAX(COALESCE(MAX(article_num), 0), COALESCE((SELECT last_num FROM article_num_seq WHERE id = 1), 0)) FROM articles`, nil, &count, &last, &high); err != nil {
		return err
	}
	_, err = database.RetryableExec(db.GetMainDB(), `UPDATE newsgroups SET message_count = ?, last_article = ?, high_water = ? WHERE id = ?`, count, last, high, target.ID)
	return err
}

// copyCaseVariant attaches the database of v to a connection of the target and inserts the
// articles the target does not have, numbered after the target's highest number ever used
// (article_num_seq). With a history index every article of v is re-pointed to the target.
func copyCaseVariant(db *database.Database, dataDir string, tgdb *database.GroupDB, targetID int64, v *models.Newsgroup, hist *history.History) (int64, error) {
	vgdb, err := db.GetGroupDB(v.Name) // migrates it to the schema of the target
	if err != nil {
		return 0, err
	}
	if err := db.ForceCloseGroupDB(vgdb); err != nil {
		return 0, err
	}
	ctx := context.Background()
	conn, err := tgdb.DB.Conn(ctx) // ATTACH holds for one connection only
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS v`, database.GroupDBFile(dataDir, v.Name)); err != nil {
		return 0, err
	}
	defer func() {
		if _, err := conn.ExecContext(ctx, `DETACH DATABASE v`); err != nil {
			log.Printf("[RECOVER] detach '%s': %v", v.Name, err)
			_ = conn.Raw(func(any) error { return driver.ErrBadConn }) // discarded, never pooled attached
		}
	}()
	cols, err := articleColumns(ctx, conn)
	if err != nil {
		return 0, err
	}
	list := strings.Join(cols, ", ")
	// target rows without a body (overview only) get the variant's complete row, number kept
	err = caseChunks(ctx, conn, `SELECT x.article_num FROM main.articles x JOIN v.articles a ON a.message_id = x.message_id
		WHERE COALESCE(x.body_text, '') = '' AND COALESCE(a.body_text, '') != ''%s ORDER BY x.article_num`, func(tx *sql.Tx, nums []int64) error {
		for _, num := range nums {
			if _, err := tx.ExecContext(ctx, `UPDATE main.articles SET (`+list+`) = (SELECT `+list+` FROM v.articles a WHERE a.message_id = articles.message_id) WHERE article_num = ?`, num); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	var n int64
	err = caseChunks(ctx, conn, `SELECT x.article_num FROM v.articles x
		WHERE NOT EXISTS (SELECT 1 FROM main.articles t WHERE t.message_id = x.message_id)%s ORDER BY x.article_num`, func(tx *sql.Tx, nums []int64) error {
		var base int64 // numbered after the highest number the target ever used
		if err := tx.QueryRowContext(ctx, `SELECT MAX(COALESCE((SELECT last_num FROM article_num_seq WHERE id = 1), 0), COALESCE((SELECT MAX(article_num) FROM articles), 0))`).Scan(&base); err != nil {
			return err
		}
		for i, num := range nums {
			if _, err := tx.ExecContext(ctx, `INSERT INTO main.articles (article_num, `+list+`) SELECT ?, `+list+` FROM v.articles WHERE article_num = ?`, base+int64(i)+1, num); err != nil {
				return err
			}
		}
		n += int64(len(nums))
		return nil
	})
	if err != nil || hist == nil {
		return n, err
	}
	hrows, err := conn.QueryContext(ctx, `SELECT a.message_id, a.article_num, t.article_num FROM v.articles a JOIN main.articles t ON t.message_id = a.message_id`)
	if err != nil {
		return n, err
	}
	defer hrows.Close()
	for hrows.Next() {
		var mid string
		var vnum, tnum int64
		if err := hrows.Scan(&mid, &vnum, &tnum); err != nil {
			return n, err
		}
		hist.AddArticleAt(mid, targetID, tnum)
		hist.RemoveArticleAt(mid, v.ID, vnum)
	}
	return n, hrows.Err()
}

// caseChunks runs query (its %s takes the article_num bound of the next batch) for batches of
// up to 5000 article numbers and hands each batch to do in a transaction of its own.
func caseChunks(ctx context.Context, conn *sql.Conn, query string, do func(tx *sql.Tx, nums []int64) error) error {
	bound, args := "", []any{}
	for {
		var nums []int64
		rows, err := conn.QueryContext(ctx, fmt.Sprintf(query, bound)+" LIMIT 5000", args...)
		for err == nil && rows.Next() {
			var n int64
			err = rows.Scan(&n)
			nums = append(nums, n)
		}
		if rows != nil {
			err = errors.Join(err, rows.Err(), rows.Close())
		}
		if err != nil || len(nums) == 0 {
			return err
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err := do(tx, nums); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		bound, args = " AND x.article_num > ?", []any{nums[len(nums)-1]}
	}
}

// articleColumns returns the quoted columns of the target's articles table but article_num.
func articleColumns(ctx context.Context, conn *sql.Conn) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM pragma_table_info('articles') WHERE name != 'article_num'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		cols = append(cols, `"`+c+`"`)
	}
	return cols, rows.Err()
}

// removeCaseVariant moves the section, favorite and post_queue rows of v to target, removes
// its database files and deletes its newsgroups row (DeleteNewsgroup also drops its spam and
// user spam flag rows; the spam counters went along with the articles).
func removeCaseVariant(db *database.Database, dataDir string, target, v *models.Newsgroup) error {
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE OR IGNORE section_groups SET newsgroup_name = ? WHERE newsgroup_name = ?`, []any{target.Name, v.Name}},
		{`UPDATE OR IGNORE user_favorite_groups SET newsgroup_id = ? WHERE newsgroup_id = ?`, []any{target.ID, v.ID}},
		{`UPDATE post_queue SET newsgroup_id = ? WHERE newsgroup_id = ?`, []any{target.ID, v.ID}},
	} {
		if _, err := database.RetryableExec(db.GetMainDB(), q.sql, q.args...); err != nil {
			return err
		}
	}
	path := database.GroupDBFile(dataDir, v.Name)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	_ = os.Remove(filepath.Dir(path)) // the db/<md5> directory, when it is empty now
	if err := db.UpdateNewsgroupActive(v.Name, false); err != nil {
		return err
	}
	if ok, err := db.DeleteNewsgroup(v.Name); err != nil || !ok {
		return fmt.Errorf("delete newsgroups row: deleted %v, %v", ok, err)
	}
	return nil
}
