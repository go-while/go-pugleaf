package web

import (
	"net/http"
	"net/url"
	"strconv"
)

// Threads_perPage was the page size of the old /groups/{g}/threads page (GetCachedThreads).
const Threads_perPage int64 = 50

// groupThreadsPage answers the legacy thread list /groups/{group}/threads with a permanent
// redirect to the reader, /groups/{group}?page=N (page only when it is a valid page above 1,
// clamped like the reader clamps it). It names no view: a group without a thread index opens in
// the flat view, its threads view is empty. The group access check runs first, so unknown and
// (for non-admins) inactive groups stay 404 as before.
func (s *WebServer) groupThreadsPage(c *Context) {
	groupName := c.Param("group")

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccess(c, groupName) {
		return // Error response already sent by checkGroupAccess
	}

	target := "/groups/" + url.PathEscape(groupName)
	if p := parsePositive(c.Query("page")); p > 1 {
		if p > int64(listMaxPage()) {
			p = int64(listMaxPage())
		}
		target += "?page=" + strconv.FormatInt(p, 10)
	}
	c.Redirect(http.StatusMovedPermanently, target)
}
