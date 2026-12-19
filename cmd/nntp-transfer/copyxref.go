package main

import (
	"database/sql"
	"errors"
	"log"
	"strings"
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
				// not sent: it may be hidden in the group that could not be read
				log.Printf("[TRANSFER] copy/xref mode: skip '%s': hide check of its crosspost groups failed: %v", a.MessageID, err)
				if job != nil && job.NGTProgress != nil {
					job.NGTProgress.Increment(nntp.IncrFLAG_SKIPPED, 1)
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
// copy with hide > 0 in another group of its Newsgroups value that this database carries
// (hide is per group row). Names this database does not carry are skipped.
func copyXrefHiddenElsewhere(db *database.Database, messageID, newsgroups, own string) (bool, error) {
	for _, name := range strings.Split(newsgroups, ",") {
		name = strings.TrimSpace(name)
		if name == "" || name == own {
			continue
		}
		if _, err := db.GetNewsgroupID(name); errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return false, err
		}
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
