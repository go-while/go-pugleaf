// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"log"
	"net/http"
	"strconv"

	"github.com/go-while/go-pugleaf/internal/models"
)

// This file should contain the thread-related page functions from server.go:
//
// Functions to be moved from server.go:
//   - func (s *WebServer) singleThreadPage(c *Context) (line ~1394)
//     Handles "/groups/:group/thread/:threadRoot" route to display a single thread flat view
//
// This file will handle thread-specific page functionality for single thread flat views.
// Note: Tree-related functions are in threadTreePage.go
const ThreadMessages_perPage int = 50 // Static page size for optimal caching

// singleThreadPage displays all messages in a single thread as a flat list with pagination
func (s *WebServer) singleThreadPage(c *Context) {
	groupName := c.Param("group")
	threadRootStr := c.Param("threadRoot")

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccess(c, groupName) {
		return // Error response already sent by checkGroupAccess
	}

	threadRoot, err := strconv.ParseInt(threadRootStr, 10, 64)
	if err != nil {
		c.String(http.StatusBadRequest, "Invalid thread root: %v", err)
		return
	}

	// Get pagination parameters
	pageStr := c.DefaultQuery("page", "1")
	page, err := strconv.Atoi(pageStr)
	if err != nil || page < 1 {
		page = 1
	}

	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		c.String(http.StatusNotFound, "Group not found: %v", err)
		return
	}
	defer groupDB.Return()

	// Get the thread root overview first
	rootOverview, err := s.DB.GetOverviewByArticleNum(groupDB, threadRoot)
	if err != nil {
		c.String(http.StatusNotFound, "Thread root article %d not found: %v", threadRoot, err)
		return
	}

	// Check if thread root is hidden
	if rootOverview.Hide != 0 {
		c.String(http.StatusNotFound, "Thread root article %d is hidden", threadRoot)
		return
	}

	// Load the full ThreadRoot article to get ArticleNums populated
	threadRootArticle, err := s.DB.GetArticleByNum(groupDB, threadRoot)
	if err != nil {
		c.String(http.StatusNotFound, "Thread root article %d not found: %v", threadRoot, err)
		return
	}

	// Initialize ArticleNums map if nil and set the article number for this group
	if threadRootArticle.ArticleNums == nil {
		threadRootArticle.ArticleNums = make(map[*string]int64)
	}
	threadRootArticle.ArticleNums[groupDB.NewsgroupPtr] = threadRoot

	// Use cached thread replies with pagination
	fetchedPage := page
	threadReplies, totalReplies, err := s.DB.GetCachedThreadReplies(groupDB, threadRoot, fetchedPage, ThreadMessages_perPage)
	if err != nil {
		log.Printf("[WEB]: singleThreadPage: GetCachedThreadReplies(%s/%d page=%d): %v", groupName, threadRoot, page, err)
		s.renderError(c, http.StatusInternalServerError, "Failed to load thread replies", publicErrorDetail)
		return
	}

	// Total messages = root + replies (display only).
	totalMessages := totalReplies + 1
	// Pages are counted over the replies alone: GetCachedThreadReplies paginates only the
	// replies, and the root is prepended on page 1. Counting the root into the page total
	// linked one page too many whenever the reply count was an exact multiple of the page
	// size - 50 replies gave 2 pages, and page 2 held neither a reply nor the root (E4).
	// Page 1 therefore holds one item more than the others.
	totalPages := (totalReplies + ThreadMessages_perPage - 1) / ThreadMessages_perPage
	if totalPages == 0 {
		totalPages = 1
	}
	if page > totalPages {
		page = totalPages
	}
	// The replies above were fetched for the requested page; an out-of-range one came back
	// empty, which rendered the root alone (or nothing at all past page 1). The handler cannot
	// know totalReplies before the first fetch, so fetch the clamped page once more (FU:E14).
	// Its count is ignored: totalPages and totalMessages stay built from the first one.
	if page != fetchedPage {
		threadReplies, _, err = s.DB.GetCachedThreadReplies(groupDB, threadRoot, page, ThreadMessages_perPage)
		if err != nil {
			log.Printf("[WEB]: singleThreadPage: GetCachedThreadReplies(%s/%d page=%d): %v", groupName, threadRoot, page, err)
			s.renderError(c, http.StatusInternalServerError, "Failed to load thread replies", publicErrorDetail)
			return
		}
	}

	// Prepare overviews for this page (root + current page of replies)
	var pageOverviews []*models.Overview

	// On page 1, include the root article first
	if page == 1 {
		pageOverviews = append(pageOverviews, rootOverview)
	}

	// Add the replies for this page
	pageOverviews = append(pageOverviews, threadReplies...)

	// Load full articles for the current page only
	var threadMessages []*models.Article
	for _, overview := range pageOverviews {
		// Skip hidden articles as an extra safety check
		if overview.Hide != 0 {
			log.Printf("Warning: Skipping hidden article %d in thread %d", overview.ArticleNum, threadRoot)
			continue
		}

		article, err := s.DB.GetArticleByNum(groupDB, overview.ArticleNum)
		if err != nil {
			log.Printf("Warning: Could not load article %d: %v", overview.ArticleNum, err)
			// If we can't load the full article, we could fall back to overview data
			// but for now let's skip missing articles
			continue
		}
		article.Mux.Lock()
		// Initialize ArticleNums map if nil and set the article number for this group
		if article.ArticleNums == nil {
			article.ArticleNums = make(map[*string]int64)
		}
		article.ArticleNums[groupDB.NewsgroupPtr] = overview.ArticleNum
		article.Mux.Unlock()
		threadMessages = append(threadMessages, article)
	}

	// Batch sanitize all thread articles for better performance
	models.BatchSanitizeArticles(threadMessages, groupName)

	// Get base template data with authentication context
	baseData := s.getBaseTemplateData(c, threadRootArticle.GetCleanSubject()+" - Thread")

	data := H{
		"Title":               baseData.Title,
		"CurrentTime":         baseData.CurrentTime,
		"Port":                baseData.Port,
		"NNTPtcpPort":         baseData.NNTPtcpPort,
		"NNTPtlsPort":         baseData.NNTPtlsPort,
		"GroupCount":          baseData.GroupCount,
		"User":                baseData.User,
		"IsAdmin":             baseData.IsAdmin,
		"AppVersion":          baseData.AppVersion,
		"RegistrationEnabled": baseData.RegistrationEnabled,
		"SiteNews":            baseData.SiteNews,
		"AvailableSections":   baseData.AvailableSections,
		"AvailableAIModels":   baseData.AvailableAIModels,
		"Shell":               baseData.Shell,
		"GroupName":           groupName,
		"GroupPtr":            groupDB.NewsgroupPtr,
		"ThreadRoot":          threadRootArticle,
		"ThreadMessages":      threadMessages,
		"MessageCount":        totalMessages,
		"CurrentPage":         page,
		"TotalPages":          totalPages,
		"PerPage":             ThreadMessages_perPage,
		"HasPrevPage":         page > 1,
		"HasNextPage":         page < totalPages,
		"PrevPage":            page - 1,
		"NextPage":            page + 1,
		"ThreadRootNum":       threadRoot, // For pagination URLs
	}

	s.renderPage(c, http.StatusOK, data, "thread.html")
}
