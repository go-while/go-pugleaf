// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strconv"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// This file should contain the sections page related functions from server.go:
var LIMIT_sectionPage = 128
var LIMIT_sectionGroupPage = 128

// Functions to be moved from server.go:
//   - func (s *WebServer) sectionsPage(c *Context) (line ~893)
//     Handles "/sections" route to display all available sections
//   - func (s *WebServer) sectionPage(c *Context) (line ~932)
//     Handles "/:section" route to display groups in a specific section
//   - func (s *WebServer) sectionGroupPage(c *Context) (line ~1027)
//     Handles "/:section/:group/" route to display articles in a section's group
//   - func (s *WebServer) sectionArticlePage(c *Context) (line ~1123)
//     Handles "/:section/:group/articles/:articleNum" route for section articles
//   - func (s *WebServer) sectionArticleByMessageIdPage(c *Context) (line ~1204)
//     Handles "/:section/:group/message/:messageId" route for section articles by message ID
//
// This file will handle all section-related functionality, including section listing,
// section group views, and section article views.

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

// sectionGroupPage handles /:section/:group/ - shows articles in a group within a section
func (s *WebServer) sectionGroupPage(c *Context) {
	sectionName := c.Param("section")
	groupName := c.Param("group")

	// Get section info and verify the group belongs to it
	section, ok := s.sectionGroupAllowed(c, sectionName, groupName)
	if !ok {
		return // Error response already sent by sectionGroupAllowed
	}

	// Get group database
	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		s.renderError(c, http.StatusNotFound, "Group database not found",
			"The group '"+groupName+"' database does not exist. Try importing data first.")
		return
	}
	defer groupDB.Return()
	// Get pagination parameters
	page := 1
	var lastArticleNum int64

	if p := c.Query("page"); p != "" && p != "1" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 1 {
			page = clampOffsetPage(parsed, LIMIT_sectionGroupPage, maxOffsetArticles)
		}
	}

	// Support cursor-based pagination
	if cursor := c.Query("cursor"); cursor != "" {
		if parsed, err := strconv.ParseInt(cursor, 10, 64); err == nil && parsed > 0 {
			lastArticleNum = parsed
			page = 0 // Indicate cursor-based pagination
		}
	}

	// Handle page-based to cursor conversion for compatibility
	if page > 1 && lastArticleNum == 0 {
		skipCount := (page - 1) * LIMIT_sectionGroupPage
		var cursorArticleNum int64
		err = database.RetryableQueryRowScan(groupDB.DB, `
			SELECT article_num FROM articles
			WHERE hide = 0
			ORDER BY article_num DESC
			LIMIT 1 OFFSET ?`, []interface{}{skipCount - 1}, &cursorArticleNum)
		if err != nil {
			// No row at that offset (a page past the real end) or a failed read: serve
			// the newest page and label it page 1, not the requested number (FU:E17).
			if !errors.Is(err, sql.ErrNoRows) {
				log.Printf("[WEB]: sectionGroupPage: page %d cursor lookup in %s: %v", page, groupName, err)
			}
			lastArticleNum = 0
			page = 1
		} else {
			lastArticleNum = cursorArticleNum
		}
	}

	// Get articles (overview data) for this group with pagination
	articles, totalCount, _, err := s.DB.GetOverviewsPaginated(groupDB, lastArticleNum, LIMIT_sectionGroupPage)
	if err != nil {
		log.Printf("[WEB]: sectionGroupPage: GetOverviewsPaginated(last=%d): %v", lastArticleNum, err)
		s.renderError(c, http.StatusInternalServerError, "Database Error", publicErrorDetail)
		return
	}

	var pagination *models.PaginationInfo
	if page > 0 {
		// Page-based pagination. maxOffsetArticles is the same bound the clamp above
		// applies, so the template links no page the clamp would rewrite (D1).
		pagination = models.NewPaginationInfo(page, LIMIT_sectionGroupPage, totalCount, maxOffsetArticles)
	} else {
		// Cursor-based pagination
		pagination = &models.PaginationInfo{
			CurrentPage:   1,
			PageSize:      LIMIT_sectionGroupPage,
			TotalCount:    totalCount,
			TotalPages:    (totalCount + LIMIT_sectionGroupPage - 1) / LIMIT_sectionGroupPage,
			LinkablePages: maxOffsetArticles/LIMIT_sectionGroupPage + 1,
			// cursor mode has no linkable neighbours (FU:E12, D15)
			HasNext: false,
			HasPrev: false,
		}
	}

	data := SectionGroupPageData{
		TemplateData: s.getBaseTemplateData(c, section.DisplayName+" - "+groupName),
		Section:      section,
		GroupName:    groupName,
		Articles:     articles,
		Pagination:   pagination,
		GroupExists:  true,
	}

	s.renderPage(c, http.StatusOK, data, "section-group.html", "pagination.html")
}

// sectionArticlePage handles /:section/:group/articles/:articleNum - shows a specific article
func (s *WebServer) sectionArticlePage(c *Context) {
	sectionName := c.Param("section")
	groupName := c.Param("group")
	articleNumStr := c.Param("articleNum")

	// Parse article number
	articleNum, err := strconv.ParseInt(articleNumStr, 10, 64)
	if err != nil {
		s.renderError(c, http.StatusBadRequest, "Invalid Article Number",
			"The article number must be a valid integer.")
		return
	}

	// Get section info and verify the group belongs to it
	section, ok := s.sectionGroupAllowed(c, sectionName, groupName)
	if !ok {
		return // Error response already sent by sectionGroupAllowed
	}

	// Get group database
	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		s.renderError(c, http.StatusNotFound, "Group database not found",
			"The group '"+groupName+"' database does not exist.")
		return
	}
	defer groupDB.Return()
	// Get the article
	article, err := s.DB.GetArticleByNum(groupDB, articleNum)
	if err != nil {
		s.renderError(c, http.StatusNotFound, "Article not found",
			"Article "+articleNumStr+" not found in group '"+groupName+"'. It may not have been imported yet.")
		return
	}
	// Hidden articles are not found for non-admins (flags from the group DB, not the cached article).
	if _, hide, err := s.DB.GetArticleFlags(groupDB, articleNum); err != nil || s.articleHiddenFor(c, hide) {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[WEB]: sectionArticlePage: GetArticleFlags(%s/%d): %v", groupName, articleNum, err)
		}
		s.renderError(c, http.StatusNotFound, "Article not found",
			"Article "+articleNumStr+" not found in group '"+groupName+"'. It may not have been imported yet.")
		return
	}

	// Get subject for title without HTML escaping (for proper browser title display)
	subjectText := article.GetCleanSubject()

	data := SectionArticlePageData{
		TemplateData: s.getBaseTemplateData(c, section.DisplayName+" - "+groupName+" - "+subjectText),
		Section:      section,
		GroupName:    groupName,
		ArticleNum:   articleNum,
		Article:      article,
		Thread:       []*models.Overview{}, // TODO: Implement threading
		PrevArticle:  0,                    // TODO: Implement navigation
		NextArticle:  0,                    // TODO: Implement navigation
	}

	s.renderTemplate(c, "section-article.html", data)
}

func (s *WebServer) sectionArticleByMessageIdPage(c *Context) {
	sectionName := c.Param("section")
	groupName := c.Param("group")
	messageId := c.Param("messageId")

	// Get section info and verify the group belongs to it
	section, ok := s.sectionGroupAllowed(c, sectionName, groupName)
	if !ok {
		return // Error response already sent by sectionGroupAllowed
	}

	// Get group database
	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		s.renderError(c, http.StatusNotFound, "Group database not found",
			"The group '"+groupName+"' database does not exist.")
		return
	}
	defer groupDB.Return()
	// Get the article by message ID
	article, err := s.DB.GetArticleByMessageID(groupDB, messageId)
	if err != nil {
		s.renderError(c, http.StatusNotFound, "Article not found",
			"Article with message ID '"+messageId+"' not found in group '"+groupName+"'. It may not have been imported yet.")
		return
	}
	// Hidden articles are not found for non-admins (flags from the group DB, not the cached article).
	if _, _, hide, err := s.DB.GetArticleFlagsByMessageID(groupDB, messageId); err != nil || s.articleHiddenFor(c, hide) {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[WEB]: sectionArticleByMessageIdPage: GetArticleFlagsByMessageID(%s): %v", groupName, err)
		}
		s.renderError(c, http.StatusNotFound, "Article not found",
			"Article with message ID '"+messageId+"' not found in group '"+groupName+"'. It may not have been imported yet.")
		return
	}

	// Get subject for title without HTML escaping (for proper browser title display)
	subjectText := article.GetCleanSubject()
	data := SectionArticlePageData{
		TemplateData: s.getBaseTemplateData(c, section.DisplayName+" - "+groupName+" - "+subjectText),
		Section:      section,
		GroupName:    groupName,
		ArticleNum:   article.ArticleNums[groupDB.NewsgroupPtr],
		Article:      article,
		Thread:       []*models.Overview{}, // TODO: Implement threading
		PrevArticle:  0,                    // TODO: Implement navigation
		NextArticle:  0,                    // TODO: Implement navigation
	}

	s.renderTemplate(c, "section-article.html", data)
}
