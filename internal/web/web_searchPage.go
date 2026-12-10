// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"net/http"
	"net/url"
	"strings"
)

// searchRedirect answers the former search page /search with a permanent redirect to the group
// listing, which searches group names itself: /search?q=x goes to /groups?q=x, /search to
// /groups. Only q is carried over (searchType and page are dropped).
func (s *WebServer) searchRedirect(c *Context) {
	target := "/groups"
	if q := strings.TrimSpace(c.Query("q")); q != "" {
		target += "?" + url.Values{"q": {q}}.Encode()
	}
	c.Redirect(http.StatusMovedPermanently, target)
}
