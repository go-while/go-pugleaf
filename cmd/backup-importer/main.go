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
	groups := flag.String("groups", "", "only these groups: comma-separated names or shell patterns (comp.lang.*,sci.misc)")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, `Usage: backup-importer -backup DIR -data DIR [-groups LIST]
  Copies the articles of the backup's groups (its newsgroups table) that the installed data directory
  does not have (by message-id) and creates missing groups. Running it again copies nothing twice; the
  backup must not change meanwhile. No threads and no history are written: run recover-db -group G
  -rebuild-threads for each group afterwards, and history-rebuild if the history index is used.
`)
		flag.PrintDefaults()
	}
	flag.Parse()
	if *backup == "" || *data == "" || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	database.NO_CACHE_BOOT = true
	log.Printf("[BACKUP-IMPORT] go-pugleaf backup-importer (version %s): %s into %s", appVersion, *backup, *data)
	if err := run(*backup, *data, *groups); err != nil {
		log.Printf("[BACKUP-IMPORT] %v", err)
		os.Exit(1)
	}
}

// readOnlyURI is the URI of a backup database file (an absolute path): read-only and immutable,
// so SQLite writes nothing next to it.
func readOnlyURI(file string) string {
	return (&url.URL{Scheme: "file", Path: file, RawQuery: "mode=ro&immutable=1"}).String()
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
	failed := 0
	for _, g := range groups {
		name := g[0]
		if !selected(name, groupsFlag) {
			continue
		}
		n, err := copyGroup(db, backupDir, name, g[1])
		if err != nil {
			log.Printf("[BACKUP-IMPORT] '%s' failed: %v", name, err)
			failed++
			continue
		}
		log.Printf("[BACKUP-IMPORT] '%s': %d articles copied", name, n)
	}
	if failed > 0 {
		return fmt.Errorf("%d groups failed", failed)
	}
	return nil
}

// backupNewsgroups reads name and description of every row of the backup's newsgroups table.
func backupNewsgroups(backupDir string) ([][2]string, error) {
	bdb, err := sql.Open("sqlite3", readOnlyURI(filepath.Join(backupDir, "cfg", "pugleaf.sq3")))
	if err != nil {
		return nil, err
	}
	defer bdb.Close()
	rows, err := bdb.Query("SELECT name, COALESCE(description, '') FROM newsgroups ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var groups [][2]string
	for rows.Next() {
		var g [2]string
		if err := rows.Scan(&g[0], &g[1]); err != nil {
			return nil, err
		}
		groups = append(groups, g)
	}
	return groups, rows.Err()
}

// selected reports whether -groups selects name ("" selects every group).
func selected(name, groupsFlag string) bool {
	if groupsFlag == "" {
		return true
	}
	for _, p := range strings.Split(groupsFlag, ",") {
		if ok, _ := path.Match(strings.TrimSpace(p), name); ok {
			return true
		}
	}
	return false
}

// copyGroup copies the articles of one backup group the installed group does not have and
// returns how many were copied. A group without a backup database or without rows is skipped;
// a group the installed main database does not have is created.
func copyGroup(db *database.Database, backupDir, name, desc string) (n int64, err error) {
	file := database.GroupDBFile(backupDir, name)
	if _, err := os.Stat(file); err != nil {
		log.Printf("[BACKUP-IMPORT] '%s' skipped: no group database in the backup", name)
		return 0, nil
	}
	uri := readOnlyURI(file)
	bdb, err := sql.Open("sqlite3", uri)
	if err != nil {
		return 0, err
	}
	var hasRows bool
	err = bdb.QueryRow("SELECT EXISTS (SELECT 1 FROM articles)").Scan(&hasRows)
	if cerr := bdb.Close(); err == nil {
		err = cerr
	}
	if err != nil || !hasRows {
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
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return 0, err
	}
	// numbered after the highest number the group ever handed out (article_num_seq, as the batch
	// writer does; its trigger follows), in the backup's order. The SELECT reads main.articles,
	// so SQLite runs it to its end before it inserts the first row.
	res, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO main.articles (article_num, `+articleColumns+`)
		SELECT (SELECT MAX(last_num, COALESCE((SELECT MAX(article_num) FROM main.articles), 0)) FROM main.article_num_seq WHERE id = 1)
			+ ROW_NUMBER() OVER (ORDER BY article_num), `+articleColumns+` FROM bak.articles
		WHERE message_id NOT IN (SELECT message_id FROM main.articles) ORDER BY article_num`)
	if err == nil {
		n, err = res.RowsAffected()
	}
	if err == nil {
		_, err = conn.ExecContext(ctx, "COMMIT")
	}
	if err != nil {
		_, rerr := conn.ExecContext(ctx, "ROLLBACK")
		return 0, errors.Join(err, rerr)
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
