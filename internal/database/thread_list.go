package database

// Read-only queries behind the Thunderbird-style thread list of the web reader (plan
// web-redesign, "Thread list (no DB writes during GET)"). Unlike BuildThreadTree, nothing
// here writes to the group database (no cached_trees/tree_stats rows), every query is bounded
// by a limit, a clamped offset or a chunked IN list, and each one is served by an index
// (thread_list_test.go asserts the query plans).
//
// Groups imported with -no-threading have empty or partial threads/thread_cache tables:
// the thread queries then return empty results, not errors, and the reader falls back to the
// date-sorted flat list (GetOverviewsByDatePage).

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

// Sorts of GetThreadRootsPage (whole-group sorts, each backed by a thread_cache index).
const (
	ThreadSortActivity = "activity" // thread_cache.last_activity (idx_thread_cache_last_activity)
	ThreadSortReplies  = "replies"  // thread_cache.message_count (idx_thread_cache_message_count)
)

// Limits of the thread list queries.
const (
	// ThreadRootsDefaultLimit is the page size GetThreadRootsPage uses for a limit < 1.
	ThreadRootsDefaultLimit = 50
	// ThreadRootsMaxLimit caps the roots of one GetThreadRootsPage call.
	ThreadRootsMaxLimit = 500
	// ThreadRootsMaxOffset caps the OFFSET of GetThreadRootsPage: every skipped root costs
	// one index step and one articles lookup (hidden roots are filtered in the query).
	ThreadRootsMaxOffset = 50_000
	// ThreadChildListDefaultMaxLen is the child_articles length (bytes) GetThreadChildLists
	// uses for a maxLen < 1: about 2000 replies of 7-8 digit article numbers.
	ThreadChildListDefaultMaxLen = 16 * 1024
	// OverviewsByNumsChunk is the size of one IN list of GetOverviewsByArticleNums and
	// GetThreadChildLists (well below SQLite's variable limit).
	OverviewsByNumsChunk = 500
	// OverviewsByNumsMax caps the article numbers of one GetOverviewsByArticleNums call.
	OverviewsByNumsMax = 10_000
	// DatePageDefaultLimit is the page size GetOverviewsByDatePage uses for a limit < 1.
	DatePageDefaultLimit = 100
	// DatePageMaxLimit caps the rows of one GetOverviewsByDatePage call.
	DatePageMaxLimit = 1000
)

// dbDateFormat is how the writers store articles.date_sent and thread_cache dates (UTC text);
// the keyset cursor of GetOverviewsByDatePage is compared in this format.
const dbDateFormat = "2006-01-02 15:04:05"

// ErrUnknownThreadSort is returned by GetThreadRootsPage for a sort it does not know.
var ErrUnknownThreadSort = errors.New("unknown thread sort")

// ErrTooManyArticleNums is returned by GetOverviewsByArticleNums for more than
// OverviewsByNumsMax distinct article numbers.
var ErrTooManyArticleNums = errors.New("too many article numbers")

// ThreadRootEntry is one thread of a GetThreadRootsPage result.
type ThreadRootEntry struct {
	Root         *models.Overview // overview of the root article (never hidden: hidden roots are not listed)
	MessageCount int              // thread_cache.message_count (may be stale; the replies sort uses it)
	Replies      int              // entries in thread_cache.child_articles (what the thread page serves)
	LastActivity time.Time        // thread_cache.last_activity (zero when NULL)
}

// ThreadRootsPage is one page of thread roots.
type ThreadRootsPage struct {
	Entries    []*ThreadRootEntry
	Total      int64 // thread_cache rows of the group; hidden roots included, so an upper bound
	Offset     int   // the offset actually used (clamped to 0..ThreadRootsMaxOffset)
	Limit      int   // the limit actually used (clamped to 1..ThreadRootsMaxLimit)
	FromMemory bool  // served from MemThreadCache
}

// ThreadChildList is the child list of one thread from thread_cache.child_articles.
type ThreadChildList struct {
	Children []int64 // article numbers of the replies in stored order; nil when TooLong
	Count    int     // entries in child_articles (also when TooLong)
	TooLong  bool    // child_articles was longer than maxLen: show "open thread view" instead
}

// overviewCols is the overview column list of the thread list queries (articles AS a). The
// nullable text and number columns are COALESCEd so a sparse row (old imports) still scans.
const overviewCols = `a.article_num, COALESCE(a.subject, ''), COALESCE(a.from_header, ''), a.date_sent,
	COALESCE(a.date_string, ''), a.message_id, COALESCE(a."references", ''), COALESCE(a.bytes, 0),
	COALESCE(a.lines, 0), COALESCE(a.reply_count, 0), a.downloaded, a.spam, a.hide`

// overviewDest returns the scan destinations of overviewCols for o; call finish after the
// scan to copy the nullable date into o.
func overviewDest(o *models.Overview) (dest []interface{}, finish func()) {
	var date sql.NullTime
	dest = []interface{}{&o.ArticleNum, &o.Subject, &o.FromHeader, &date, &o.DateString, &o.MessageID,
		&o.References, &o.Bytes, &o.Lines, &o.ReplyCount, &o.Downloaded, &o.Spam, &o.Hide}
	return dest, func() {
		if date.Valid {
			o.DateSent = date.Time
		}
	}
}

// replyCountExpr counts the entries of thread_cache.child_articles in SQL, like
// threadCacheReplyCount does in Go, without sending the list to the client.
const replyCountExpr = `CASE WHEN tc.child_articles IS NULL OR tc.child_articles = '' THEN 0
	ELSE length(tc.child_articles) - length(replace(tc.child_articles, ',', '')) + 1 END`

// threadRootsQuery returns the roots page query of GetThreadRootsPage for a validated sort.
// CROSS JOIN fixes the join order: SQLite walks the sort index of thread_cache and looks up
// each root by rowid, instead of driving from articles(hide, ...) and sorting in a temp
// B-tree. "+a.hide" keeps hide out of index selection for the same reason. The rowid
// (thread_root) tie-break runs in the index's own direction, so the ORDER BY is the index
// order (forward for DESC, backward for ASC) and pages are deterministic.
func threadRootsQuery(sort string, desc bool) string {
	col := "tc.last_activity"
	if sort == ThreadSortReplies {
		col = "tc.message_count"
	}
	order := col + " DESC, tc.thread_root ASC"
	if !desc {
		order = col + " ASC, tc.thread_root DESC"
	}
	return `SELECT COALESCE(tc.message_count, 0), ` + replyCountExpr + `, tc.last_activity, ` + overviewCols + `
		FROM thread_cache AS tc CROSS JOIN articles AS a ON a.article_num = tc.thread_root
		WHERE +a.hide = 0
		ORDER BY ` + order + `
		LIMIT ? OFFSET ?`
}

const query_threadRootsCount = `SELECT COUNT(*) FROM thread_cache`

// clampThreadRootsWindow limits offset to 0..ThreadRootsMaxOffset and limit to
// 1..ThreadRootsMaxLimit (ThreadRootsDefaultLimit for a limit < 1).
func clampThreadRootsWindow(offset, limit int) (int, int) {
	if offset < 0 {
		offset = 0
	}
	if offset > ThreadRootsMaxOffset {
		offset = ThreadRootsMaxOffset
	}
	if limit < 1 {
		limit = ThreadRootsDefaultLimit
	}
	if limit > ThreadRootsMaxLimit {
		limit = ThreadRootsMaxLimit
	}
	return offset, limit
}

// GetThreadRootsPage returns one page of the group's threads, sorted by sort
// (ThreadSortActivity or ThreadSortReplies), newest/largest first with desc. offset and limit
// are clamped (see ThreadRootsPage.Offset/Limit). Hidden roots and roots whose article row is
// gone are not listed and do not count for the offset. An empty thread_cache (a -no-threading
// group) returns an empty page without error.
//
// Activity DESC (the default list) is served from MemThreadCache when that cache holds a
// fresh window starting at offset 0 that covers the whole page; this call never refreshes the
// cache (RefreshThreadCache runs one query per root), so otherwise the thread_cache index
// serves the page.
func (db *Database) GetThreadRootsPage(groupDB *GroupDB, sort string, desc bool, offset, limit int) (*ThreadRootsPage, error) {
	if groupDB == nil || groupDB.DB == nil {
		return nil, fmt.Errorf("GetThreadRootsPage: no group database")
	}
	if sort != ThreadSortActivity && sort != ThreadSortReplies {
		return nil, fmt.Errorf("%w: %q", ErrUnknownThreadSort, sort)
	}
	offset, limit = clampThreadRootsWindow(offset, limit)
	page := &ThreadRootsPage{Offset: offset, Limit: limit}

	if sort == ThreadSortActivity && desc && db.MemThreadCache != nil {
		if metas, total, ok := db.MemThreadCache.threadListWindow(groupDB.Newsgroup, offset, limit); ok {
			entries, err := db.threadRootEntriesFromMeta(groupDB, metas)
			if err != nil {
				return nil, err
			}
			page.Entries, page.Total, page.FromMemory = entries, total, true
			return page, nil
		}
	}

	if err := RetryableQueryRowScan(groupDB.DB, query_threadRootsCount, nil, &page.Total); err != nil {
		return nil, fmt.Errorf("GetThreadRootsPage(%s): count: %w", groupDB.Newsgroup, err)
	}
	if page.Total == 0 {
		page.Entries = []*ThreadRootEntry{}
		return page, nil
	}
	rows, err := RetryableQuery(groupDB.DB, threadRootsQuery(sort, desc), limit, offset)
	if err != nil {
		return nil, fmt.Errorf("GetThreadRootsPage(%s): %w", groupDB.Newsgroup, err)
	}
	defer rows.Close()
	page.Entries = make([]*ThreadRootEntry, 0, limit)
	for rows.Next() {
		e := &ThreadRootEntry{Root: &models.Overview{}}
		var last sql.NullTime
		ovDest, finish := overviewDest(e.Root)
		dest := append([]interface{}{&e.MessageCount, &e.Replies, &last}, ovDest...)
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("GetThreadRootsPage(%s): scan: %w", groupDB.Newsgroup, err)
		}
		finish()
		if last.Valid {
			e.LastActivity = last.Time
		}
		page.Entries = append(page.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetThreadRootsPage(%s): rows: %w", groupDB.Newsgroup, err)
	}
	return page, nil
}

// threadListWindow returns copies of the cached metadata of the roots offset..offset+limit-1
// of group, in cache order, and the cached thread count. ok is false unless the group's
// cache is fresh, its window starts at offset 0 (RefreshThreadCache skips hidden roots, so
// only a window from the start numbers the visible roots like the thread_cache query does),
// the page lies inside the window and every root on it has metadata.
func (mem *MemCachedThreads) threadListWindow(group string, offset, limit int) ([]ThreadCacheEntry, int64, bool) {
	mem.mux.RLock()
	defer mem.mux.RUnlock()
	gc, exists := mem.Groups[group]
	if !exists || gc == nil || gc.CacheWindowOffset != 0 || !time.Now().Before(gc.Expiry) {
		return nil, 0, false
	}
	if offset < 0 || limit < 1 || offset+limit > len(gc.ThreadRoots) {
		return nil, 0, false
	}
	out := make([]ThreadCacheEntry, 0, limit)
	for _, root := range gc.ThreadRoots[offset : offset+limit] {
		meta, ok := gc.ThreadMeta[root]
		if !ok || meta == nil {
			return nil, 0, false
		}
		e := *meta
		e.ThreadRoot = root
		out = append(out, e)
	}
	return out, gc.CountThreads, true
}

// threadRootEntriesFromMeta loads the root overviews of metas (one batched query) and returns
// the entries in metas order. A root that is gone or hidden since the cache was filled is
// left out.
func (db *Database) threadRootEntriesFromMeta(groupDB *GroupDB, metas []ThreadCacheEntry) ([]*ThreadRootEntry, error) {
	nums := make([]int64, len(metas))
	for i := range metas {
		nums[i] = metas[i].ThreadRoot
	}
	ovs, err := db.GetOverviewsByArticleNums(groupDB, nums)
	if err != nil {
		return nil, err
	}
	out := make([]*ThreadRootEntry, 0, len(metas))
	for i := range metas {
		ov := ovs[metas[i].ThreadRoot]
		if ov == nil || ov.Hide != 0 {
			continue
		}
		out = append(out, &ThreadRootEntry{
			Root:         ov,
			MessageCount: metas[i].MessageCount,
			Replies:      threadCacheReplyCount(metas[i].ChildArticles),
			LastActivity: metas[i].LastActivity,
		})
	}
	return out, nil
}

// placeholders returns "?,?,...,?" with n marks (n >= 1).
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// threadChildListsQuery returns the child list query of GetThreadChildLists for n roots. The
// first argument is maxLen: a longer child_articles comes back as NULL with tooLong = 1, so a
// huge thread costs no transfer and no parsing.
func threadChildListsQuery(n int) string {
	return `SELECT tc.thread_root,
			CASE WHEN length(tc.child_articles) > ? THEN NULL ELSE tc.child_articles END,
			COALESCE(length(tc.child_articles), 0) > ?,
			` + replyCountExpr + `
		FROM thread_cache AS tc
		WHERE tc.thread_root IN (` + placeholders(n) + `)`
}

// uniquePositive returns the distinct positive numbers of nums in their first order.
func uniquePositive(nums []int64) []int64 {
	seen := make(map[int64]struct{}, len(nums))
	out := make([]int64, 0, len(nums))
	for _, n := range nums {
		if n <= 0 {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	return out
}

// GetThreadChildLists returns the thread_cache child lists of roots (at most
// ThreadRootsMaxLimit distinct roots, one IN query per OverviewsByNumsChunk). A list longer
// than maxLen bytes (ThreadChildListDefaultMaxLen for maxLen < 1) is not loaded: its entry has
// TooLong set and only the Count. A root without a thread_cache row (expired, or a
// -no-threading group) has no entry. Children holds each listed article once, never the root,
// and skips entries that are not numbers.
func (db *Database) GetThreadChildLists(groupDB *GroupDB, roots []int64, maxLen int) (map[int64]*ThreadChildList, error) {
	if groupDB == nil || groupDB.DB == nil {
		return nil, fmt.Errorf("GetThreadChildLists: no group database")
	}
	if maxLen < 1 {
		maxLen = ThreadChildListDefaultMaxLen
	}
	roots = uniquePositive(roots)
	if len(roots) > ThreadRootsMaxLimit {
		return nil, fmt.Errorf("GetThreadChildLists(%s): %d roots: %w", groupDB.Newsgroup, len(roots), ErrTooManyArticleNums)
	}
	out := make(map[int64]*ThreadChildList, len(roots))
	for start := 0; start < len(roots); start += OverviewsByNumsChunk {
		chunk := roots[start:min(start+OverviewsByNumsChunk, len(roots))]
		args := make([]interface{}, 0, len(chunk)+2)
		args = append(args, maxLen, maxLen)
		for _, r := range chunk {
			args = append(args, r)
		}
		if err := db.scanThreadChildLists(groupDB, threadChildListsQuery(len(chunk)), args, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (db *Database) scanThreadChildLists(groupDB *GroupDB, query string, args []interface{}, out map[int64]*ThreadChildList) error {
	rows, err := RetryableQuery(groupDB.DB, query, args...)
	if err != nil {
		return fmt.Errorf("GetThreadChildLists(%s): %w", groupDB.Newsgroup, err)
	}
	defer rows.Close()
	for rows.Next() {
		var root int64
		var list sql.NullString
		var tooLong bool
		cl := &ThreadChildList{}
		if err := rows.Scan(&root, &list, &tooLong, &cl.Count); err != nil {
			return fmt.Errorf("GetThreadChildLists(%s): scan: %w", groupDB.Newsgroup, err)
		}
		cl.TooLong = tooLong
		if !tooLong {
			cl.Children = parseChildArticles(root, list.String)
		}
		out[root] = cl
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("GetThreadChildLists(%s): rows: %w", groupDB.Newsgroup, err)
	}
	return nil
}

// parseChildArticles parses a child_articles list: each positive number once, in stored
// order, without root; empty and malformed entries are skipped.
func parseChildArticles(root int64, list string) []int64 {
	if list == "" {
		return []int64{}
	}
	parts := strings.Split(list, ",")
	seen := make(map[int64]struct{}, len(parts))
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil || n <= 0 || n == root {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	return out
}

// overviewsByNumsQuery returns the overview query of GetOverviewsByArticleNums for n numbers:
// rowid lookups only (no hide condition, so idx_articles_hide_* is never considered).
func overviewsByNumsQuery(n int) string {
	return `SELECT ` + overviewCols + ` FROM articles AS a WHERE a.article_num IN (` + placeholders(n) + `)`
}

// GetOverviewsByArticleNums returns the overviews of nums keyed by article number, hidden
// articles included (the caller applies the hidden-article rule); numbers without a row are
// absent. At most OverviewsByNumsMax distinct numbers (ErrTooManyArticleNums), read in IN lists
// of at most OverviewsByNumsChunk.
func (db *Database) GetOverviewsByArticleNums(groupDB *GroupDB, nums []int64) (map[int64]*models.Overview, error) {
	if groupDB == nil || groupDB.DB == nil {
		return nil, fmt.Errorf("GetOverviewsByArticleNums: no group database")
	}
	nums = uniquePositive(nums)
	if len(nums) > OverviewsByNumsMax {
		return nil, fmt.Errorf("GetOverviewsByArticleNums(%s): %d numbers: %w", groupDB.Newsgroup, len(nums), ErrTooManyArticleNums)
	}
	out := make(map[int64]*models.Overview, len(nums))
	for start := 0; start < len(nums); start += OverviewsByNumsChunk {
		chunk := nums[start:min(start+OverviewsByNumsChunk, len(nums))]
		args := make([]interface{}, len(chunk))
		for i, n := range chunk {
			args[i] = n
		}
		if err := db.scanOverviews(groupDB, "GetOverviewsByArticleNums", overviewsByNumsQuery(len(chunk)), args, func(o *models.Overview) {
			out[o.ArticleNum] = o
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// scanOverviews runs query (columns overviewCols) and passes every row to add.
func (db *Database) scanOverviews(groupDB *GroupDB, what, query string, args []interface{}, add func(*models.Overview)) error {
	rows, err := RetryableQuery(groupDB.DB, query, args...)
	if err != nil {
		return fmt.Errorf("%s(%s): %w", what, groupDB.Newsgroup, err)
	}
	defer rows.Close()
	for rows.Next() {
		o := &models.Overview{}
		dest, finish := overviewDest(o)
		if err := rows.Scan(dest...); err != nil {
			return fmt.Errorf("%s(%s): scan: %w", what, groupDB.Newsgroup, err)
		}
		finish()
		add(o)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s(%s): rows: %w", what, groupDB.Newsgroup, err)
	}
	return nil
}

// DateCursorNull is the date key of a cursor in the block of NULL-dated rows.
const DateCursorNull = "null"

// DateCursor is a keyset position of GetOverviewsByDatePage: the last row of a page, by its
// date and article number. It is the key itself, so a page continues after it even when that
// row has expired or was hidden since. The zero value starts at the beginning.
type DateCursor struct {
	Num  int64     // article number; <= 0 means no cursor
	Null bool      // the row's date_sent is NULL (legacy rows): the cursor lies in the NULL block
	Date time.Time // the row's date_sent (when not Null); the zero date is a valid key
}

// DateKey returns the cursor's date as links carry it: the storage format "2006-01-02 15:04:05"
// (UTC), or DateCursorNull.
func (c DateCursor) DateKey() string {
	if c.Null {
		return DateCursorNull
	}
	return c.Date.UTC().Format(dbDateFormat)
}

// ParseDateCursor returns the cursor of article num with date key key (a DateKey). ok is false
// unless num > 0 and key is DateCursorNull or exactly a "2006-01-02 15:04:05" date (the zero
// date "0001-01-01 00:00:00" included).
func ParseDateCursor(num int64, key string) (DateCursor, bool) {
	if num <= 0 {
		return DateCursor{}, false
	}
	if key == DateCursorNull {
		return DateCursor{Num: num, Null: true}, true
	}
	if len(key) != len(dbDateFormat) {
		return DateCursor{}, false
	}
	d, err := time.Parse(dbDateFormat, key)
	if err != nil || d.Format(dbDateFormat) != key {
		return DateCursor{}, false
	}
	return DateCursor{Num: num, Date: d}, true
}

// datePageQuery returns one segment query of GetOverviewsByDatePage: the dated rows, or with
// null the NULL-dated rows. The dated order is the order of idx_articles_hide_date (hide,
// date_sent DESC) with its implicit rowid: date DESC with article_num ASC forward, date ASC with
// article_num DESC backward. The NULL rows are one key of that index, so they come in rowid
// order (article_num ASC forward, DESC backward). No segment has a sort step. With a cursor,
// the dated segment's first date condition bounds the index range and the OR skips the cursor's
// own date up to and including the cursor article; the NULL segment continues after the
// cursor's number.
func datePageQuery(asc, null, cursor bool) string {
	var where, order string
	switch {
	case null:
		where = "a.hide = 0 AND a.date_sent IS NULL"
		order = "a.article_num ASC"
		if asc {
			order = "a.article_num DESC"
		}
		if cursor {
			if asc {
				where += " AND a.article_num < ?"
			} else {
				where += " AND a.article_num > ?"
			}
		}
	default:
		where = "a.hide = 0 AND a.date_sent IS NOT NULL"
		order = "a.date_sent DESC, a.article_num ASC"
		if asc {
			order = "a.date_sent ASC, a.article_num DESC"
		}
		if cursor {
			if asc {
				where += " AND a.date_sent >= ? AND (a.date_sent > ? OR a.article_num < ?)"
			} else {
				where += " AND a.date_sent <= ? AND (a.date_sent < ? OR a.article_num > ?)"
			}
		}
	}
	return `SELECT ` + overviewCols + ` FROM articles AS a WHERE ` + where + ` ORDER BY ` + order + ` LIMIT ?`
}

// datePageSegment is one query of a GetOverviewsByDatePage call.
type datePageSegment struct {
	null   bool
	cursor bool
	args   []interface{}
}

// GetOverviewsByDatePage returns one page of the visible articles of the group sorted by date
// (newest first unless asc), the flat list of the reader. It is keyset paged: a cursor with
// Num <= 0 starts at the beginning; otherwise cur is the last row of the previous page (the
// next cursor an earlier call returned) and the page continues after it, whether or not that
// row still exists or is visible. Rows whose date_sent is NULL (legacy rows) are listed once,
// after all dated rows (newest first) or before them (asc), by article number. limit is clamped
// to 1..DatePageMaxLimit (DatePageDefaultLimit for a limit < 1). next is the cursor of the
// page's last row (the zero cursor for an empty page); more reports whether rows follow.
//
// Dates are compared in the writers' storage format (UTC "2006-01-02 15:04:05").
func (db *Database) GetOverviewsByDatePage(groupDB *GroupDB, cur DateCursor, limit int, asc bool) (ovs []*models.Overview, next DateCursor, more bool, err error) {
	if groupDB == nil || groupDB.DB == nil {
		return nil, DateCursor{}, false, fmt.Errorf("GetOverviewsByDatePage: no group database")
	}
	if limit < 1 {
		limit = DatePageDefaultLimit
	}
	if limit > DatePageMaxLimit {
		limit = DatePageMaxLimit
	}
	dated := datePageSegment{}
	nulls := datePageSegment{null: true}
	var segs []datePageSegment
	switch {
	case cur.Num <= 0:
		segs = []datePageSegment{dated, nulls}
	case cur.Null:
		segs = []datePageSegment{{null: true, cursor: true, args: []interface{}{cur.Num}}}
		if asc {
			segs = append(segs, dated)
		}
	default:
		d := cur.Date.UTC().Format(dbDateFormat)
		segs = []datePageSegment{{cursor: true, args: []interface{}{d, d, cur.Num}}}
		if !asc {
			segs = append(segs, nulls)
		}
	}
	if asc && cur.Num <= 0 {
		segs = []datePageSegment{nulls, dated}
	}

	out := make([]*models.Overview, 0, limit+1)
	isNull := make([]bool, 0, limit+1)
	for _, sg := range segs {
		need := limit + 1 - len(out)
		if need <= 0 {
			break
		}
		args := append(append([]interface{}{}, sg.args...), need)
		if err := db.scanOverviews(groupDB, "GetOverviewsByDatePage", datePageQuery(asc, sg.null, sg.cursor), args, func(o *models.Overview) {
			out = append(out, o)
			isNull = append(isNull, sg.null)
		}); err != nil {
			return nil, DateCursor{}, false, err
		}
	}
	more = len(out) > limit
	if more {
		out, isNull = out[:limit], isNull[:limit]
	}
	if n := len(out); n > 0 {
		last := out[n-1]
		next = DateCursor{Num: last.ArticleNum, Null: isNull[n-1]}
		if !next.Null {
			next.Date = last.DateSent.UTC()
		}
	}
	return out, next, more, nil
}

// query_threadRootOf finds the thread of an article; root rows have child_article = root.
// ORDER BY id is the order of idx_threads_child (child_article, rowid): the first row wins.
const query_threadRootOf = `SELECT root_article FROM threads WHERE child_article = ? ORDER BY id LIMIT 1`

// GetThreadRootOf returns the root of the thread articleNum belongs to (the article itself for
// a root). found is false, with a nil error, when the threads table has no row for it (a
// -no-threading group, or a partial thread index).
func (db *Database) GetThreadRootOf(groupDB *GroupDB, articleNum int64) (root int64, found bool, err error) {
	if groupDB == nil || groupDB.DB == nil {
		return 0, false, fmt.Errorf("GetThreadRootOf: no group database")
	}
	if articleNum <= 0 {
		return 0, false, nil
	}
	if err := RetryableQueryRowScan(groupDB.DB, query_threadRootOf, []interface{}{articleNum}, &root); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("GetThreadRootOf(%s, %d): %w", groupDB.Newsgroup, articleNum, err)
	}
	return root, true, nil
}

// query_adjacentArticleNums reads the neighbours of an article by number in one statement;
// both subqueries are seeks in idx_articles_hide_article_num.
const query_adjacentArticleNums = `SELECT
	(SELECT article_num FROM articles WHERE hide = 0 AND article_num < ? ORDER BY article_num DESC LIMIT 1),
	(SELECT article_num FROM articles WHERE hide = 0 AND article_num > ? ORDER BY article_num ASC LIMIT 1)`

// GetAdjacentArticleNums returns the visible articles before (older) and after (newer)
// articleNum by article number, 0 where there is none. articleNum itself need not exist.
func (db *Database) GetAdjacentArticleNums(groupDB *GroupDB, articleNum int64) (prev, next int64, err error) {
	if groupDB == nil || groupDB.DB == nil {
		return 0, 0, fmt.Errorf("GetAdjacentArticleNums: no group database")
	}
	var p, n sql.NullInt64
	if err := RetryableQueryRowScan(groupDB.DB, query_adjacentArticleNums, []interface{}{articleNum, articleNum}, &p, &n); err != nil {
		return 0, 0, fmt.Errorf("GetAdjacentArticleNums(%s, %d): %w", groupDB.Newsgroup, articleNum, err)
	}
	return p.Int64, n.Int64, nil
}

// BuildThreadTreeFromOverviews builds the tree of threadRoot from the overviews of its
// articles (keyed by article number) without touching any database: the same builder
// BuildThreadTree uses, minus its cache reads and writes. The root must be in ov
// (ErrArticleNotFound otherwise); every other entry of ov becomes a node. Children are
// ordered by date, then article number.
func BuildThreadTreeFromOverviews(threadRoot int64, ov map[int64]*models.Overview) (*ThreadTree, error) {
	return buildTreeFromOverviews(threadRoot, ov)
}
