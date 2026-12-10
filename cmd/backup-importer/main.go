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
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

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
	groups := flag.String("groups", "", "groups to copy, in name order: patterns separated by space, ',' or ';', each a name, a shell pattern (comp.lang.*, sci.m*), '$all', or '!pattern' to exclude; the last matching pattern decides (default: empty = all)")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, `Usage: backup-importer -backup DIR -data DIR [-groups LIST]
  Copies the articles of the backup's groups (its newsgroups table) that the installed data directory
  does not have (by message-id); a group it does not have is created (active, posting allowed). Each
  copied backup group database is listed in DATA/backup-import.db and skipped by later runs (delete its
  row to copy it again). The backup must not change meanwhile. No threads and no history are written: run recover-db
  -group G -rebuild-threads for each group afterwards, and history-rebuild if the history index is used.
`)
		flag.PrintDefaults()
	}
	flag.Parse()
	if *backup == "" || *data == "" || flag.NArg() > 0 {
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

// chunkRows is how many backup article numbers one transaction copies (bounds its memory); a
// variable for the tests.
var chunkRows int64 = 1000

// stat counts the backup articles checked and copied over the whole run; logState prints the
// speeds since its last line each time one of them passes another 1000.
var stat struct {
	checked, copied, lastChecked, lastCopied int64
	last                                     time.Time
}

func logState(checked, copied int64) {
	if stat.last.IsZero() {
		stat.last = time.Now()
	}
	stat.checked += checked
	stat.copied += copied
	if stat.checked/1000 == stat.lastChecked/1000 && stat.copied/1000 == stat.lastCopied/1000 {
		return
	}
	sec := time.Since(stat.last).Seconds()
	log.Printf("[BACKUP-IMPORT] state: checked %d (%.0f/s), copied %d (%.0f/s)", stat.checked,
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
	failed := 0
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
		n, err := copyGroup(db, backupDir, name, g[1])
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

// backupNewsgroups reads name and description of every row of the backup's newsgroups table,
// from a temporary copy of the backup's main database, where SQLite applies a pending -wal or
// -journal (the backup's main database often has one).
func backupNewsgroups(backupDir string) (groups [][2]string, err error) {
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
		b, err := os.ReadFile(src + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			err = os.WriteFile(dst+suffix, b, 0o600)
		}
		if err != nil {
			return nil, err
		}
	}
	bdb, err := sql.Open("sqlite3", (&url.URL{Scheme: "file", Path: dst}).String())
	if err != nil {
		return nil, err
	}
	defer bdb.Close()
	rows, err := bdb.Query("SELECT name, COALESCE(description, '') FROM newsgroups ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var g [2]string
		if err := rows.Scan(&g[0], &g[1]); err != nil {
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

// copyGroup copies the articles of one backup group the installed group does not have and
// returns how many were copied (also into installed overview-only rows). A group without a backup database or without rows is skipped;
// a group the installed main database does not have is created.
func copyGroup(db *database.Database, backupDir, name, desc string) (n int64, err error) {
	file := database.GroupDBFile(backupDir, name)
	if _, err := os.Stat(file); err != nil {
		log.Printf("[BACKUP-IMPORT] '%s' skipped: no group database in the backup", name)
		return 0, nil
	}
	for _, suffix := range []string{"-wal", "-journal"} {
		if st, err := os.Stat(file + suffix); err == nil && st.Size() > 0 {
			return 0, fmt.Errorf("not copied: %s has a pending %s that would not be read (apply it in a copy of the backup first)", file, suffix)
		}
	}
	// read-only and immutable: SQLite writes nothing next to the backup file (an absolute path)
	uri := (&url.URL{Scheme: "file", Path: file, RawQuery: "mode=ro&immutable=1"}).String()
	bdb, err := sql.Open("sqlite3", uri)
	if err != nil {
		return 0, err
	}
	var lo, hi sql.NullInt64
	err = bdb.QueryRow("SELECT MIN(article_num), MAX(article_num) FROM articles").Scan(&lo, &hi)
	if cerr := bdb.Close(); err == nil {
		err = cerr
	}
	if err != nil || !lo.Valid {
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
	conn, err := groupDB.DB.Conn(ctx) // ATTACH holds for one connection only
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS bak", uri); err != nil {
		return 0, err
	}
	defer func() {
		if _, derr := conn.ExecContext(ctx, "DETACH DATABASE bak"); derr != nil && err == nil {
			err = derr
		}
	}()
	// chunkRows backup article numbers (so at most as many rows) at a time, each chunk in its own
	// transaction, numbered after the highest number the group ever handed out (article_num_seq,
	// as the batch writer does; its trigger follows)
	for start := lo.Int64; ; start += chunkRows {
		end := hi.Int64 // no overflow near either end of the number range
		if hi.Int64-start >= chunkRows {
			end = start + chunkRows - 1
		}
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return n, err
		}
		// an installed overview-only row (no body; downloaded=0 alone does not say so: recover-db
		// -reorder-by-datesent writes complete rows with it) gets the article of the backup row with
		// its message-id if that has a body, and keeps its number
		var c, f int64
		res, err := conn.ExecContext(ctx, `UPDATE main.articles AS a SET subject = b.subject, from_header = b.from_header,
			date_sent = b.date_sent, date_string = b.date_string, "references" = b."references", bytes = b.bytes, lines = b.lines,
			path = b.path, headers_json = b.headers_json, body_text = b.body_text, downloaded = b.downloaded
			FROM bak.articles AS b WHERE b.message_id = a.message_id AND COALESCE(a.body_text, '') = ''
			AND COALESCE(b.body_text, '') <> '' AND b.article_num BETWEEN ? AND ?`, start, end)
		if err == nil {
			f, err = res.RowsAffected()
		}
		if err == nil {
			res, err = conn.ExecContext(ctx, `INSERT OR IGNORE INTO main.articles (article_num, `+articleColumns+`)
			SELECT (SELECT MAX(last_num, COALESCE((SELECT MAX(article_num) FROM main.articles), 0)) FROM main.article_num_seq WHERE id = 1)
				+ ROW_NUMBER() OVER (ORDER BY article_num), `+articleColumns+` FROM bak.articles b
			WHERE b.article_num BETWEEN ? AND ?
				AND NOT EXISTS (SELECT 1 FROM main.articles m WHERE m.message_id = b.message_id)
			ORDER BY article_num`, start, end)
		}
		if err == nil {
			c, err = res.RowsAffected()
		}
		var k int64
		if err == nil {
			err = conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM bak.articles WHERE article_num BETWEEN ? AND ?", start, end).Scan(&k)
		}
		if err == nil {
			_, err = conn.ExecContext(ctx, "COMMIT")
		}
		if err != nil {
			_, rerr := conn.ExecContext(ctx, "ROLLBACK")
			return n, errors.Join(err, rerr)
		}
		logState(k, c+f)
		if n += c + f; end == hi.Int64 {
			break
		}
	}
	// the counters of the main database from the group database as it is now (also right after
	// a run that stopped between the copy and this update)
	var count, last int64
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(MAX(article_num), 0) FROM main.articles").Scan(&count, &last); err != nil {
		return n, err
	}
	_, err = database.RetryableExec(db.GetMainDB(), `UPDATE newsgroups SET message_count = ?,
		last_article = MAX(COALESCE(last_article, 0), ?), high_water = MAX(COALESCE(high_water, 0), ?) WHERE name = ?`,
		count, last, last, name)
	return n, err
}
