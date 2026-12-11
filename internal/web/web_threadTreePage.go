// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"database/sql"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// The legacy tree views /groups/{group}/tree/{threadRoot} and /{section}/{group}/tree/{threadRoot}
// redirect to the reader's thread view. The unused /api/thread-tree route is gone (Gemini audit
// H-12, 2026-12-11).

// threadTreePage answers the legacy tree view /groups/{group}/tree/{threadRoot} with a
// permanent redirect to the reader's thread view /groups/{group}/threads/{threadRoot}. The
// group access check (404) and the number check (400) come first, as before; whether the
// thread exists (or is hidden) is decided by the thread view, so the redirect itself tells
// nothing about the root.
func (s *WebServer) threadTreePage(c *Context) {
	groupName := c.Param("group")

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccess(c, groupName) {
		return // Error response already sent by checkGroupAccess
	}

	threadRoot, err := strconv.ParseInt(c.Param("threadRoot"), 10, 64)
	if err != nil {
		s.renderError(c, http.StatusBadRequest, "Invalid Thread", "Invalid thread root parameter")
		return
	}
	c.Redirect(http.StatusMovedPermanently, "/groups/"+url.PathEscape(groupName)+"/threads/"+strconv.FormatInt(threadRoot, 10))
}

// sectionThreadTreePage answers the section tree view /{section}/{group}/tree/{threadRoot}
// with a permanent redirect to /groups/{group}/threads/{threadRoot}, after the section
// membership and group checks (404) and the number check (400), as before.
func (s *WebServer) sectionThreadTreePage(c *Context) {
	section := c.Param("section")
	// The group parameter is the full group name, like in the other section routes
	groupName := c.Param("group")

	// Unknown sections are rejected by sectionValidationMiddleware.
	// Section + group membership check before anything else
	if _, ok := s.sectionGroupAllowed(c, section, groupName); !ok {
		return // Error response already sent by sectionGroupAllowed
	}

	threadRoot, err := strconv.ParseInt(c.Param("threadRoot"), 10, 64)
	if err != nil {
		s.renderError(c, http.StatusBadRequest, "Invalid Thread", "Invalid thread root parameter")
		return
	}
	c.Redirect(http.StatusMovedPermanently, "/groups/"+url.PathEscape(groupName)+"/threads/"+strconv.FormatInt(threadRoot, 10))
}

// Subject of the placeholder overview treeOverviewFiller gives a node whose article row exists
// but whose overview could not be read.
const treeOverviewUnavailable = "[overview not available]"

// treeOverviewFiller returns the function the reader uses for a node without an overview
// (an overview that cannot be loaded would otherwise show "Unknown Subject" and could not tell a
// hidden article from a visible one). It reads the overview
// once more; when that fails for another reason than a missing row, it reads the spam and hide
// counters (GetArticleFlags, as the article routes do) and returns a placeholder that carries
// them. So a hidden article stays hidden for non-admins even when its overview does not load,
// and a visible placeholder links to an article page that exists, where an admin can hide it
// as usual. A missing row (expired or never stored) returns nil: the node keeps "Unknown
// Subject" and its link answers the article page's "Article #N not found in group" message.
// With enabled false the filler is nil.
func (s *WebServer) treeOverviewFiller(groupDB *database.GroupDB, enabled bool) func(articleNum int64) *models.Overview {
	if !enabled || groupDB == nil {
		return nil
	}
	return func(articleNum int64) *models.Overview {
		ov, err := s.DB.GetOverviewByArticleNum(groupDB, articleNum)
		if err == nil {
			return ov
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		spam, hide, ferr := s.DB.GetArticleFlags(groupDB, articleNum)
		if ferr != nil {
			if !errors.Is(ferr, sql.ErrNoRows) {
				log.Printf("[WEB]: thread tree: overview and flags of article %d unavailable: %v / %v", articleNum, err, ferr)
			}
			return nil
		}
		return &models.Overview{ArticleNum: articleNum, Subject: treeOverviewUnavailable, Spam: spam, Hide: hide}
	}
}
