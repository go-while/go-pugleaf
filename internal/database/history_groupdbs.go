package database

// The group database check of the history index (plan history-v3 section 7): an empty history
// directory beside group databases with articles is most likely an unmounted history dataset,
// so the history index creates a new empty v3 index there only when the check says there is no
// such group database, or with -history-init (HistoryConfig.AllowInit).

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// HistoryInitFlagUsage is the help text of the -history-init flag of the tools that open the
// history index (passed to HistoryConfig.AllowInit).
const HistoryInitFlagUsage = "allow creating a new empty v3 history index although group databases with articles exist; use it for one start only, then remove it (kept in a unit file it disables the unmounted-dataset guard). Only for a deliberately empty history: convert an existing v2 index with history-rebuild -v3-migrate; without a v2 index, index the group databases with history-rebuild -v3-migrate -v3-migrate-from-groupdbs"

// GroupDBsHaveArticles implements history.GroupDBChecker: it reports whether the data
// directory holds a group database with articles. The history index calls it only when its
// directory is empty (no index yet), under its init lock.
//
// It looks at the main database first: a newsgroup with message_count > 0 or high_water > 0
// holds or held articles (high_water stays after every article expired, and the history keeps
// those message-ids). Only when no row says so, the group database files below <data>/db are
// opened read-only, until one has a row in articles: the counters of the main database can be
// stale or reset while the group databases are intact. An error means the check could not
// decide (the history then refuses the init).
func (db *Database) GroupDBsHaveArticles() (bool, error) {
	if db == nil || db.mainDB == nil || db.dbconfig == nil {
		return false, errors.New("group database check: the main database is not open")
	}
	return groupDBsHaveArticles(db.mainDB, filepath.Join(db.dbconfig.DataDir, "db"))
}

// groupDBsHaveArticles is GroupDBsHaveArticles with the main database and the group database
// directory given (tests).
func groupDBsHaveArticles(mainDB *sql.DB, groupDBDir string) (bool, error) {
	var has bool
	if err := RetryableQueryRowScan(mainDB,
		`SELECT EXISTS (SELECT 1 FROM newsgroups WHERE message_count > 0 OR high_water > 0)`, nil, &has); err != nil {
		return false, fmt.Errorf("group database check: main database: %w", err)
	}
	if has {
		log.Printf("[DATABASE] history init check: the main database lists newsgroups with articles")
		return true, nil
	}
	has, checked, err := groupDBFilesHaveArticles(groupDBDir)
	if err != nil {
		return false, err
	}
	if has {
		log.Printf("[DATABASE] history init check: a group database below %s has articles", groupDBDir)
	} else {
		log.Printf("[DATABASE] history init check: no group database with articles (%d group database files checked)", checked)
	}
	return has, nil
}

// groupDBCheckProgressEvery is how many group database files the check opens between two
// progress log lines (a walk over a large archive on HDDs can take a while).
const groupDBCheckProgressEvery = 1000

// isGroupDBHashDir reports whether name is a directory name of the group database layout:
// MD5Hash of the group name, 32 lowercase hex digits (see GroupDBFile).
func isGroupDBHashDir(name string) bool {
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

// groupDBFilesHaveArticles walks the group database layout <dir>/<md5 hex>/<name>.db (see
// GroupDBFile) and reports whether one of the files has a row in articles; it stops at the
// first. checked counts the files opened. A missing dir means no group database. Entries outside
// the layout (lost+found of an own file system, stray files) are not looked at; a dangling or
// unreadable directory or file entry is skipped and logged; empty files (0 bytes) are skipped.
// Symlinked directories and files are followed. A group database file that opens but cannot
// be queried (no articles table) is an error: the check cannot decide.
func groupDBFilesHaveArticles(dir string) (has bool, checked int, err error) {
	hashDirs, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("group database check: %w", err)
	}
	skipped := 0
	skip := func(path string, err error) {
		skipped++
		log.Printf("[DATABASE] history init check: skipped %s: %v", path, err)
	}
	defer func() {
		if skipped > 0 {
			log.Printf("[DATABASE] history init check: %d unreadable or dangling entries below %s skipped", skipped, dir)
		}
	}()
	for _, hd := range hashDirs {
		if !isGroupDBHashDir(hd.Name()) {
			continue
		}
		sub := filepath.Join(dir, hd.Name())
		info, err := os.Stat(sub)
		if err != nil {
			skip(sub, err)
			continue
		}
		if !info.IsDir() {
			continue
		}
		files, err := os.ReadDir(sub)
		if err != nil {
			skip(sub, err)
			continue
		}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".db") {
				continue
			}
			path := filepath.Join(sub, f.Name())
			info, err := os.Stat(path)
			if err != nil {
				skip(path, err)
				continue
			}
			if !info.Mode().IsRegular() || info.Size() == 0 {
				continue
			}
			checked++
			if checked%groupDBCheckProgressEvery == 0 {
				log.Printf("[DATABASE] history init check: %d group database files checked, none with articles yet", checked)
			}
			has, err := groupDBFileHasArticles(path)
			if err != nil {
				return false, checked, fmt.Errorf("group database check: %s: %w", path, err)
			}
			if has {
				return true, checked, nil
			}
		}
	}
	return false, checked, nil
}

// groupDBFileHasArticles opens a group database read-only (never created, no pragmas of the
// group pool) and reports whether its articles table has a row.
func groupDBFileHasArticles(path string) (bool, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(absPath), RawQuery: "mode=ro&_busy_timeout=10000"}
	gdb, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		return false, err
	}
	gdb.SetMaxOpenConns(1)
	var has bool
	err = RetryableQueryRowScan(gdb, `SELECT EXISTS (SELECT 1 FROM articles LIMIT 1)`, nil, &has)
	if cerr := gdb.Close(); cerr != nil && err == nil {
		err = cerr
	}
	return has, err
}
