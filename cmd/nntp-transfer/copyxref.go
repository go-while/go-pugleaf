package main

import (
	"strings"
	"sync/atomic"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// Counters of copy/xref mode for the transfer summary.
var (
	copyXrefHidden atomic.Int64 // articles with hide > 0, not sent
	copyXrefNoXref atomic.Int64 // articles offered without a stored Xref (an xrefslave peer refuses them)
)

// copyXrefFilter returns articles unchanged when copy/xref mode is off. When it is on
// (common.CopyXrefMode, docs/copy-xref-mode.md) it drops the articles with hide > 0 (spam
// removed in pugleaf by hiding; booked as skipped on job) and counts the remaining ones
// without a stored Xref. Nil entries are kept for the caller to skip.
func copyXrefFilter(articles []*models.Article, job *nntp.CHTTJob) []*models.Article {
	if !common.CopyXrefMode {
		return articles
	}
	kept := articles[:0]
	for _, a := range articles {
		if a != nil && a.Hide > 0 {
			copyXrefHidden.Add(1)
			if job != nil && job.NGTProgress != nil {
				job.NGTProgress.Increment(nntp.IncrFLAG_SKIPPED, 1)
			}
			continue
		}
		if a != nil && common.HeaderValue(strings.Split(a.HeadersJSON, "\n"), "Xref") == "" {
			copyXrefNoXref.Add(1)
		}
		kept = append(kept, a)
	}
	return kept
}
