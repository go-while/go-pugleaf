// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// This file should contain the groups listing page related functions from server.go:
//
// Functions to be moved from server.go:
// - func (s *WebServer) groupsPage(c *Context) (line ~553)
//   Handles "/groups" route to display all available newsgroups
//
// This file will handle the groups listing functionality, showing all available newsgroups.

// maxOffsetGroups bounds the OFFSET of /groups: beyond every real group list.
const maxOffsetGroups = 1_000_000

func (s *WebServer) groupsPage(c *Context) {
	// Get pagination parameters
	page := 1
	pageSize := 50 // Static page size for groups (cache efficiency)

	if p := c.Query("page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			// no int-wrapping OFFSET: a wrapped page answered page 1 under a new cache key
			page = clampOffsetPage(parsed, pageSize, maxOffsetGroups)
		}
	}

	if q := strings.TrimSpace(c.Query("q")); q != "" {
		s.groupSearchPage(c, q, page, pageSize)
		return
	}

	// Try to get from cache first
	groups, totalCount, fromCache := models.GetCachedNewsgroups(page, pageSize)
	var err error

	if !fromCache {
		// Cache miss - fetch from database
		groups, totalCount, err = s.DB.GetNewsgroupsPaginated(page, pageSize)
		if err != nil {
			log.Printf("[WEB]: groupsPage: GetNewsgroupsPaginated(page=%d): %v", page, err)
			s.renderError(c, http.StatusInternalServerError, "Database Error", publicErrorDetail)
			return
		}

		// Store in cache for future requests
		models.SetCachedNewsgroups(page, pageSize, groups, totalCount)
	}

	pagination := models.NewPaginationInfo(page, pageSize, totalCount)

	data := GroupsPageData{
		TemplateData: s.getBaseTemplateData(c, "Newsgroups"),
		Groups:       groups,
		Pagination:   pagination,
	}
	data.GroupCount = totalCount

	s.renderPage(c, http.StatusOK, data, "groups.html", "pagination.html")
}

// groupSearchPage is /groups?q=: the active groups whose names match q (groupGlob: a plain term
// anywhere in the name, '*'/'%' wildcards anchored at both ends), from the result cache or the
// in-memory snapshot. The cache settings are read at every search, so a change applies at once.
func (s *WebServer) groupSearchPage(c *Context, query string, page, pageSize int) {
	s.applyGroupSearchCacheSettings()
	groups, totalCount, err := s.groupSearch.search(query, page, pageSize)
	switch {
	case errors.Is(err, database.ErrTooManyWildcards):
		s.renderError(c, http.StatusBadRequest, "Search Error", fmt.Sprintf("Use at most %d wildcards (* or %%) in a search.", database.MaxNewsgroupSearchWildcards))
		return
	case errors.Is(err, errGroupSearchTermTooLong):
		s.renderError(c, http.StatusBadRequest, "Search Error", fmt.Sprintf("Use at most %d characters in a search.", maxGroupSearchTerm))
		return
	case err != nil:
		log.Printf("[WEB]: groupsPage: group search: %v", err)
		s.renderError(c, http.StatusInternalServerError, "Search Error", publicErrorDetail)
		return
	}

	data := GroupsPageData{
		TemplateData: s.getBaseTemplateData(c, "Groups matching "+query),
		Groups:       groups,
		Pagination:   models.NewPaginationInfo(page, pageSize, totalCount),
		GroupCount:   totalCount,
		Query:        query,
	}
	s.renderPage(c, http.StatusOK, data, "groups.html", "pagination.html")
}
