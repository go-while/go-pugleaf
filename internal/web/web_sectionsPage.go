// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"log"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-while/go-pugleaf/internal/models"
)

// This file should contain the sections page related functions from server.go:
var LIMIT_sectionPage = 128

// Section routes (decision 1 of plan web-redesign):
//   - /sections lists the sections (sectionsPage);
//   - /{section} and /{section}/ list the groups of a section (sectionPage);
//   - /{section}/{group}/, /{section}/{group}/articles/{n} and /{section}/{group}/message/{mid}
//     answer 301 to the matching /groups/... URL of the reader after the section membership
//     and group checks (sectionGroupAllowed: 404 as before), so unknown sections, groups
//     outside the section and inactive groups keep their 404.

// Section-based handlers (legacy compatibility)

func (s *WebServer) sectionsPage(c *Context) {
	// Get all sections
	sections, err := s.DB.GetSections()
	if err != nil {
		log.Printf("[WEB]: sectionsPage: GetSections: %v", err)
		s.renderError(c, http.StatusInternalServerError, "Database Error", publicErrorDetail)
		return
	}

	data := struct {
		TemplateData
		Sections []*models.Section
	}{
		TemplateData: s.getBaseTemplateData(c, "All Sections"),
		Sections:     openableSections(sections),
	}

	s.renderPage(c, http.StatusOK, data, "sections.html")
}

// sectionPage handles /:section/ - shows groups in a section
func (s *WebServer) sectionPage(c *Context) {
	sectionName := c.Param("section")

	// Reserved first segments are never sections. Most have their own route and never get here;
	// one without (e.g. /static, whose route needs a file path) is a 404, not a redirect to the
	// same path, which looped.
	if knownNonSectionPaths[sectionName] {
		s.renderError(c, http.StatusNotFound, "Section not found",
			"The section '"+sectionName+"' does not exist.")
		return
	}

	// Get section info
	section, err := s.DB.GetSectionByName(sectionName)
	if err != nil {
		// Section doesn't exist - return 404
		s.renderError(c, http.StatusNotFound, "Section not found",
			"The section '"+sectionName+"' does not exist.")
		return
	}

	// Get pagination parameters
	page := 1
	if p := c.Query("page"); p != "" && p != "1" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 1 {
			page = parsed
		}
	}

	// Get sort parameter - default to activity since sort_order is meaningless (all newsgroups have sort_order=0)
	sortBy := c.DefaultQuery("sort", "activity")
	if sortBy != "activity" && sortBy != "name" {
		sortBy = "activity"
	}

	// Get groups for this section with activity data (includes sorting).
	// Same access rule as sectionGroupAllowed/checkGroupAccess, applied to the listing (E1):
	// a section_groups row survives both a deactivation and a delete, and the group routes
	// 404 on either, so for a visitor the strict query drops the members that cannot be
	// opened. Admins keep the full listing, including inactive groups, which they can open.
	var allGroups []*models.SectionGroup
	if s.isAdminRequest(c) {
		allGroups, err = s.DB.GetSectionGroupsWithActivity(section.ID, sortBy)
	} else {
		allGroups, err = s.DB.GetSectionGroupsWithActivityStrict(section.ID, sortBy)
	}
	if err != nil {
		log.Printf("[WEB]: sectionPage: GetSectionGroupsWithActivity(section=%d sort=%s admin=%v): %v", section.ID, sortBy, s.isAdminRequest(c), err)
		s.renderError(c, http.StatusInternalServerError, "Database Error", publicErrorDetail)
		return
	}

	// Calculate pagination
	totalCount := len(allGroups)

	// LIMIT_sectionPage is a package var, so treat a non-positive value as 1 once and use
	// that size for every calculation below: page math, slicing and NewPaginationInfo (which
	// divides by the page size). Clamp the page before any multiplication, because
	// (page-1)*size overflows to a negative offset for a huge ?page= and slicing panics (F15).
	size := LIMIT_sectionPage
	if size < 1 {
		size = 1
	}
	maxPage := (totalCount + size - 1) / size
	if maxPage < 1 {
		maxPage = 1
	}
	if page > maxPage {
		page = maxPage
	}

	start := (page - 1) * size
	end := start + size

	if start > totalCount {
		start = totalCount
	}
	if end > totalCount {
		end = totalCount
	}

	groups := allGroups[start:end]
	pagination := models.NewPaginationInfo(page, size, totalCount)
	if sortBy != "activity" {
		pagination.Sort = sortBy
	}

	data := SectionPageData{
		TemplateData: s.getBaseTemplateData(c, section.DisplayName+" Groups"),
		Section:      section,
		Groups:       groups,
		Pagination:   pagination,
		TotalGroups:  totalCount,
		SortBy:       sortBy,
	}

	s.renderPage(c, http.StatusOK, data, "section.html", "pagination.html")
}

// sectionGroupAllowed loads the section and checks that groupName is one of its groups,
// and that the group itself is accessible (it exists in newsgroups, and is active unless
// the request is from an admin) - section_groups rows outlive a deleted newsgroup, and
// callers open the group DB next, which would create files for any name.
// On failure it renders the 404 page and returns false. It never opens a group DB.
func (s *WebServer) sectionGroupAllowed(c *Context, sectionName, groupName string) (*models.Section, bool) {
	// A section named like a built-in path is shadowed by it (sectionPage answers 404 the same
	// way): its nested pages are not served either, so none links back to its dead root.
	if knownNonSectionPaths[sectionName] {
		s.renderError(c, http.StatusNotFound, "Section not found",
			"The section '"+sectionName+"' does not exist.")
		return nil, false
	}
	section, err := s.DB.GetSectionByName(sectionName)
	if err != nil {
		s.renderError(c, http.StatusNotFound, "Section not found",
			"The section '"+sectionName+"' does not exist.")
		return nil, false
	}

	// Verify group exists in this section
	sectionGroups, err := s.DB.GetSectionGroupsByName(groupName)
	if err != nil || len(sectionGroups) == 0 {
		s.renderError(c, http.StatusNotFound, "Group not found",
			"The group '"+groupName+"' does not exist or is not in section '"+sectionName+"'.")
		return nil, false
	}

	// Check if this group belongs to the specified section
	for _, sg := range sectionGroups {
		if sg.SectionID == section.ID {
			// Same access rule as /groups/:group: the newsgroup must exist and,
			// for non-admins, be active. checkGroupAccess renders the 404 itself.
			if !s.checkGroupAccess(c, groupName) {
				return nil, false
			}
			return section, true
		}
	}

	s.renderError(c, http.StatusNotFound, "Group not in section",
		"The group '"+groupName+"' is not in section '"+sectionName+"'.")
	return nil, false
}

// sectionGroupPath is the reader URL of groupName (/groups/{group}), the group escaped as one
// path segment.
func sectionGroupPath(groupName string) string {
	return "/groups/" + url.PathEscape(groupName)
}

// sectionGroupPage answers /{section}/{group}/ with a permanent redirect to the group's reader
// /groups/{group} after the section membership and group checks (404 as before). No query
// parameter is carried over.
func (s *WebServer) sectionGroupPage(c *Context) {
	groupName := c.Param("group")
	if _, ok := s.sectionGroupAllowed(c, c.Param("section"), groupName); !ok {
		return // Error response already sent by sectionGroupAllowed
	}
	c.Redirect(http.StatusMovedPermanently, sectionGroupPath(groupName))
}

// sectionArticlePage answers /{section}/{group}/articles/{articleNum} with a permanent
// redirect to /groups/{group}/articles/{articleNum}: a number that does not parse is 400, then
// the section membership and group checks (404), as before. Whether the article exists (or is
// hidden) is decided by the article view, so the redirect tells nothing about it.
func (s *WebServer) sectionArticlePage(c *Context) {
	groupName := c.Param("group")
	articleNum, err := strconv.ParseInt(c.Param("articleNum"), 10, 64)
	if err != nil {
		s.renderError(c, http.StatusBadRequest, "Invalid Article Number",
			"The article number must be a valid integer.")
		return
	}
	if _, ok := s.sectionGroupAllowed(c, c.Param("section"), groupName); !ok {
		return // Error response already sent by sectionGroupAllowed
	}
	c.Redirect(http.StatusMovedPermanently, sectionGroupPath(groupName)+"/articles/"+strconv.FormatInt(articleNum, 10))
}

// sectionArticleByMessageIdPage answers /{section}/{group}/message/{messageId} with a
// permanent redirect to /groups/{group}/message/{messageId} (the message-id escaped as one
// path segment) after the section membership and group checks (404 as before). The article
// view decides whether the article exists.
func (s *WebServer) sectionArticleByMessageIdPage(c *Context) {
	groupName := c.Param("group")
	if _, ok := s.sectionGroupAllowed(c, c.Param("section"), groupName); !ok {
		return // Error response already sent by sectionGroupAllowed
	}
	c.Redirect(http.StatusMovedPermanently, sectionGroupPath(groupName)+"/message/"+url.PathEscape(c.Param("messageId")))
}
