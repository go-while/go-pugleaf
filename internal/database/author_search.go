package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
)

// From search over the archive (plan archive-author-and-text-search): every group database gets
// a VIRTUAL generated column author_key (common.AuthorKeySQL) and an index on it, added only by
// cmd/author-convert, never by a migration: the index build reads the whole table, which must
// not happen the first time the web or the fetcher opens a large group. A VIRTUAL column takes
// no space in the rows; only the index stores the key.

// queryRower is a *sql.DB or a *sql.Conn.
type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// execer is a *sql.DB or a *sql.Conn.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

const query_hasAuthorKey = `SELECT COUNT(*) FROM pragma_table_xinfo('articles') WHERE name = 'author_key'`

// query_addAuthorKey adds the column; query_addAuthorKeyIndex builds the index (date_sent second,
// so a search reads an address in stored date order from the index and sorts only the newest
// days of it, see query_searchAuthorFloor).
const query_addAuthorKey = `ALTER TABLE articles ADD COLUMN author_key TEXT GENERATED ALWAYS AS (` + common.AuthorKeySQL + `) VIRTUAL`
const query_addAuthorKeyIndex = `CREATE INDEX IF NOT EXISTS idx_articles_author ON articles(author_key, date_sent)`

// HasAuthorKey reports whether the articles table of a group database has the author_key column.
func HasAuthorKey(ctx context.Context, q queryRower) (bool, error) {
	var n int
	if err := q.QueryRowContext(ctx, query_hasAuthorKey).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// AddAuthorKey adds the author_key column and its index to a group database (the index build
// reads every row once).
func AddAuthorKey(ctx context.Context, e execer) error {
	if _, err := e.ExecContext(ctx, query_addAuthorKey); err != nil {
		return fmt.Errorf("add author_key: %w", err)
	}
	if _, err := e.ExecContext(ctx, query_addAuthorKeyIndex); err != nil {
		return fmt.Errorf("index author_key: %w", err)
	}
	return nil
}

// addAuthorKeyToNewGroupDB gives a group database file that initGroupDB just created the
// author_key column, when this install has the bloom file (the From search is on): the file is
// empty, so the index costs nothing, and the group never needs a conversion. Without the bloom
// file nothing happens.
func (db *Database) addAuthorKeyToNewGroupDB(groupsDB *sql.DB) error {
	if _, err := os.Stat(AuthorBloomPath(db.dbconfig.DataDir)); err != nil {
		return nil
	}
	ctx := context.Background()
	has, err := HasAuthorKey(ctx, groupsDB)
	if err != nil || has {
		return err
	}
	return AddAuthorKey(ctx, groupsDB)
}

// readAuthorKeys returns the distinct author keys of a converted group database (an index-only
// scan of idx_articles_author).
func readAuthorKeys(ctx context.Context, conn *sql.Conn) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT DISTINCT author_key FROM articles WHERE author_key IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// AuthorConvertResult describes one ConvertGroupForAuthorSearch call.
type AuthorConvertResult struct {
	Group        string
	Status       string // "converted", "already" (had author_key), "missing" (no database file), "dry-run"
	Articles     int64
	DistinctKeys int64
	HighWater    int64    // filter high-water mark: every article numbered up to it is in Keys
	Keys         []string // distinct author keys (not filled by a dry run)
	SizeBefore   int64
	SizeAfter    int64
	// step durations (zero when the step did not run)
	Copy, Indexes, Threads, AuthorIndex, KeyRead, Swap, Total time.Duration
}

// openAuthorConvertConn opens path with a plain connection of its own (no pool ConnectHook:
// no WAL pragma) and returns its only connection.
func openAuthorConvertConn(ctx context.Context, path, query string) (*sql.DB, *sql.Conn, error) {
	sdb, err := openAuthorConvertDB(path, query)
	if err != nil {
		return nil, nil, err
	}
	sdb.SetMaxOpenConns(1)
	conn, err := sdb.Conn(ctx)
	if err != nil {
		_ = sdb.Close()
		return nil, nil, err
	}
	return sdb, conn, nil
}

// openAuthorConvertDB opens path as a file: URI with query (driver options) on the plain
// sqlite3 driver.
func openAuthorConvertDB(path, query string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: query}
	return sql.Open("sqlite3", u.String())
}

// authorConvertDSN are the driver options of the new file: nothing to journal or sync; a crash
// leaves that file (a name of its own) in db.new/<hash>/ behind, to be deleted by hand.
const authorConvertDSN = "mode=rwc&_journal_mode=OFF&_synchronous=OFF&_busy_timeout=5000"

// query_authorConvertSpamRows counts the main-DB rows that point at article numbers of a group:
// after the renumbering they would mark other articles.
const query_authorConvertSpamRows = `SELECT
	(SELECT COUNT(*) FROM spam s JOIN newsgroups n ON n.id = s.newsgroup_id WHERE n.name = ?) +
	(SELECT COUNT(*) FROM user_spam_flags f JOIN newsgroups n ON n.id = f.newsgroup_id WHERE n.name = ?)`

// ConvertGroupForAuthorSearch is the one pass per group of the From search (cmd/author-convert):
//
//  1. renumber the articles by date_sent (NULL dates last, ties by the old number) into a new
//     file <data>/db.new/<hash>/<group>.<random>.db, secondary indexes built after the copy;
//  2. rebuild the threads there (thread roots are article numbers, so after step 1);
//  3. add the author_key column and its index there;
//  4. read the distinct author keys (Keys, for the bloom filter);
//  5. replace the group database with the new file (rename), with the old file's mode and owner.
//
// The article_num_seq of the new file keeps the highest number the group ever handed out, so
// new articles never reuse an old number. A group that already has author_key is not touched:
// only its keys are read ("already"); a crash before step 5 leaves the old file as it was, so a
// second run converts it again. No other process may have the group database open: the old
// file is switched to journal mode DELETE first, which fails while another connection holds it.
// The main database must have no spam or user spam flag rows for the group and the group no
// pending history trims of expire-news (both are keyed by article number). After the swap the
// newsgroups row gets the converted file's count and range (message_count, low_water,
// high_water, last_article); a group that already has author_key gets the same reconciliation.
// The history index is not touched: its article numbers of a converted group are stale until
// the history is rebuilt (cmd/author-convert makes the operator acknowledge that). dryRun only
// counts articles and distinct keys (reads the group database, writes no file).
func (db *Database) ConvertGroupForAuthorSearch(ctx context.Context, group string, dryRun bool) (*AuthorConvertResult, error) {
	start := time.Now()
	res := &AuthorConvertResult{Group: group}
	defer func() { res.Total = time.Since(start) }()
	src := GroupDBFile(db.dbconfig.DataDir, group)
	st, err := os.Stat(src)
	if errors.Is(err, os.ErrNotExist) {
		res.Status = "missing"
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.SizeBefore = st.Size()

	var flags int64
	if err := RetryableQueryRowScan(db.mainDB, query_authorConvertSpamRows, []any{group, group}, &flags); err != nil {
		return res, fmt.Errorf("check spam flags: %w", err)
	}

	mode := "mode=rw&_busy_timeout=0"
	if dryRun {
		mode = "mode=rw&_busy_timeout=5000" // reads only (mode=ro cannot open a WAL file without its -shm)
	}
	sdb, conn, err := openAuthorConvertConn(ctx, src, mode)
	if err != nil {
		return res, err
	}
	srcOpen := true
	closeSrc := func() error {
		if !srcOpen {
			return nil
		}
		srcOpen = false
		cerr := conn.Close()
		if err := sdb.Close(); err != nil && cerr == nil {
			cerr = err
		}
		return cerr
	}
	defer closeSrc()

	has, err := HasAuthorKey(ctx, conn)
	if err != nil {
		return res, err
	}
	if has {
		res.Status = "already"
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM articles`).Scan(&res.Articles); err != nil {
			return res, err
		}
		if res.HighWater, err = authorConvertTopNumber(ctx, conn, ""); err != nil {
			return res, err
		}
		t := time.Now()
		if !dryRun {
			if res.Keys, err = readAuthorKeys(ctx, conn); err != nil {
				return res, err
			}
			res.DistinctKeys = int64(len(res.Keys))
		} else if err := conn.QueryRowContext(ctx, `SELECT COUNT(DISTINCT author_key) FROM articles`).Scan(&res.DistinctKeys); err != nil {
			return res, err
		}
		res.KeyRead = time.Since(t)
		if !dryRun {
			if err := db.authorConvertWatermarks(ctx, conn, group); err != nil {
				return res, err
			}
		}
		return res, nil
	}
	pending, err := authorConvertPendingTrims(ctx, conn)
	if err != nil {
		return res, err
	}
	if pending > 0 {
		err = fmt.Errorf("refused: %d pending history trims of expire-news (expire_history_pending) refer to its article numbers; let expire-news -trim-history finish them first", pending)
	}
	if dryRun {
		res.Status = "dry-run"
		t := time.Now()
		qerr := conn.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(DISTINCT `+common.AuthorKeySQL+`) FROM articles`).Scan(&res.Articles, &res.DistinctKeys)
		res.KeyRead = time.Since(t)
		if qerr != nil {
			err = qerr
		} else if err == nil && flags > 0 {
			err = fmt.Errorf("refused: %d spam / user spam flag rows refer to its article numbers", flags)
		}
		return res, err
	}
	if err != nil {
		return res, err
	}
	if flags > 0 {
		return res, fmt.Errorf("refused: %d spam / user spam flag rows refer to its article numbers and would mark other articles after the renumbering; remove them first", flags)
	}

	// Leaving WAL mode needs exclusive access: it fails at once while another connection has the
	// file open, and it folds the WAL into the file, so the copy below reads one file.
	var jm string
	if err := conn.QueryRowContext(ctx, `PRAGMA journal_mode = DELETE`).Scan(&jm); err != nil {
		return res, fmt.Errorf("busy (open elsewhere?): %w", err)
	}
	if !strings.EqualFold(jm, "delete") {
		return res, fmt.Errorf("busy: journal mode stays %q (open elsewhere)", jm)
	}
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM articles`).Scan(&res.Articles); err != nil {
		return res, err
	}
	srcTop, err := authorConvertTopNumber(ctx, conn, "")
	if err != nil {
		return res, err
	}
	if err := closeSrc(); err != nil {
		return res, err
	}

	// the new file has a name of its own (created with O_EXCL): a second conversion of the same
	// group never removes, fills or renames this one
	dstDir := filepath.Join(db.dbconfig.DataDir, "db.new", MD5Hash(group))
	if err := createDirIfNotExists(dstDir); err != nil {
		return res, err
	}
	df, err := os.CreateTemp(dstDir, SanitizeGroupName(group)+".*.db")
	if err != nil {
		return res, err
	}
	dst := df.Name()
	keepDst := false
	defer func() {
		if !keepDst {
			if err := removeSQLiteFiles(dst); err != nil {
				log.Printf("[AUTHOR-CONVERT] group '%s': remove %s: %v", group, dst, err)
			}
		}
	}()
	if err := df.Close(); err != nil {
		return res, err
	}
	if err := db.authorConvertCopy(ctx, res, src, dst, srcTop); err != nil {
		return res, err
	}

	// threads, on a pool of its own (the rebuild runs reads and writes side by side)
	t := time.Now()
	if err := db.rebuildCopyThreads(group, dst, false); err != nil {
		return res, err
	}
	res.Threads = time.Since(t)

	ddb, dconn, err := openAuthorConvertConn(ctx, dst, authorConvertDSN)
	if err != nil {
		return res, err
	}
	t = time.Now()
	err = AddAuthorKey(ctx, dconn)
	res.AuthorIndex = time.Since(t)
	if err == nil {
		t = time.Now()
		res.Keys, err = readAuthorKeys(ctx, dconn)
		res.DistinctKeys = int64(len(res.Keys))
		res.KeyRead = time.Since(t)
	}
	if err == nil {
		res.HighWater, err = authorConvertTopNumber(ctx, dconn, "")
	}
	if cerr := dconn.Close(); cerr != nil && err == nil {
		err = cerr
	}
	if cerr := ddb.Close(); cerr != nil && err == nil {
		err = cerr
	}
	if err != nil {
		return res, err
	}
	if err := ctx.Err(); err != nil {
		return res, err // interrupted: the old file stays
	}

	// swap: the old file is in journal mode DELETE and closed, so it has no -wal; a stale -shm
	// would only be rebuilt
	t = time.Now()
	// CreateTemp made the new file 0600: give it the old file's mode and, as root, its owner, so
	// every service account that could open the group database still can
	if err := os.Chmod(dst, st.Mode().Perm()); err != nil {
		return res, err
	}
	if err := chownLike(dst, st); err != nil {
		return res, err
	}
	if err := syncFile(dst); err != nil {
		return res, err
	}
	if fi, err := os.Stat(src + "-wal"); err == nil && fi.Size() > 0 {
		return res, fmt.Errorf("%s-wal is not empty: the group database was written meanwhile", src)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(src + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return res, err
		}
	}
	if err := os.Rename(dst, src); err != nil {
		return res, err
	}
	keepDst = true
	if err := syncFile(filepath.Dir(src)); err != nil {
		return res, err
	}
	res.Swap = time.Since(t)
	if fi, err := os.Stat(src); err == nil {
		res.SizeAfter = fi.Size()
	}
	sdb, conn, err = openAuthorConvertConn(ctx, src, "mode=rw&_busy_timeout=5000")
	if err != nil {
		return res, err
	}
	srcOpen = true
	if err := db.authorConvertWatermarks(ctx, conn, group); err != nil {
		return res, err
	}
	res.Status = "converted"
	return res, closeSrc()
}

// authorConvertWatermarks sets the newsgroups row of group to the count and the number range
// of its database file (conn). An empty group keeps its row. The highest number ever handed
// out stays in the file's article_num_seq.
func (db *Database) authorConvertWatermarks(ctx context.Context, conn *sql.Conn, group string) error {
	var n, low, high int64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(article_num), 0), COALESCE(MAX(article_num), 0) FROM articles`).Scan(&n, &low, &high); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if _, err := RetryableExec(db.mainDB, `UPDATE newsgroups SET message_count = ?, low_water = ?, high_water = ?, last_article = ? WHERE name = ?`, n, low, high, high, group); err != nil {
		return fmt.Errorf("newsgroups watermarks: %w", err)
	}
	return nil
}

// authorConvertPendingTrims counts the rows of expire-news' expire_history_pending table of the
// group database (0 without the table).
func authorConvertPendingTrims(ctx context.Context, conn *sql.Conn) (int64, error) {
	var n int64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'expire_history_pending'`).Scan(&n); err != nil || n == 0 {
		return 0, err
	}
	err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM expire_history_pending`).Scan(&n)
	return n, err
}

// authorConvertTopNumber returns the highest article number schema ("" = main, else the
// attached name) ever handed out: MAX(article_num) and article_num_seq.last_num when the table
// exists.
func authorConvertTopNumber(ctx context.Context, conn *sql.Conn, schema string) (int64, error) {
	prefix := ""
	if schema != "" {
		prefix = schema + "."
	}
	var hasSeq int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+prefix+`sqlite_master WHERE type = 'table' AND name = 'article_num_seq'`).Scan(&hasSeq); err != nil {
		return 0, err
	}
	q := `SELECT COALESCE((SELECT MAX(article_num) FROM ` + prefix + `articles), 0)`
	if hasSeq > 0 {
		q = `SELECT MAX(COALESCE((SELECT MAX(article_num) FROM ` + prefix + `articles), 0), COALESCE((SELECT last_num FROM ` + prefix + `article_num_seq WHERE id = 1), 0))`
	}
	var top int64
	err := conn.QueryRowContext(ctx, q).Scan(&top)
	return top, err
}

// authorConvertPageSize is the page size of the converted copy of src: the configured one, but
// a group database smaller than ConvertPageSizeMinMB keeps its own (as -convert-pagesize does):
// every table and index takes at least one page, so a small group would grow about tenfold
// with 64 KiB pages.
func (db *Database) authorConvertPageSize(src string) int {
	ps := effectivePageSize(db.dbconfig.PageSize)
	minBytes := int64(db.dbconfig.ConvertPageSizeMinMB) << 20
	if minBytes <= 0 {
		return ps
	}
	if fi, err := os.Stat(src); err != nil || fi.Size() >= minBytes {
		return ps
	}
	if cur, ok, err := ReadSQLitePageSize(src); err == nil && ok && ValidSQLitePageSize(cur) {
		return cur
	}
	return ps
}

// WriteReorderedGroup writes a standalone copy for recover-db after its checks
// for references to old article numbers. Use the same column-preserving copy as
// author-convert, without adding an author index or replacing the source.
func (db *Database) WriteReorderedGroup(ctx context.Context, source *GroupDB, verbose bool) (int64, error) {
	group := source.Newsgroup
	src := GroupDBFile(db.GetDataDir(), group)
	dir := filepath.Join(db.GetDataDir(), "db.new", MD5Hash(group))
	dst := filepath.Join(dir, filepath.Base(src))
	// Never append to an earlier run or open its SQLite sidecars.
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(dst + suffix); err == nil {
			return 0, fmt.Errorf("refused: %s already exists", dst+suffix)
		} else if !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
	}
	res := &AuthorConvertResult{Group: group}
	if err := source.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM articles").Scan(&res.Articles); err != nil {
		return 0, fmt.Errorf("count articles: %w", err)
	}
	if res.Articles == 0 {
		return 0, nil
	}
	next, err := db.NNTPGroupNextArticleNum(source)
	if err != nil {
		return 0, fmt.Errorf("read article number sequence: %w", err)
	}
	st, err := os.Stat(src)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return 0, err
	}
	f, err := os.CreateTemp(dir, ".reorder-*.db")
	if err != nil {
		return 0, err
	}
	tmp := f.Name()
	defer func() {
		if err := removeSQLiteFiles(tmp); err != nil {
			log.Printf("[RESCAN] clean up %s: %v", tmp, err)
		}
	}()
	if err := f.Close(); err != nil {
		return 0, err
	}
	if err := db.authorConvertCopy(ctx, res, src, tmp, next-1); err != nil {
		return 0, err
	}
	if err := db.rebuildCopyThreads(group, tmp, verbose); err != nil {
		return 0, err
	}
	// The copy can replace the source. Match author-convert's access policy.
	if err := os.Chmod(tmp, st.Mode().Perm()); err != nil {
		return 0, err
	}
	if err := chownLike(tmp, st); err != nil {
		return 0, err
	}
	if err := syncFile(tmp); err != nil {
		return 0, err
	}
	// Publish only a complete file. Link also refuses a concurrent winner.
	if err := os.Link(tmp, dst); err != nil {
		return 0, fmt.Errorf("publish reordered group: %w", err)
	}
	return res.Articles, nil
}

// Rebuild on the copy with its own pool for parallel reads and writes.
func (db *Database) rebuildCopyThreads(group, path string, verbose bool) error {
	tdb, err := openAuthorConvertDB(path, authorConvertDSN)
	if err != nil {
		return err
	}
	report, err := db.RebuildThreadsFromScratch(group, verbose, &GroupDB{Newsgroup: group, DB: tdb})
	if err = errors.Join(err, tdb.Close()); err != nil {
		return fmt.Errorf("rebuild threads: %w", err)
	}
	if len(report.Errors) != 0 {
		return fmt.Errorf("thread rebuild: %s", strings.Join(report.Errors, "; "))
	}
	return nil
}

// authorConvertCopy creates dst with the group schema and copies the articles of src into it,
// renumbered by date (step 1 of ConvertGroupForAuthorSearch).
func (db *Database) authorConvertCopy(ctx context.Context, res *AuthorConvertResult, src, dst string, srcTop int64) error {
	t := time.Now()
	ddb, err := openAuthorConvertDB(dst, authorConvertDSN)
	if err != nil {
		return err
	}
	defer ddb.Close()
	ddb.SetMaxOpenConns(1) // one connection: the page size, the migrations, ATTACH and TEMP share it
	if _, err := ddb.ExecContext(ctx, fmt.Sprintf("PRAGMA page_size = %d", db.authorConvertPageSize(src))); err != nil {
		return err
	}
	if err := db.migrateGroupDB(&GroupDB{Newsgroup: res.Group, DB: ddb}, false); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	conn, err := ddb.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	// the secondary indexes of articles are dropped and built again after the copy (sorting
	// once is much faster than inserting into them row by row)
	type index struct{ name, sql string }
	var indexes []index
	rows, err := conn.QueryContext(ctx, `SELECT name, sql FROM sqlite_master WHERE type = 'index' AND tbl_name = 'articles' AND sql IS NOT NULL`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var ix index
		if err := rows.Scan(&ix.name, &ix.sql); err != nil {
			rows.Close()
			return err
		}
		indexes = append(indexes, ix)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, ix := range indexes {
		if _, err := conn.ExecContext(ctx, `DROP INDEX "`+ix.name+`"`); err != nil {
			return err
		}
	}

	if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS src`, src); err != nil {
		return err
	}
	defer func() {
		if _, err := conn.ExecContext(context.Background(), `DETACH DATABASE src`); err != nil {
			log.Printf("[AUTHOR-CONVERT] detach: %v", err)
		}
	}()
	cols, err := authorConvertColumns(ctx, conn)
	if err != nil {
		return err
	}
	list := strings.Join(cols, ", ")
	aList := "a." + strings.Join(cols, ", a.")
	stmts := []string{
		`CREATE TEMP TABLE renum (new INTEGER PRIMARY KEY, old INTEGER NOT NULL)`,
		`INSERT INTO temp.renum (old) SELECT article_num FROM src.articles ORDER BY date_sent IS NULL, date_sent, article_num`,
		`INSERT INTO main.articles (article_num, ` + list + `) SELECT r.new, ` + aList + ` FROM temp.renum r JOIN src.articles a ON a.article_num = r.old ORDER BY r.new`,
		`DROP TABLE temp.renum`,
	}
	for _, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("copy: %w", err)
		}
	}
	var n int64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM main.articles`).Scan(&n); err != nil {
		return err
	}
	if n != res.Articles {
		return fmt.Errorf("copy: %d articles in the new file, %d in the old one", n, res.Articles)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE main.article_num_seq SET last_num = ? WHERE id = 1 AND last_num < ?`, srcTop, srcTop); err != nil {
		return err
	}
	res.Copy = time.Since(t)

	t = time.Now()
	for _, ix := range indexes {
		if _, err := conn.ExecContext(ctx, ix.sql); err != nil {
			return fmt.Errorf("index %s: %w", ix.name, err)
		}
	}
	res.Indexes = time.Since(t)
	return nil
}

// authorConvertColumns returns the quoted article columns of src (article_num excluded) and
// fails when the new file lacks one of them, so the copy never drops a column.
func authorConvertColumns(ctx context.Context, conn *sql.Conn) ([]string, error) {
	read := func(schema string) ([]string, error) {
		rows, err := conn.QueryContext(ctx, `SELECT name FROM pragma_table_info('articles', ?) WHERE name != 'article_num'`, schema)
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
			cols = append(cols, c)
		}
		return cols, rows.Err()
	}
	srcCols, err := read("src")
	if err != nil {
		return nil, err
	}
	dstCols, err := read("main")
	if err != nil {
		return nil, err
	}
	have := make(map[string]bool, len(dstCols))
	for _, c := range dstCols {
		have[c] = true
	}
	out := make([]string, 0, len(srcCols))
	for _, c := range srcCols {
		if !have[c] {
			return nil, fmt.Errorf("column %q of the old file is not in the group schema", c)
		}
		out = append(out, `"`+c+`"`)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no articles table in the old file")
	}
	return out, nil
}

// removeSQLiteFiles removes path and its -wal, -shm and -journal files.
func removeSQLiteFiles(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// syncFile fsyncs a file or a directory.
func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	serr := f.Sync()
	if err := f.Close(); err != nil && serr == nil {
		serr = err
	}
	return serr
}

// AuthorHit is one article found by the From search.
type AuthorHit struct {
	Group     string
	MessageID string
	Subject   string
	Date      time.Time
	DateKey   string // datetime(date_sent): UTC "2006-01-02 15:04:05", "" when unreadable; the sort key
}

// query_searchAuthor lists the visible articles of an author key, newest first, from the
// author index. The order key is the date normalized by SQLite (stored dates come with and
// without an offset), then message_id: the web merges the groups by the same DateKey and
// message_id. The unary + on hide and spam keeps SQLite (no ANALYZE stats) from scanning the
// whole table by idx_articles_spam_hide instead of the author index.
const query_searchAuthor = `SELECT message_id, COALESCE(subject, ''), COALESCE(datetime(date_sent), '') AS dkey FROM articles
	WHERE author_key = ? AND +hide = 0 AND +spam = 0 ORDER BY dkey DESC, message_id LIMIT ?`

// query_searchAuthorSince is query_searchAuthor for the articles stored at or after a day
// (date_sent >= 'YYYY-MM-DD'): a range of the author index, so only that range is sorted.
const query_searchAuthorSince = `SELECT message_id, COALESCE(subject, ''), COALESCE(datetime(date_sent), '') AS dkey FROM articles
	WHERE author_key = ? AND date_sent >= ? AND +hide = 0 AND +spam = 0 ORDER BY dkey DESC, message_id LIMIT ?`

// query_searchAuthorFloor returns the day 3 days before the stored day of the limit-th visible
// dated article of an author key in stored order (the author index order, read backwards, no
// sort). The stored date is "YYYY-MM-DD HH:MM:SS" with or without an offset, and the offset
// moves the normalized date by under 15 hours: these limit articles all have a normalized date
// above the floor day + 2 days, so every article of the first limit by normalized date is
// stored on or after the floor day.
const query_searchAuthorFloor = `SELECT date(substr(date_sent, 1, 10), '-3 days') FROM articles
	WHERE author_key = ? AND datetime(date_sent) IS NOT NULL AND +hide = 0 AND +spam = 0
	ORDER BY date_sent DESC LIMIT 1 OFFSET ?`

// SearchAuthorInGroup returns up to limit visible articles of group (an existing newsgroup)
// whose From address has key, newest first. A group database without author_key fails.
// An author with at least limit dated articles gets only the index range from the floor day of
// query_searchAuthorFloor sorted, not all of his articles. Both queries run in one read
// transaction, so the range sees the articles the floor was taken from.
func (db *Database) SearchAuthorInGroup(group, key string, limit int) ([]AuthorHit, error) {
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		return nil, err
	}
	defer gdb.Return()
	var hits []AuthorHit
	err = RetryableTransactionExec(gdb.DB, func(tx *sql.Tx) error {
		hits = nil
		var floor sql.NullString
		if limit > 0 {
			err := tx.QueryRow(query_searchAuthorFloor, key, limit-1).Scan(&floor)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var rows *sql.Rows
		var err error
		if floor.Valid {
			rows, err = tx.Query(query_searchAuthorSince, key, floor.String, limit)
		} else {
			rows, err = tx.Query(query_searchAuthor, key, limit)
		}
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			h := AuthorHit{Group: group}
			if err := rows.Scan(&h.MessageID, &h.Subject, &h.DateKey); err != nil {
				return err
			}
			h.Date, _ = time.Parse(threadRebuildDateFormat, h.DateKey)
			hits = append(hits, h)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return hits, nil
}

// authorBloomScanChunk is the number of articles one query of UpdateAuthorBloom reads.
const authorBloomScanChunk = 5000

// UpdateAuthorBloom adds the authors of the articles above each group's high-water mark to its
// filter, reading the From headers by article number (the primary key; no author_key needed).
// It finds the groups with new articles in one main-DB query: newsgroups.high_water and
// last_article above the filter's mark. The new mark is the higher of the numbers read and the
// main-DB number read before the scan: the writers raise those only after the group database
// committed the articles, so no article up to it is missed. A group without a filter gets one
// only when its database has author_key (the search needs the column); one without it is skipped
// for the life of the set. It stops between groups when stop closes and returns the number of
// groups and keys it added.
func (db *Database) UpdateAuthorBloom(b *AuthorBloom, stop <-chan struct{}) (groups, keys int, err error) {
	type top struct {
		name string
		num  int64
	}
	rows, err := RetryableQuery(db.mainDB, `SELECT name, MAX(COALESCE(high_water, 0), COALESCE(last_article, 0)) FROM newsgroups`)
	if err != nil {
		return 0, 0, err
	}
	var stale []top
	for rows.Next() {
		var t top
		if err := rows.Scan(&t.name, &t.num); err != nil {
			rows.Close()
			return 0, 0, err
		}
		if hw, ok := b.HighWater(t.name); t.num > 0 && (!ok || t.num > hw) && !b.noAuthorKey(t.name) {
			stale = append(stale, t)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, 0, err
	}
	for _, t := range stale {
		select {
		case <-stop:
			return groups, keys, nil
		default:
		}
		hw, ok := b.HighWater(t.name)
		found, last, err := db.authorKeysAfter(t.name, hw, !ok)
		if errors.Is(err, errNoAuthorKey) {
			b.setNoAuthorKey(t.name)
			log.Printf("[AUTHOR-BLOOM] group '%s' has no author_key column (not converted): left out of the From search", t.name)
			continue
		}
		if err != nil {
			log.Printf("[AUTHOR-BLOOM] group '%s': %v", t.name, err)
			continue
		}
		b.AddKeys(t.name, found, max(last, t.num))
		groups++
		keys += len(found)
	}
	return groups, keys, nil
}

// errNoAuthorKey: the group database has no author_key column.
var errNoAuthorKey = errors.New("no author_key column")

// authorKeysAfter returns the distinct author keys of the articles of group numbered above
// after, and the highest number read. needKey: fail with errNoAuthorKey when the group database
// has no author_key column.
func (db *Database) authorKeysAfter(group string, after int64, needKey bool) ([]string, int64, error) {
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		return nil, 0, err
	}
	defer gdb.Return()
	if needKey {
		if has, err := HasAuthorKey(context.Background(), gdb.DB); err != nil {
			return nil, 0, err
		} else if !has {
			return nil, 0, errNoAuthorKey
		}
	}
	seen := make(map[string]struct{})
	last := after
	for {
		rows, err := RetryableQuery(gdb.DB, `SELECT article_num, from_header FROM articles WHERE article_num > ? ORDER BY article_num LIMIT ?`, last, authorBloomScanChunk)
		if err != nil {
			return nil, 0, err
		}
		n := 0
		for rows.Next() {
			var num int64
			var from sql.NullString
			if err := rows.Scan(&num, &from); err != nil {
				rows.Close()
				return nil, 0, err
			}
			if k := common.AuthorKey(from.String); k != "" {
				seen[k] = struct{}{}
			}
			last = num
			n++
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, 0, err
		}
		if n < authorBloomScanChunk {
			break
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	return out, last, nil
}
