// Command backup-importer copies the articles of an old go-pugleaf data folder (a backup) into
// an installed one. For every group of the backup's newsgroups table it attaches the backup's
// group database read-only to the installed group database and copies the rows whose message-id
// the installed group does not have, numbered after the installed group's highest number.
// The articles table of the backup (go-pugleaf of September 2025) has the same columns as
// today's, so every column is copied as it is.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/processor"
)

var appVersion = "-unset-"

// articleColumns are the columns of the articles table, in the backup and today.
const articleColumns = `message_id, subject, from_header, date_sent, date_string, "references", bytes, lines,
	reply_count, path, headers_json, body_text, downloaded, imported_at, spam, hide`

func main() {
	backup := flag.String("backup", "", "old go-pugleaf data folder (cfg/pugleaf.sq3, db/<md5>/<group>.db); only read (required)")
	data := flag.String("data", "", "installed go-pugleaf data directory the articles are copied into (required)")
	flag.Int64Var(&chunkRows, "max-batch", chunkRows, "backup articles per batch (one transaction)")
	groups := flag.String("groups", "", "groups to copy, in name order: patterns separated by space, ',' or ';', each a name, a shell pattern (comp.lang.*, sci.m*), '$all', or '!pattern' to exclude; the last matching pattern decides (default: empty = all)")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, `Usage: backup-importer -backup DIR -data DIR [-groups LIST]
  Copies the articles of the backup's groups (its newsgroups table) that the installed data directory
  does not have (by message-id); a group it does not have is created (active, posting allowed). Each
  copied backup group database is listed in DATA/backup-import.db and skipped by later runs (delete its
  row to copy it again). Each committed batch adds the articles it inserted to the group's message_count.
  The backup must not change meanwhile. No threads and no history are written: run recover-db
  -group G -rebuild-threads for each group afterwards, and history-rebuild if the history index is used.
`)
		flag.PrintDefaults()
	}
	flag.Parse()
	if *backup == "" || *data == "" || flag.NArg() > 0 || chunkRows < 1 {
		flag.Usage()
		os.Exit(2)
	}
	if err := checkPatterns(*groups); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	database.NO_CACHE_BOOT = true
	log.Printf("[BACKUP-IMPORT] go-pugleaf backup-importer (version %s): %s into %s", appVersion, *backup, *data)
	if err := run(*backup, *data, *groups); err != nil {
		log.Printf("[BACKUP-IMPORT] %v", err)
		os.Exit(1)
	}
}

// chunkRows is how many backup rows one batch holds (one transaction; -max-batch).
var chunkRows int64 = 1000

// stat counts the backup articles checked and copied over the whole run; logState prints the
// speeds since its last line and the group it works on each time one of them passes another 25000.
var stat struct {
	checked, copied, lastChecked, lastCopied, total int64
	last                                            time.Time
}

func logState(group string, checked, copied int64) {
	if stat.last.IsZero() {
		stat.last = time.Now()
	}
	stat.checked += checked
	stat.copied += copied
	if stat.checked/25000 == stat.lastChecked/25000 && stat.copied/25000 == stat.lastCopied/25000 {
		return
	}
	sec := time.Since(stat.last).Seconds()
	log.Printf("[BACKUP-IMPORT] state: '%s' checked %d / %d (%.0f/s), copied %d (%.0f/s)", group, stat.checked, stat.total,
		float64(stat.checked-stat.lastChecked)/sec, stat.copied, float64(stat.copied-stat.lastCopied)/sec)
	stat.lastChecked, stat.lastCopied, stat.last = stat.checked, stat.copied, time.Now()
}

// run copies every selected group of the backup and reports an error if one failed.
func run(backupDir, dataDir, groupsFlag string) (err error) {
	if _, err := os.Stat(filepath.Join(dataDir, "cfg", "pugleaf.sq3")); err != nil {
		return fmt.Errorf("-data %s is not an installed go-pugleaf data directory: %w", dataDir, err)
	}
	if backupDir, err = filepath.Abs(backupDir); err != nil {
		return err
	}
	groups, err := backupNewsgroups(backupDir)
	if err != nil {
		return fmt.Errorf("backup newsgroups: %w", err)
	}
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dataDir
	cfg.BackupDir = filepath.Join(dataDir, "backups")
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		return err
	}
	defer func() {
		close(db.StopChan)
		db.WG.Wait()
		if cerr := db.Shutdown(); cerr != nil && err == nil {
			err = cerr
		}
	}()
	done, err := sql.Open("sqlite3", filepath.Join(dataDir, "backup-import.db"))
	if err != nil {
		return err
	}
	defer done.Close()
	if _, err := done.Exec("CREATE TABLE IF NOT EXISTS imported (file TEXT PRIMARY KEY, at DATETIME DEFAULT CURRENT_TIMESTAMP)"); err != nil {
		return err
	}
	// the groups to copy: selected and not imported before; stat.total sums their message_count
	var todo [][3]string
	for _, g := range groups {
		name, file := g[0], database.GroupDBFile(backupDir, g[0])
		if !selected(name, groupsFlag) {
			continue
		}
		var seen int
		if err := done.QueryRow("SELECT COUNT(*) FROM imported WHERE file = ?", file).Scan(&seen); err != nil {
			return err
		}
		if seen > 0 {
			log.Printf("[BACKUP-IMPORT] '%s' skipped: %s imported before", name, file)
			continue
		}
		cnt, _ := strconv.ParseInt(g[2], 10, 64)
		stat.total += cnt
		todo = append(todo, g)
	}
	log.Printf("[BACKUP-IMPORT] %d groups to copy, %d articles in the backup's newsgroups table", len(todo), stat.total)
	failed := 0
	for _, g := range todo {
		name, file := g[0], database.GroupDBFile(backupDir, g[0])
		n, err := copyGroup(db, backupDir, name, g[1])
		if errors.Is(err, errNoGroupDB) {
			log.Printf("[BACKUP-IMPORT] '%s' skipped: %v", name, err)
			continue
		}
		if err != nil {
			log.Printf("[BACKUP-IMPORT] '%s' failed: %v", name, err)
			failed++
			continue
		}
		if _, err := done.Exec("INSERT INTO imported (file) VALUES (?)", file); err != nil {
			return err
		}
		log.Printf("[BACKUP-IMPORT] '%s': %d articles copied", name, n)
	}
	if failed > 0 {
		return fmt.Errorf("%d groups failed", failed)
	}
	return nil
}

// backupNewsgroups reads name, description and message_count of every row of the backup's newsgroups table,
// from a temporary copy of the backup's main database, where SQLite applies a pending -wal or
// -journal (the backup's main database often has one).
func backupNewsgroups(backupDir string) (groups [][3]string, err error) {
	tmp, err := os.MkdirTemp("", "backup-importer-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if rerr := os.RemoveAll(tmp); err == nil {
			err = rerr
		}
	}()
	src, dst := filepath.Join(backupDir, "cfg", "pugleaf.sq3"), filepath.Join(tmp, "pugleaf.sq3")
	for _, suffix := range []string{"", "-wal", "-journal"} {
		in, err := os.Open(src + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out, err := os.OpenFile(dst+suffix, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			_ = in.Close()
			return nil, err
		}
		// The catalog and its WAL can each be larger than available memory.
		_, err = io.Copy(out, in)
		if err = errors.Join(err, out.Close(), in.Close()); err != nil {
			return nil, err
		}
	}
	bdb, err := sql.Open("sqlite3", (&url.URL{Scheme: "file", Path: dst}).String())
	if err != nil {
		return nil, err
	}
	defer bdb.Close()
	rows, err := bdb.Query("SELECT name, COALESCE(description, ''), COALESCE(message_count, 0) FROM newsgroups ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var g [3]string
		if err := rows.Scan(&g[0], &g[1], &g[2]); err != nil {
			return nil, err
		}
		groups = append(groups, g)
	}
	return groups, rows.Err()
}

// checkPatterns reports a malformed -groups pattern.
func checkPatterns(groupsFlag string) error {
	for _, p := range patterns(groupsFlag) {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("-groups pattern %q: %w", p, err)
		}
	}
	return nil
}

// patterns splits -groups at spaces, ',' and ';'.
func patterns(groupsFlag string) []string {
	return strings.FieldsFunc(groupsFlag, func(r rune) bool { return r == ' ' || r == ',' || r == ';' })
}

// selected reports whether -groups selects name: the last pattern that matches decides, a
// "!pattern" excludes; no match selects only when the list has no including pattern ("" and
// "$all" select every group).
func selected(name, groupsFlag string) bool {
	in, pos := false, false
	for _, p := range patterns(groupsFlag) {
		neg, excl := strings.CutPrefix(p, "!")
		pos = pos || !excl
		if m, _ := path.Match(neg, name); m || neg == "$all" {
			in, pos = !excl, true
		}
	}
	return in || !pos
}

// errNoGroupDB: the backup has no group database for the group (skipped, not listed as imported).
var errNoGroupDB = errors.New("no group database in the backup")

// copyGroup copies the articles of one backup group the installed group does not have and
// returns how many were copied (also into installed overview-only rows). A group with an invalid name or without rows is skipped,
// one without a backup database returns errNoGroupDB;
// a group the installed main database does not have is created.
func copyGroup(db *database.Database, backupDir, name, desc string) (n int64, err error) {
	if !common.IsValidGroupName(name) {
		log.Printf("[BACKUP-IMPORT] '%s' skipped: invalid group name", name)
		return 0, nil
	}
	file := database.GroupDBFile(backupDir, name)
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return 0, errNoGroupDB
	} else if err != nil {
		return 0, err
	}
	for _, suffix := range []string{"-wal", "-journal"} {
		st, err := os.Stat(file + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if st.Size() > 0 {
			return 0, fmt.Errorf("not copied: %s has a pending %s that would not be read (apply it in a copy of the backup first)", file, suffix)
		}
	}
	// read-only and immutable: SQLite writes nothing next to the backup file (an absolute path)
	uri := (&url.URL{Scheme: "file", Path: file, RawQuery: "mode=ro&immutable=1"}).String()
	bdb, err := sql.Open("sqlite3", uri)
	if err != nil {
		return 0, err
	}
	defer bdb.Close()
	var any1 int64
	if err := bdb.QueryRow("SELECT COUNT(*) FROM (SELECT 1 FROM articles LIMIT 1)").Scan(&any1); err != nil || any1 == 0 {
		return 0, err
	}
	if err := processor.EnsureNewsgroup(db, name, desc); err != nil {
		return 0, err
	}
	groupDB, err := db.GetGroupDB(name)
	if err != nil {
		return 0, err
	}
	defer groupDB.Return()
	ctx := context.Background()
	conn, err := groupDB.DB.Conn(ctx) // BEGIN IMMEDIATE ... COMMIT on one connection
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	// a reader goroutine reads the next batch of backup rows while this one writes the batch
	// before; the channel holds one batch
	batches, stop := make(chan [][]any, 1), make(chan struct{})
	var readErr error
	go func() {
		defer close(batches)
		readErr = readBatches(bdb, batches, stop)
	}()
	defer func() {
		close(stop)
		for range batches { // until the reader has stopped
		}
	}()
	for batch := range batches {
		c, f, last, err := writeBatch(ctx, conn, batch)
		if err != nil {
			return n, err
		}
		logState(name, int64(len(batch)), c+f)
		n += c + f
		if c == 0 {
			continue
		}
		// add only the rows this batch inserted: a count of the group's rows would overwrite what
		// live writers and expiry add or subtract meanwhile
		if _, err := database.RetryableExec(db.GetMainDB(), `UPDATE newsgroups SET message_count = COALESCE(message_count, 0) + ?,
			last_article = MAX(COALESCE(last_article, 0), ?), high_water = MAX(COALESCE(high_water, 0), ?) WHERE name = ?`,
			c, last, last, name); err != nil {
			return n, err
		}
	}
	return n, readErr
}

// backupColumns are articleColumns as read from the backup: the DATETIME columns as their stored
// text (the driver would turn them into time.Time and write them back in another format).
const backupColumns = `message_id, subject, from_header, CAST(date_sent AS TEXT), date_string, "references", bytes, lines,
	reply_count, path, headers_json, body_text, downloaded, CAST(imported_at AS TEXT), spam, hide`

// readBatches sends the backup's article rows (backupColumns) in article number order, up to
// chunkRows per batch, until there are no more rows or stop is closed.
func readBatches(bdb *sql.DB, out chan<- [][]any, stop <-chan struct{}) error {
	for last := int64(math.MinInt64); ; {
		rows, err := bdb.Query(`SELECT article_num, `+backupColumns+` FROM articles WHERE article_num > ? ORDER BY article_num LIMIT ?`, last, chunkRows)
		if err != nil {
			return err
		}
		var batch [][]any
		for rows.Next() {
			v, p := make([]any, 17), make([]any, 17)
			for i := range v {
				p[i] = &v[i]
			}
			if err = rows.Scan(p...); err != nil {
				break
			}
			n, ok := v[0].(int64)
			if !ok {
				err = fmt.Errorf("article_num %v is not an integer", v[0])
				break
			}
			last = n
			batch = append(batch, v[1:])
		}
		if err == nil {
			err = rows.Err()
		}
		if cerr := rows.Close(); err == nil {
			err = cerr
		}
		if err != nil || len(batch) == 0 {
			return err
		}
		select {
		case out <- batch:
		case <-stop:
			return nil
		}
	}
}

// writeBatch copies one batch of backup rows in one transaction: rows whose message-id the group
// does not have are numbered after the highest number the group ever handed out (article_num_seq,
// as the batch writer does; its trigger follows); an installed overview-only row (no body;
// downloaded=0 alone does not say so: older recover-db -reorder-by-datesent runs wrote complete rows with
// it) gets the article of the backup row with its message-id if that has a body, and keeps its
// number. It returns how many rows it inserted (c) and filled (f) and the highest number it gave (last).
func writeBatch(ctx context.Context, conn *sql.Conn, batch [][]any) (c, f, last int64, err error) {
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return 0, 0, 0, err
	}
	defer func() {
		if err != nil {
			_, rerr := conn.ExecContext(ctx, "ROLLBACK")
			c, f, last, err = 0, 0, 0, errors.Join(err, rerr)
		}
	}()
	var num int64
	if err = conn.QueryRowContext(ctx, `SELECT MAX(last_num, COALESCE((SELECT MAX(article_num) FROM articles), 0))
		FROM article_num_seq WHERE id = 1`).Scan(&num); err != nil {
		return
	}
	ins, err := conn.PrepareContext(ctx, `INSERT OR IGNORE INTO articles (article_num, `+articleColumns+`) VALUES (?`+strings.Repeat(", ?", 16)+`)`)
	if err != nil {
		return
	}
	defer ins.Close()
	fill, err := conn.PrepareContext(ctx, `UPDATE articles SET subject = ?, from_header = ?, date_sent = ?, date_string = ?,
		"references" = ?, bytes = ?, lines = ?, path = ?, headers_json = ?, body_text = ?, downloaded = ?
		WHERE message_id = ? AND COALESCE(body_text, '') = ''`)
	if err != nil {
		return
	}
	defer fill.Close()
	for _, v := range batch {
		var res sql.Result
		var k int64
		if body, _ := v[11].(string); body != "" {
			if res, err = fill.ExecContext(ctx, v[1], v[2], v[3], v[4], v[5], v[6], v[7], v[9], v[10], v[11], v[12], v[0]); err == nil {
				k, err = res.RowsAffected()
			}
			if err != nil {
				return
			}
			if k > 0 {
				f++
				continue
			}
		}
		if res, err = ins.ExecContext(ctx, append([]any{num + 1}, v...)...); err == nil {
			k, err = res.RowsAffected()
		}
		if err != nil {
			return
		}
		if k > 0 {
			num++
			c++
		}
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return c, f, num, err
}
