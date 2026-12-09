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

// groupPage serves /groups/{group}: the reader of the group (web_readerPage.go), or one of
// its panes with ?pane=list|rows. The list pane shows the threads view (the default when the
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
		// Redirect without incrementing
		referer := c.GetHeader("Referer")
		if strings.Contains(referer, "/admin") {
			c.Redirect(http.StatusSeeOther, "/admin?tab=spam")
		} else if strings.Contains(referer, "/threads") {
			c.Redirect(http.StatusSeeOther, "/groups/"+group+"/threads")
		} else {
			c.Redirect(http.StatusSeeOther, "/groups/"+group)
		}
		return
	}

	// Check referer to determine redirect location and preserve pagination
	referer := c.GetHeader("Referer")
	redirectURL := "/groups/" + group // Default fallback

	if referer != "" {
		// Parse referer to preserve query parameters (like page number)
		if parsedURL, err := url.Parse(referer); err == nil {
			if strings.Contains(referer, "/admin") {
				redirectURL = "/admin?tab=spam"
			} else if strings.Contains(referer, "/threads") {
				// Preserve pagination for threads view
				redirectURL = "/groups/" + group + "/threads"
				if parsedURL.RawQuery != "" {
					redirectURL += "?" + parsedURL.RawQuery
				}
				// Add anchor for the specific thread (threads use thread- prefix)
				redirectURL += "#thread-" + strconv.FormatInt(articleNum, 10)
			} else {
				// Preserve pagination for group view
				redirectURL = "/groups/" + group
				if parsedURL.RawQuery != "" {
					redirectURL += "?" + parsedURL.RawQuery
				}
				// Add anchor for the specific article (group view uses article- prefix)
				redirectURL += "#article-" + strconv.FormatInt(articleNum, 10)
			}
		} else {
			log.Printf("Error parsing referer URL: %v", err)
		}
	}

	c.Redirect(http.StatusSeeOther, redirectURL)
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

	// Check referer to determine redirect location and preserve pagination
	referer := c.GetHeader("Referer")
	redirectURL := "/groups/" + group // Default fallback

	if referer != "" {
		// Parse referer to preserve query parameters (like page number)
		if parsedURL, err := url.Parse(referer); err == nil {
			if strings.Contains(referer, "/admin") {
				redirectURL = "/admin?tab=spam"
			} else if strings.Contains(referer, "/threads") {
				// Preserve pagination for threads view
				redirectURL = "/groups/" + group + "/threads"
				if parsedURL.RawQuery != "" {
					redirectURL += "?" + parsedURL.RawQuery
				}
				// Add anchor for the specific thread (threads use thread- prefix)
				redirectURL += "#thread-" + strconv.FormatInt(articleNum, 10)
			} else {
				// Preserve pagination for group view
				redirectURL = "/groups/" + group
				if parsedURL.RawQuery != "" {
					redirectURL += "?" + parsedURL.RawQuery
				}
				// Add anchor for the specific article (group view uses article- prefix)
				redirectURL += "#article-" + strconv.FormatInt(articleNum, 10)
			}
		} else {
			log.Printf("Error parsing referer URL: %v", err)
		}
	}

	c.Redirect(http.StatusSeeOther, redirectURL)
}
