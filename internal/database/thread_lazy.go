package database

import (
	"database/sql"
	"fmt"
	"log"
	"math"
	"strings"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/utils"
)

// thread_lazy.go: the lazy threader (plan lazy-threader). It threads the articles of a group
// that are in no thread yet, in article-number order and in chunks, and writes each chunk's
// threads rows, its new roots' thread_cache rows, the children it adds to existing thread_cache
// rows and the reply_count bumps in ONE transaction. It places articles with the rule the batch
// writer applies (threadPlacements, db_batch.go), so a chunk is threaded exactly as a batch of
// the same articles would have been.
//
// The mark is the threads table itself, not a stored value: an article is threaded when it has
// a threads row (child_article = its number), and a chunk's rows commit together with its
// caches and reply counts, so a run that stops anywhere resumes at the first article without a
// row and nothing lives only in memory. No migration, and nothing to reset after recover-db
// -rebuild-threads or -reorder-by-datesent: they rewrite the threads table, and with it the
// mark. ThreadMark (the highest threaded article number) is where a group that is threaded in
// article order stands.
//
// Two callers:
//   - recover-db -thread-pending threads the articles a -no-threading fetch or import stored,
//     starting at 0, so it also finds unthreaded articles below already threaded ones (a
//     -no-threading run followed by a threaded one). It may run while a -no-threading writer
//     keeps adding articles to the same group: that writer writes no threads rows, and SQLite
//     serializes the two writers. Not while a writer that threads inline writes the group:
//     both could thread the same new article, and the threads table would get two rows for it.
//   - the batch writer with DBConfig.LazyThreadChunk > 0 (processNewsgroupBatch) skips the
//     inline threading of each batch and calls this from ThreadMark on, once the group's
//     backlog reaches a chunk or its queue is empty.
//
// Limits, the same as for inline threading across batches: an article threaded before its
// parent (a parent with a higher number, in a later chunk) becomes a root and stays one (no
// re-parenting; recover-db -rebuild-threads merges them). An article that was already threaded
// is never touched again.

// LazyThreadDefaultChunk is the chunk size (articles per transaction) recover-db
// -thread-pending uses by default.
const LazyThreadDefaultChunk = 10000

// applyLazyThreadSetting sets DBConfig.LazyThreadChunk from the admin setting LazyThreading
// (config.CFG_KEY_LAZY_THREADING): "true" = LazyThreadDefaultChunk, missing or anything else =
// 0 (off). OpenDatabase calls it once, so a change applies after a restart. A value the caller
// already set (> 0) wins.
func (db *Database) applyLazyThreadSetting() error {
	if db.dbconfig.LazyThreadChunk > 0 {
		return nil
	}
	on, err := db.GetConfigBool(config.CFG_KEY_LAZY_THREADING)
	if err != nil {
		return fmt.Errorf("failed to get %s config: %w", config.CFG_KEY_LAZY_THREADING, err)
	}
	if on {
		db.dbconfig.LazyThreadChunk = LazyThreadDefaultChunk
		log.Printf("[THR-LAZY] lazy threading on (admin setting %s): chunks of %d articles", config.CFG_KEY_LAZY_THREADING, LazyThreadDefaultChunk)
	}
	return nil
}

// query_threadMark reads the highest threaded article number; idx_threads_child serves the MAX.
const query_threadMark = `SELECT COALESCE(MAX(child_article), 0) FROM threads`

// query_threadPendingNums finds the next chunk of unthreaded articles. It runs outside the
// chunk's transaction: in a group that is mostly threaded it may walk many rows before it finds
// a chunk, and a WAL read blocks no writer.
const query_threadPendingNums = `SELECT a.article_num FROM articles a WHERE a.article_num > ? AND a.article_num <= ? AND NOT EXISTS (SELECT 1 FROM threads t WHERE t.child_article = a.article_num) ORDER BY a.article_num LIMIT ?`

// query_threadPendingRows reads the chunk inside its transaction, bounded by the range the
// pre-scan found and by the chunk size (articles that became pending in between, e.g. the
// replies of a root expire-news removed, wait for the next chunk), and again only the articles
// without a threads row: another writer may have threaded some of them in between. A
// message_id longer than threadPendingMaxRefLen bytes reads as empty (no reference the threader
// keeps can match it), so a chunk never holds an oversized id; the article itself is threaded
// by its own references as usual.
const query_threadPendingRows = `SELECT a.article_num, CASE WHEN length(CAST(a.message_id AS BLOB)) <= ? THEN a.message_id ELSE '' END, a."references", a.date_sent FROM articles a WHERE a.article_num BETWEEN ? AND ? AND NOT EXISTS (SELECT 1 FROM threads t WHERE t.child_article = a.article_num) ORDER BY a.article_num LIMIT ?`

// query_threadPendingRootCache creates a new root's thread_cache row, the row
// InitializeThreadCache writes for a root of the batch writer.
const query_threadPendingRootCache = `INSERT INTO thread_cache (thread_root, root_date, message_count, child_articles, last_child_number, last_activity) VALUES (?, ?, 1, '', ?, ?)
	ON CONFLICT(thread_root) DO UPDATE SET root_date = excluded.root_date, last_child_number = excluded.last_child_number, last_activity = excluded.last_activity`

// query_threadPendingReplyCount sets an article's reply_count to its direct replies in the
// threads table, and writes the row only when that changes. It is not a bump: an article that
// is pending again kept the count of a thread it was in before (expire-news deletes the threads
// rows of an expired root's whole thread, its surviving replies keep their counts), so a bump
// on top of that would count its replies twice.
const query_threadPendingReplyCount = `UPDATE articles SET reply_count = (SELECT COUNT(*) FROM threads WHERE parent_article = ?) WHERE article_num = ? AND reply_count != (SELECT COUNT(*) FROM threads WHERE parent_article = ?)`

// query_threadPendingLock is the first statement of the chunk's transaction. No row has id 0, so it
// changes nothing, but as a write statement it takes the write lock, and it waits for it
// (busy_timeout). A transaction that reads first and writes later is refused at once when another
// writer committed in between, and the whole chunk would be read again.
const query_threadPendingLock = `UPDATE threads SET depth = depth WHERE id = 0`

// ThreadMark returns the highest article number of the group that is in a thread (0: none).
func (db *Database) ThreadMark(groupDB *GroupDB) (int64, error) {
	var mark int64
	if err := RetryableQueryRowScan(groupDB.DB, query_threadMark, nil, &mark); err != nil {
		return 0, fmt.Errorf("thread mark of '%s': %w", groupDB.Newsgroup, err)
	}
	return mark, nil
}

// ThreadPendingArticles threads every article of groupDB numbered above after (and up to upTo;
// upTo <= 0: no upper bound) that is in no thread yet, chunk articles per transaction
// (chunk <= 0: LazyThreadDefaultChunk), and returns how many it threaded. The batch writer
// passes its batch's highest number, so another process that keeps adding pending articles
// cannot keep it here. Once the database shuts down it stops after a chunk, never before the first
// one, and only when a chunk or more may be left: the batches written during the stop get their
// threads too. What it committed stays, the next call goes on from there.
func (db *Database) ThreadPendingArticles(groupDB *GroupDB, after, upTo int64, chunk int) (int64, error) {
	if chunk <= 0 {
		chunk = LazyThreadDefaultChunk
	}
	if upTo <= 0 {
		upTo = math.MaxInt64
	}
	var threaded int64
	cursor := after
	for {
		lo, hi, err := threadPendingRange(groupDB, cursor, upTo, chunk)
		if err != nil {
			return threaded, err
		}
		if lo == 0 {
			return threaded, nil
		}
		n, last, err := db.threadPendingChunk(groupDB, lo, hi, chunk)
		if err != nil {
			return threaded, err
		}
		threaded += n
		cursor = last
		if upTo-cursor >= int64(chunk) && db.IsDBshutdown() {
			return threaded, fmt.Errorf("lazy threading of '%s' stopped by shutdown after %d articles", groupDB.Newsgroup, threaded)
		}
	}
}

// ThreadPendingGroup is recover-db -thread-pending for one newsgroup: it threads every article
// of the group that is in no thread yet (ThreadPendingArticles from 0). A group without a
// database file is skipped (missing = true), never created.
func (db *Database) ThreadPendingGroup(newsgroup string, chunk int) (threaded int64, missing bool, err error) {
	if !db.groupDBFileExists(newsgroup) {
		return 0, true, nil
	}
	groupDB, err := db.GetGroupDB(newsgroup)
	if err != nil {
		return 0, false, fmt.Errorf("open group database of '%s': %w", newsgroup, err)
	}
	defer groupDB.Return()
	threaded, err = db.ThreadPendingArticles(groupDB, 0, 0, chunk)
	return threaded, false, err
}

// threadPendingRange returns the first and the last article number of the next chunk of
// unthreaded articles above after and up to upTo (0, 0: none left).
func threadPendingRange(groupDB *GroupDB, after, upTo int64, chunk int) (lo, hi int64, err error) {
	rows, err := RetryableQuery(groupDB.DB, query_threadPendingNums, after, upTo, chunk)
	if err != nil {
		return 0, 0, fmt.Errorf("find unthreaded articles of '%s': %w", groupDB.Newsgroup, err)
	}
	defer rows.Close()
	for rows.Next() {
		var num int64
		if err := rows.Scan(&num); err != nil {
			return 0, 0, fmt.Errorf("scan unthreaded article of '%s': %w", groupDB.Newsgroup, err)
		}
		if lo == 0 {
			lo = num
		}
		hi = num
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("find unthreaded articles of '%s': %w", groupDB.Newsgroup, err)
	}
	return lo, hi, nil
}

// threadPendingChunk threads the first chunk unthreaded articles numbered lo..hi in one
// transaction and tells the memory thread cache after the commit. last is the highest article
// number it read (hi when it read none): the caller goes on above it.
func (db *Database) threadPendingChunk(groupDB *GroupDB, lo, hi int64, chunk int) (placed, last int64, err error) {
	var memUpdates []memThreadCacheUpdate
	err = RetryableTransactionExec(groupDB.DB, func(tx *sql.Tx) error {
		// Re-run from the top on a retryable failure: nothing of an earlier attempt counts.
		placed, last, memUpdates = 0, hi, nil
		if _, err := tx.Exec(query_threadPendingLock); err != nil {
			return fmt.Errorf("take the write lock: %w", err)
		}
		candidates, err := db.threadPendingCandidates(tx, lo, hi, chunk)
		if err != nil || len(candidates) == 0 {
			return err
		}
		last = candidates[len(candidates)-1].articleNum // read in article order, before the sort
		sortThreadIntakeCandidates(candidates)
		plan, err := threadPlacements(groupDB.Newsgroup, tx, candidates)
		if err != nil {
			return err
		}
		if err := insertThreadIntakeRows(tx, plan.roots, plan.replies); err != nil {
			return err
		}
		// Roots before replies: applyThreadCacheUpdatesTx appends a reply to its root's row
		// and would otherwise create that row from the reply's own date.
		if len(plan.roots) > 0 {
			stmt, err := tx.Prepare(query_threadPendingRootCache)
			if err != nil {
				return fmt.Errorf("prepare root thread_cache insert: %w", err)
			}
			defer stmt.Close()
			for _, row := range plan.roots {
				date := row.dateSent.UTC().Format(threadRebuildDateFormat)
				if _, err := stmt.Exec(row.articleNum, date, row.articleNum, date); err != nil {
					return fmt.Errorf("thread_cache row of root %d: %w", row.articleNum, err)
				}
			}
		}
		if len(plan.replies) > 0 {
			updates := make(map[int64][]threadCacheUpdateData, len(plan.replies))
			for _, row := range plan.replies {
				updates[row.root] = append(updates[row.root], threadCacheUpdateData{childArticleNum: row.articleNum, childDate: row.dateSent})
			}
			memUpdates, err = applyThreadCacheUpdatesTx(tx, groupDB.Newsgroup, updates, db.MemThreadCache != nil)
			if err != nil {
				return err
			}
		}
		// reply_count of the chunk's articles (a stale count from an earlier thread) and of the
		// parents its replies were placed under, recomputed from the threads rows written above.
		stmt, err := tx.Prepare(query_threadPendingReplyCount)
		if err != nil {
			return fmt.Errorf("prepare reply_count update: %w", err)
		}
		defer stmt.Close()
		recount := make(map[int64]struct{}, len(candidates)+len(plan.replies))
		for _, c := range candidates {
			recount[c.articleNum] = struct{}{}
		}
		for _, row := range plan.replies {
			recount[row.parent] = struct{}{}
		}
		for num := range recount {
			if _, err := stmt.Exec(num, num, num); err != nil {
				return fmt.Errorf("reply_count of article %d: %w", num, err)
			}
		}
		placed = int64(len(plan.roots) + len(plan.replies))
		return nil
	})
	if err != nil {
		return 0, 0, fmt.Errorf("lazy threading of '%s' articles %d-%d: %w", groupDB.Newsgroup, lo, hi, err)
	}
	if db.MemThreadCache != nil {
		for _, mem := range memUpdates {
			db.MemThreadCache.UpdateThreadMetadata(groupDB.Newsgroup, mem.threadRoot, mem.messageCount, mem.lastActivity, mem.children)
		}
	}
	return placed, last, nil
}

// threadPendingCandidates reads at most limit unthreaded articles numbered lo..hi inside tx, with the
// fields the placement rule needs. References are split as intake splits them
// (utils.ParseReferences, every token) and cut to the nearest-references window of the
// placement rule (threadPendingRefs), so the rule sees the same tokens; a date_sent that cannot be read becomes the zero time, as in the rebuild.
func (db *Database) threadPendingCandidates(tx *sql.Tx, lo, hi int64, limit int) ([]threadIntakeCandidate, error) {
	rows, err := tx.Query(query_threadPendingRows, threadPendingMaxRefLen, lo, hi, limit)
	if err != nil {
		return nil, fmt.Errorf("read articles %d-%d: %w", lo, hi, err)
	}
	defer rows.Close()
	var out []threadIntakeCandidate
	for rows.Next() {
		var c threadIntakeCandidate
		var refs sql.NullString
		var dateSent interface{}
		if err := rows.Scan(&c.articleNum, &c.messageID, &refs, &dateSent); err != nil {
			return nil, fmt.Errorf("scan article: %w", err)
		}
		c.refs = threadPendingRefs(refs.String)
		c.dateSent, _ = threadRebuildDate(dateSent)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read articles %d-%d: %w", lo, hi, err)
	}
	return out, nil
}

// threadPendingMaxRefLen is the longest reference token the lazy threader keeps: a message-id
// is at most 250 octets (RFC 5536 3.1.3), so a longer token matches no article.
const threadPendingMaxRefLen = 250

// threadPendingRefs splits a stored References header as intake does (utils.ParseReferences)
// and keeps only the nearest threadIntakeMaxRefs tokens, the only ones threadPlacements looks
// at, each copied: a chunk holds the references of all its articles at once, and a slice of the
// whole header (or a token sharing its string) would keep a huge header alive for the chunk.
// Tokens longer than threadPendingMaxRefLen are dropped, so a chunk keeps at most
// threadIntakeMaxRefs * threadPendingMaxRefLen bytes of references per article.
func threadPendingRefs(header string) []string {
	all := utils.ParseReferences(header)
	if len(all) > threadIntakeMaxRefs {
		all = all[len(all)-threadIntakeMaxRefs:]
	}
	refs := make([]string, 0, len(all))
	for _, ref := range all {
		if len(ref) <= threadPendingMaxRefLen {
			refs = append(refs, strings.Clone(ref))
		}
	}
	return refs
}

// lazyThreadBatch is the batch writer's PHASE 2 with DBConfig.LazyThreadChunk > 0: instead of
// threading the batch it threads the group's backlog above ThreadMark, once that backlog has
// reached a chunk (maxArticleNum is the batch's highest new number) or the group's queue is
// empty (drained), and only up to maxArticleNum: pending articles another process adds above it
// wait for a later batch. Failures are logged, not returned, as for inline threading (E6): the
// articles are committed, and the next call or recover-db -thread-pending picks them up.
func (sq *SQ3batch) lazyThreadBatch(groupDB *GroupDB, maxArticleNum int64, drained bool) {
	chunk := sq.db.dbconfig.LazyThreadChunk
	mark, err := sq.db.ThreadMark(groupDB)
	if err != nil {
		log.Printf("[THR-LAZY] %v", err)
		return
	}
	if maxArticleNum == 0 && drained {
		// only stored duplicates in the last batch: the articles of the batches before it wait
		if err := RetryableQueryRowScan(groupDB.DB, "SELECT COALESCE(MAX(article_num), 0) FROM articles", nil, &maxArticleNum); err != nil {
			log.Printf("[THR-LAZY] group '%s': highest article number: %v", groupDB.Newsgroup, err)
			return
		}
	}
	if maxArticleNum <= mark || (!drained && maxArticleNum-mark < int64(chunk)) {
		return
	}
	threaded, err := sq.db.ThreadPendingArticles(groupDB, mark, maxArticleNum, chunk)
	if err != nil {
		log.Printf("[THR-LAZY] group '%s': threaded %d articles, then: %v", groupDB.Newsgroup, threaded, err)
		return
	}
	if threaded > 0 {
		log.Printf("[THR-LAZY] group '%s': threaded %d articles above %d", groupDB.Newsgroup, threaded, mark)
	}
}
