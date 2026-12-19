package main

import (
	"database/sql"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// Counters of copy/xref mode for the transfer summary.
var (
	copyXrefHidden atomic.Int64 // articles with hide > 0 (in any local group of a crosspost), not sent
	copyXrefNoXref atomic.Int64 // loaded articles without a stored Xref (an xrefslave peer refuses them)
)

// copyXrefFilter returns articles unchanged when copy/xref mode is off. When it is on
// (common.CopyXrefMode, docs/copy-xref-mode.md) it drops the articles with hide > 0, also a
// crosspost whose copy in another local group has hide > 0 (spam removed in pugleaf by
// hiding; booked as skipped on job), and counts the remaining ones without a stored Xref.
// Nil entries are kept for the caller to skip.
func copyXrefFilter(db *database.Database, articles []*models.Article, job *nntp.CHTTJob) []*models.Article {
	if !common.CopyXrefMode {
		return articles
	}
	own := ""
	if job != nil && job.Newsgroup != nil {
		own = *job.Newsgroup
	}
	kept := articles[:0]
	for _, a := range articles {
		if a == nil {
			kept = append(kept, a)
			continue
		}
		lines := strings.Split(a.HeadersJSON, "\n")
		hidden := a.Hide > 0
		if !hidden {
			var err error
			if hidden, err = copyXrefHiddenElsewhere(db, a.MessageID, common.HeaderValue(lines, "Newsgroups"), own); err != nil {
				// not sent now (it may be hidden in the group that could not be read), booked
				// as retry: the progress DB then keeps the group open for the next run
				log.Printf("[TRANSFER] copy/xref mode: retry '%s' later: hide check of its crosspost groups failed: %v", a.MessageID, err)
				if job != nil && job.NGTProgress != nil {
					job.NGTProgress.Increment(nntp.IncrFLAG_RETRY, 1)
				}
				continue
			}
		}
		if hidden {
			copyXrefHidden.Add(1)
			if job != nil && job.NGTProgress != nil {
				job.NGTProgress.Increment(nntp.IncrFLAG_SKIPPED, 1)
			}
			continue
		}
		if common.HeaderValue(lines, "Xref") == "" {
			copyXrefNoXref.Add(1)
		}
		kept = append(kept, a)
	}
	return kept
}

// copyXrefHiddenElsewhere reports whether the article messageID, loaded from group own, has a
// copy with hide > 0 in another local group named in its Newsgroups value (hide is per group
// row). The value is split like the importer does (common.SeparatorRegex), and every local
// group whose name matches a listed one case-insensitively is checked (mixed-case variants
// can coexist); names this database does not carry are skipped.
func copyXrefHiddenElsewhere(db *database.Database, messageID, newsgroups, own string) (bool, error) {
	var listed []string
	for _, name := range common.SeparatorRegex.Split(newsgroups, -1) {
		if name = strings.TrimSpace(name); name != "" {
			listed = append(listed, name)
		}
	}
	if len(listed) < 2 {
		return false, nil // not a crosspost
	}
	var locals []string
	for _, name := range listed {
		matches, err := copyXrefLocalGroups(db, name)
		if err != nil {
			return false, err
		}
		locals = append(locals, matches...)
	}
	seen := map[string]bool{own: true}
	for _, name := range locals {
		if seen[name] {
			continue
		}
		seen[name] = true
		gdb, err := db.GetGroupDB(name)
		if err != nil {
			return false, err
		}
		var hide int
		err = database.RetryableQueryRowScan(gdb.DB, "SELECT hide FROM articles WHERE message_id = ?", []interface{}{messageID}, &hide)
		gdb.Return()
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if hide > 0 {
			return true, nil
		}
	}
	return false, nil
}

// copyXrefGroupCache memoizes copyXrefLocalGroups for the transfer run, keyed by the lower-case
// name: the newsgroups table does not change during a transfer, and the workers run
// concurrently.
var copyXrefGroupCache = struct {
	mu sync.Mutex
	m  map[string][]string
}{m: make(map[string][]string)}

// copyXrefLocalGroups returns the names of the local newsgroups that match name
// case-insensitively (memoized in copyXrefGroupCache; errors are not cached).
func copyXrefLocalGroups(db *database.Database, name string) ([]string, error) {
	key := strings.ToLower(name)
	copyXrefGroupCache.mu.Lock()
	names, ok := copyXrefGroupCache.m[key]
	copyXrefGroupCache.mu.Unlock()
	if ok {
		return names, nil
	}
	rows, err := database.RetryableQuery(db.GetMainDB(), "SELECT name FROM newsgroups WHERE name = ? COLLATE NOCASE", name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	copyXrefGroupCache.mu.Lock()
	copyXrefGroupCache.m[key] = names
	copyXrefGroupCache.mu.Unlock()
	return names, nil
}
