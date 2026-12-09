package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
	_ "github.com/mattn/go-sqlite3" // SQLite3 driver ("sqlite3")
)

// The backup is an old go-pugleaf data folder (rocksolid-us-2025-09-03 was made by v0.4.7):
//
//	<backup>/cfg/pugleaf.sq3            main database (newsgroups: name, description)
//	<backup>/db/<md5(name)>/<sanitized name>.db   one database per group
//
// Its group databases have the articles table of migration 0001_single_db_schema.sql
// (article_num, message_id, ..., path, headers_json, body_text, downloaded, ..., spam, hide);
// headers_json holds the header lines of the article joined by "\n" (not JSON), body_text the
// body lines joined by "\n", path the Path the old instance stored (its own hostname in front
// of the Path header). A row without headers_json is an overview row (XOVER data, the article
// was never downloaded) and holds no article to import.
//
// Every file of the backup is opened strictly read-only: "mode=ro&immutable=1", so SQLite
// neither writes nor creates a file (no -shm, no -wal, no journal) next to it. A database with a
// pending write-ahead log or a hot rollback journal (a non-empty -wal or -journal beside it)
// would be read stale that way: it is copied into a temporary directory first (with its -wal or
// -journal) and SQLite applies the log to the copy, never to the backup.

// backupGroup is one group database of the backup.
type backupGroup struct {
	Name        string // newsgroup name
	Description string // from the backup's newsgroups table ("" when unknown)
	File        string // path of the group database in the backup
}

// backupScan is what scanBackup found in the backup folder.
type backupScan struct {
	Groups   []backupGroup // sorted by name
	Unmapped []string      // group database files whose newsgroup name could not be found
}

// fileDSN builds the SQLite URI of a database file with the parameters q (the absolute path
// goes through net/url, so a directory name with "?", "#" or "%" still addresses the file it
// names).
func fileDSN(path string, q url.Values) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	u := url.URL{Scheme: "file", Path: abs, RawQuery: q.Encode()}
	return u.String(), nil
}

// readOnlyDSN builds the read-only URI of a database file (fileDSN).
func readOnlyDSN(path string, immutable bool) (string, error) {
	q := url.Values{}
	q.Set("mode", "ro")
	if immutable {
		q.Set("immutable", "1")
	}
	return fileDSN(path, q)
}

// nonEmptyFile reports whether path exists and holds at least one byte.
func nonEmptyFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Size() > 0
}

// openSQLite opens dsn with one connection and pings it.
func openSQLite(dsn string) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		if cerr := db.Close(); cerr != nil {
			return nil, fmt.Errorf("%w (close: %v)", err, cerr)
		}
		return nil, err
	}
	return db, nil
}

// openBackupDB opens a database file of the backup without ever writing to the backup (see the
// package comment). The returned close function closes the database and removes a temporary
// copy; it is never nil when err is nil.
func openBackupDB(path, tmpDir string) (*sql.DB, func() error, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", path)
	}
	var sidecars []string
	for _, suffix := range []string{"-wal", "-journal"} {
		if nonEmptyFile(path + suffix) {
			sidecars = append(sidecars, suffix)
		}
	}
	if len(sidecars) == 0 {
		dsn, err := readOnlyDSN(path, true)
		if err != nil {
			return nil, nil, err
		}
		db, err := openSQLite(dsn)
		if err != nil {
			return nil, nil, err
		}
		return db, db.Close, nil
	}

	// a pending log: read a copy, SQLite applies the log there
	dir, err := os.MkdirTemp(tmpDir, "backup-importer-")
	if err != nil {
		return nil, nil, fmt.Errorf("temporary copy of %s: %w", path, err)
	}
	removeDir := func() error { return os.RemoveAll(dir) }
	copyPath := filepath.Join(dir, filepath.Base(path))
	for _, suffix := range append([]string{""}, sidecars...) {
		if err := copyFile(path+suffix, copyPath+suffix); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("temporary copy of %s%s: %w", path, suffix, err), removeDir())
		}
	}
	log.Printf("[BACKUP-IMPORT] %s has a pending %s: reading a temporary copy in %s", path, strings.Join(sidecars, "/"), dir)
	// the copy is ours: a read-write open lets SQLite recover the log into it (mode=rw: an
	// existing file only, never a new empty database)
	dsn, err := fileDSN(copyPath, url.Values{"mode": {"rw"}, "_busy_timeout": {"30000"}})
	if err != nil {
		return nil, nil, errors.Join(err, removeDir())
	}
	db, err := openSQLite(dsn)
	if err != nil {
		return nil, nil, errors.Join(err, removeDir())
	}
	return db, func() error { return errors.Join(db.Close(), removeDir()) }, nil
}

// copyFile copies the regular file src to dst (created, mode 0600).
func copyFile(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, in.Close()) }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		return errors.Join(err, out.Close())
	}
	return out.Close()
}

// groupFileKey is the key of a group database below <data>/db: "<md5 dir>/<file stem>".
func groupFileKey(name string) string {
	return database.MD5Hash(name) + "/" + database.SanitizeGroupName(name)
}

// isMD5Dir reports whether name looks like the md5 directory of a group database.
func isMD5Dir(name string) bool {
	if len(name) != 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// readBackupNewsgroups reads name and description of every newsgroup of the backup's main
// database, keyed by groupFileKey. Only these two columns are read (the main database also
// holds users and settings, which this tool never reads). A backup without a main database
// returns an empty map: the names then come from the articles (nameFromArticles).
func readBackupNewsgroups(backupDir, tmpDir string) (map[string]backupGroup, error) {
	names := make(map[string]backupGroup)
	path := filepath.Join(backupDir, "cfg", "pugleaf.sq3")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		log.Printf("[BACKUP-IMPORT] %s does not exist: group names are taken from the articles", path)
		return names, nil
	}
	db, closeDB, err := openBackupDB(path, tmpDir)
	if err != nil {
		return nil, fmt.Errorf("backup main database: %w", err)
	}
	rows, err := database.RetryableQuery(db, "SELECT name, COALESCE(description, '') FROM newsgroups")
	if err != nil {
		return nil, errors.Join(fmt.Errorf("backup main database: newsgroups: %w", err), closeDB())
	}
	for rows.Next() {
		var g backupGroup
		if err := rows.Scan(&g.Name, &g.Description); err != nil {
			return nil, errors.Join(fmt.Errorf("backup main database: newsgroups: %w", err), rows.Close(), closeDB())
		}
		if common.IsValidGroupName(g.Name) {
			names[groupFileKey(g.Name)] = g
		}
	}
	err = errors.Join(rows.Err(), rows.Close())
	if cerr := closeDB(); cerr != nil {
		err = errors.Join(err, cerr)
	}
	if err != nil {
		return nil, fmt.Errorf("backup main database: newsgroups: %w", err)
	}
	return names, nil
}

// nameFromArticlesRows is how many articles nameFromArticles reads at most.
const nameFromArticlesRows = 200

// nameFromArticles finds the name of a group database that the backup's main database does
// not list: the first group of the Newsgroups headers of its first articles whose md5 and
// sanitized form give the file's key. "" when none does.
func nameFromArticles(file, key, tmpDir string) (string, error) {
	db, closeDB, err := openBackupDB(file, tmpDir)
	if err != nil {
		return "", err
	}
	name, err := func() (string, error) {
		rows, err := database.RetryableQuery(db, "SELECT headers_json FROM articles WHERE headers_json IS NOT NULL ORDER BY article_num LIMIT ?", nameFromArticlesRows)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		for rows.Next() {
			var head string
			if err := rows.Scan(&head); err != nil {
				return "", err
			}
			value := common.HeaderValue(strings.Split(head, "\n"), "Newsgroups")
			for _, g := range common.SeparatorRegex.Split(value, -1) {
				if g = strings.TrimSpace(g); g != "" && common.IsValidGroupName(g) && groupFileKey(g) == key {
					return g, nil
				}
			}
		}
		return "", rows.Err()
	}()
	if cerr := closeDB(); cerr != nil {
		err = errors.Join(err, cerr)
	}
	return name, err
}

// scanBackup lists the group databases of the backup (<backup>/db/<md5>/<name>.db) and finds
// the newsgroup name of each: from the backup's main database, else from its articles.
// It reads two directory levels and nothing else of the tree.
func scanBackup(backupDir, tmpDir string) (*backupScan, error) {
	names, err := readBackupNewsgroups(backupDir, tmpDir)
	if err != nil {
		return nil, err
	}
	dbDir := filepath.Join(backupDir, "db")
	dirs, err := os.ReadDir(dbDir)
	if err != nil {
		return nil, fmt.Errorf("backup group databases: %w", err)
	}
	scan := &backupScan{}
	for _, d := range dirs {
		if !d.IsDir() || !isMD5Dir(d.Name()) {
			continue
		}
		files, err := os.ReadDir(filepath.Join(dbDir, d.Name()))
		if err != nil {
			return nil, fmt.Errorf("backup group databases: %w", err)
		}
		for _, f := range files {
			stem, ok := strings.CutSuffix(f.Name(), ".db")
			if !ok || !f.Type().IsRegular() || stem == "" {
				continue
			}
			file := filepath.Join(dbDir, d.Name(), f.Name())
			key := d.Name() + "/" + stem
			if g, ok := names[key]; ok {
				g.File = file
				scan.Groups = append(scan.Groups, g)
				continue
			}
			name, err := nameFromArticles(file, key, tmpDir)
			if err != nil {
				log.Printf("[BACKUP-IMPORT] %s: no name in the backup's newsgroups, reading its articles failed: %v", file, err)
			}
			if name == "" {
				scan.Unmapped = append(scan.Unmapped, file)
				continue
			}
			scan.Groups = append(scan.Groups, backupGroup{Name: name, File: file})
		}
	}
	sort.Slice(scan.Groups, func(i, j int) bool { return scan.Groups[i].Name < scan.Groups[j].Name })
	sort.Strings(scan.Unmapped)
	return scan, nil
}

// backupRow is one row of a backup group's articles table.
type backupRow struct {
	Num     int64
	MsgID   string
	Head    string // headers_json: the header lines joined by "\n"
	Body    string // body_text
	Path    string // the Path the old instance stored
	Article bool   // the row holds an article (a header block), not just overview data
}

// The queries of a backup group: a page of rows after article number ? in number order, and
// the rows of a list of article numbers. The check's page query reads no body: whether a row
// holds a header block is computed in SQL; it reads the data of the missing rows only.
const (
	backupDataColumns  = `article_num, message_id, COALESCE(headers_json, ''), COALESCE(body_text, ''), COALESCE(path, '')`
	queryBackupPage    = `SELECT ` + backupDataColumns + ` FROM articles WHERE article_num > ? ORDER BY article_num LIMIT ?`
	queryBackupPageIDs = `SELECT article_num, message_id, (headers_json IS NOT NULL AND headers_json <> '')
		FROM articles WHERE article_num > ? ORDER BY article_num LIMIT ?`
)

// readBackupPage reads at most limit rows after article number after; withData also reads
// the header block, the body and the path (for the import).
func readBackupPage(db *sql.DB, after int64, limit int, withData bool) ([]backupRow, error) {
	query := queryBackupPageIDs
	if withData {
		query = queryBackupPage
	}
	return scanBackupRows(db, withData, query, after, limit)
}

// readBackupRows reads the rows with the article numbers nums (at most database.MaxDBbatchCap,
// well below SQLite's bound on host parameters) with their data, in number order.
func readBackupRows(db *sql.DB, nums []int64) ([]backupRow, error) {
	if len(nums) == 0 {
		return nil, nil
	}
	var q strings.Builder
	q.WriteString("SELECT " + backupDataColumns + " FROM articles WHERE article_num IN (")
	args := make([]any, len(nums))
	for i, n := range nums {
		if i > 0 {
			q.WriteByte(',')
		}
		q.WriteByte('?')
		args[i] = n
	}
	q.WriteString(") ORDER BY article_num")
	return scanBackupRows(db, true, q.String(), args...)
}

// scanBackupRows runs query and scans its rows: with the data columns (backupDataColumns) or
// the three columns of queryBackupPageIDs.
func scanBackupRows(db *sql.DB, withData bool, query string, args ...any) ([]backupRow, error) {
	rows, err := database.RetryableQuery(db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var page []backupRow
	for rows.Next() {
		var r backupRow
		if withData {
			if err := rows.Scan(&r.Num, &r.MsgID, &r.Head, &r.Body, &r.Path); err != nil {
				return nil, err
			}
			r.Article = r.Head != ""
		} else if err := rows.Scan(&r.Num, &r.MsgID, &r.Article); err != nil {
			return nil, err
		}
		if r.MsgID == "" {
			r.Article = false
		}
		page = append(page, r)
	}
	return page, rows.Err()
}

// oldDefaultPath is the path column's default of the old schema (no Path known).
const oldDefaultPath = "not-for-mail"

// buildArticle turns a backup row into the processor's article: the stored header lines, an
// empty line and the stored body lines, parsed like a fetched article
// (nntp.ParseLegacyArticleLines). Empty lines inside the stored header block are dropped (they
// would end it). The Path is the one the old instance stored (its hostname in front of the
// article's Path header), so that hop stays in the Path; the processor puts the local hostname
// in front of it and writes it into the stored header block, as for every fetched article.
func buildArticle(r backupRow) (*models.Article, error) {
	head := strings.Split(r.Head, "\n")
	lines := make([]string, 0, len(head)+1+strings.Count(r.Body, "\n")+1)
	for _, l := range head {
		if strings.TrimRight(l, "\r") != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("empty header block")
	}
	lines = append(lines, "")
	if r.Body != "" {
		lines = append(lines, strings.Split(r.Body, "\n")...)
	}
	art, err := nntp.ParseLegacyArticleLines(r.MsgID, lines, true)
	if err != nil {
		return nil, err
	}
	if p := strings.TrimSpace(r.Path); p != "" && p != oldDefaultPath && !strings.ContainsAny(p, " \t\r\n") {
		art.Path = p
	}
	return art, nil
}
