// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"net/http"

	"github.com/go-while/go-pugleaf/internal/config"
)

// This file should contain the statistics page related functions from server.go:
//
// Functions to be moved from server.go:
//   - func (s *WebServer) statsPage(c *Context) (line ~857)
//     Handles "/stats" route to display server statistics
//
// This file will handle the statistics page functionality, showing server and NNTP statistics.
func (s *WebServer) statsPage(c *Context) {
	// Active groups and their articles from the cached snapshot, not a read of every group per GET
	totalCount, totalArticles := s.groupSearch.activeTotals()

	// Get top 10 most active groups ordered by message count
	topGroups, _ := s.DB.GetTopGroupsByMessageCount(10)

	// Get API enabled status
	apiEnabledStr, _ := s.DB.GetConfigValue(config.CFG_KEY_API_ENABLED)
	apiEnabled := apiEnabledStr == "true"

	data := StatsPageData{
		TemplateData:  s.getBaseTemplateData(c, "System Statistics"),
		Groups:        topGroups, // Only top 10 most active groups
		TotalArticles: totalArticles,
		APIEnabled:    apiEnabled,
	}
	data.GroupCount = totalCount

	s.renderPage(c, http.StatusOK, data, "stats.html")
}
