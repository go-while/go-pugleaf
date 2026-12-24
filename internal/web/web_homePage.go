// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"net/http"
)

// This file should contain the home page related functions from server.go:
//
// Functions to be moved from server.go:
// - func (s *WebServer) homePage(c *Context) (line ~538)
//   Main handler for the home/root page ("/")
//
// This file will handle the main landing page functionality.

func (s *WebServer) homePage(c *Context) {
	groups, _ := s.groupSearch.activeTotals() // cached: no read of every active group per GET

	data := s.getBaseTemplateData(c, "Home")
	data.GroupCount = groups

	s.renderPage(c, http.StatusOK, data, "home.html")
}
