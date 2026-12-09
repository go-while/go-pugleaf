// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-while/go-pugleaf/internal/database"
)

// LIMIT_groupPage was the page size of the old page-numbered article list of /groups/{g}; the
// reader's flat view pages by keyset (ListFlatPerPage). Kept for the tests that size their
// fixtures with it.
var LIMIT_groupPage = 128

// groupPage serves /groups/{group}: the reader of the group (web_readerPage.go), or only its
// list pane with ?pane=list. The list pane shows the threads view (the default when the
// group has a thread index) or the flat date list (the default for groups imported with
// -no-threading).
func (s *WebServer) groupPage(c *Context) {
	groupName := c.Param("group")
	pane := readerPane(c)
	if pane != "" {
		setReaderFragmentHeaders(c)
	}

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccess(c, groupName) {
		return // Error response already sent by checkGroupAccess
	}

	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		log.Printf("[WEB]: groupPage: GetGroupDB(%s): %v", groupName, err)
		s.renderError(c, http.StatusInternalServerError, "Database error", publicErrorDetail)
		return
	}
	defer groupDB.Return()

	s.serveReaderList(c, groupDB, groupName, pane)
}

func (s *WebServer) incrementSpam(c *Context) {
	// Check authentication - any logged-in user can flag spam
	session := s.getWebSession(c)
	if session == nil {
		c.Redirect(http.StatusSeeOther, "/login")
		return
	}

	user, err := s.DB.GetUserByID(int64(session.UserID))
	if err != nil {
		session.SetError("User not found")
		c.Redirect(http.StatusSeeOther, "/profile")
		return
	}

	group := c.Param("group")
	articleNumStr := c.Param("articleNum")

	articleNum, err := strconv.ParseInt(articleNumStr, 10, 64)
	if err != nil {
		c.Redirect(http.StatusSeeOther, "/groups/"+group)
		return
	}

	// Non-admins may only flag articles in existing, active groups
	// (FlagArticleSpamByUser opens the group DB, which creates it for unknown names).
	if !s.isAdmin(user) {
		if ng, err := s.DB.GetActiveNewsgroupByName(group); err != nil || ng == nil {
			session.SetError("The requested newsgroup does not exist or is not active")
			c.Redirect(http.StatusSeeOther, "/groups")
			return
		}
	}

	// Record the flag and increment the spam counter once per user (atomic)
	flagged, err := s.DB.FlagArticleSpamByUser(user.ID, group, articleNum)
	if err != nil {
		log.Printf("[WEB]: Error flagging spam group=%s article=%d user=%d: %v", group, articleNum, user.ID, err)
		if errors.Is(err, database.ErrArticleNotFound) {
			session.SetError("Article not found")
		} else {
			session.SetError("Could not flag article")
		}
	} else if !flagged {
		log.Printf("[WEB]: User %d already flagged article %d in group %s", user.ID, articleNum, group)
		// Redirect without incrementing (and, as before, without a row anchor)
		referer := c.GetHeader("Referer")
		if strings.Contains(referer, "/admin") {
			c.Redirect(http.StatusSeeOther, "/admin?tab=spam")
		} else {
			c.Redirect(http.StatusSeeOther, readerReturnURL(c, referer, group, articleNum, false))
		}
		return
	}

	// Back to where the action came from: the admin spam tab, or the reader page of the
	// Referer with its list state and the row anchor (readerReturnURL).
	c.Redirect(http.StatusSeeOther, spamHideReturnURL(c, group, articleNum))
}

// readerReturnKeys are the list-state parameters of the reader that a spam or hide action
// keeps from the Referer (the reader validates their values again).
var readerReturnKeys = [...]string{"view", "sort", "order", "page", "cursor", readerCursorKeyParam, "open", "expand"}

// readerReturnMaxValue bounds one kept parameter value.
const readerReturnMaxValue = 64

// readerReturnValueOK reports whether v is a value of list-state parameter key worth keeping:
// the flat view's cursor key when it parses (database.ParseDateCursor), else non-empty, short,
// letters, digits, '-' and '_' only (every valid value is: views, sorts, orders, numbers, "all").
func readerReturnValueOK(key, v string) bool {
	if key == readerCursorKeyParam {
		_, ok := database.ParseDateCursor(1, v)
		return ok
	}
	if v == "" || len(v) > readerReturnMaxValue {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// readerReturnURL returns the reader URL of group that a spam or hide action on articleNum
// goes back to. When the Referer is a page of the same group on this site (/groups/{group}[/...]),
// its list state (readerReturnKeys with plain values, nothing else) is kept, and so is the thread view
// /groups/{group}/threads/{root}; the legacy /groups/{group}/threads becomes ?view=threads. Any
// other Referer (another site or group, unparsable, empty) returns to /groups/{group}. With
// anchor, a Referer that parses adds the row anchor as the handlers always did: #thread-N when
// it contains "/threads", else #article-N.
func readerReturnURL(c *Context, referer, group string, articleNum int64, anchor bool) string {
	base := "/groups/" + url.PathEscape(group)
	if referer == "" {
		return base
	}
	u, err := url.Parse(referer)
	if err != nil {
		log.Printf("[WEB]: Error parsing referer URL: %v", err)
		return base
	}
	target := base
	sameSite := u.Host == "" || strings.EqualFold(u.Host, c.Request.Host)
	if rest, ok := strings.CutPrefix(u.Path, "/groups/"+group); sameSite && ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		q := url.Values{}
		src := u.Query()
		for _, k := range readerReturnKeys {
			if v := src.Get(k); readerReturnValueOK(k, v) {
				q.Set(k, v)
			}
		}
		switch {
		case rest == "/threads" || rest == "/threads/":
			q.Set("view", ListViewThreads)
		case strings.HasPrefix(rest, "/threads/"):
			if n, err := strconv.ParseInt(rest[len("/threads/"):], 10, 64); err == nil && n > 0 {
				target = base + "/threads/" + strconv.FormatInt(n, 10)
			}
		}
		if len(q) > 0 {
			target += "?" + q.Encode()
		}
		if safeRedirect(target) != target {
			target = base
		}
	}
	if anchor {
		if strings.Contains(referer, "/threads") {
			target += "#thread-" + strconv.FormatInt(articleNum, 10)
		} else {
			target += "#article-" + strconv.FormatInt(articleNum, 10)
		}
	}
	return target
}

// spamHideReturnURL is the redirect of the spam and hide handlers after the action: the admin
// spam tab for a Referer on the admin pages, else readerReturnURL with the row anchor.
func spamHideReturnURL(c *Context, group string, articleNum int64) string {
	referer := c.GetHeader("Referer")
	if referer != "" && strings.Contains(referer, "/admin") {
		if _, err := url.Parse(referer); err == nil {
			return "/admin?tab=spam"
		}
	}
	return readerReturnURL(c, referer, group, articleNum, true)
}

func (s *WebServer) incrementHide(c *Context) {
	// Check authentication and admin permissions
	session := s.getWebSession(c)
	if session == nil {
		c.Redirect(http.StatusSeeOther, "/login")
		return
	}

	currentUser, err := s.DB.GetUserByID(int64(session.UserID))
	if err != nil || !s.isAdmin(currentUser) {
		session.SetError("Access denied")
		c.Redirect(http.StatusSeeOther, "/profile")
		return
	}

	group := c.Param("group")
	articleNumStr := c.Param("articleNum")

	articleNum, err := strconv.ParseInt(articleNumStr, 10, 64)
	if err != nil {
		c.Redirect(http.StatusSeeOther, "/groups/"+group)
		return
	}

	// Update hide counter in database
	err = s.DB.IncrementArticleHide(group, articleNum)
	if err != nil {
		log.Printf("Error incrementing hide count: %v", err)
	}

	// Back to the admin spam tab or the reader page of the Referer (spamHideReturnURL).
	c.Redirect(http.StatusSeeOther, spamHideReturnURL(c, group, articleNum))
}
