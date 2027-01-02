// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"database/sql"
	"errors"
	"log"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// This file should contain the API endpoint functions from server.go:
var LIMIT_listGroups = 128

// maxOffsetArticles caps the OFFSET used by page-based article listings (deep OFFSET scans are slow).
// Deeper pages must use the cursor parameter.
const maxOffsetArticles = 12800

// Limits of /api/v1/groups/:group/threads
const (
	apiThreadsDefaultLimit = 500
	apiThreadsMaxLimit     = 2000
	apiThreadsMaxOffset    = 1_000_000
	apiStatsTTL            = 60 * time.Second
)

// clampOffsetPage returns page limited to 1..N so that (page-1)*pageSize <= maxOffset.
func clampOffsetPage(page, pageSize, maxOffset int) int {
	if page < 1 {
		return 1
	}
	if pageSize < 1 {
		return page
	}
	maxPage := maxOffset/pageSize + 1
	if page > maxPage {
		return maxPage
	}
	return page
}

// truncateRunes cuts s to at most n runes and appends "..." when it was cut.
func truncateRunes(s string, n int) string {
	if n < 0 {
		n = 0
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i] + "..."
		}
		count++
	}
	return s
}

// apiStatsCache holds the last /api/v1/stats response for apiStatsTTL. loading is set while one
// request recomputes the statistics and is closed when it is done, so concurrent requests wait
// for that one instead of loading every group themselves.
var apiStatsCache struct {
	mu      sync.Mutex
	at      time.Time
	stats   H
	loading chan struct{}
}

// statsComputeCount counts how often getStats recomputed the statistics.
var statsComputeCount atomic.Int64

// requireAPIEnabled is a middleware that checks if API is enabled
func (s *WebServer) requireAPIEnabled() HandlerFunc {
	return func(c *Context) {
		apiEnabledStr, err := s.DB.GetConfigValue(config.CFG_KEY_API_ENABLED)
		if err != nil || apiEnabledStr != "true" {
			c.JSON(http.StatusServiceUnavailable, H{
				"error":   "API services are currently disabled",
				"message": "The API is not available at this time. Please contact the administrator.",
			})
			c.Abort()
			return
		}
		c.Next()
	}
}

// Functions to be moved from server.go:
// - func (s *WebServer) listGroups(c *Context) (line ~313)
//   API endpoint for "/api/v1/groups" to return JSON list of groups
// - func (s *WebServer) getGroupOverview(c *Context) (line ~354)
//   API endpoint for "/api/v1/groups/:group/overview" to return group overview JSON
// - func (s *WebServer) getArticle(c *Context) (line ~403)
//   API endpoint for "/api/v1/groups/:group/articles/:articleNum" to return article JSON
// - func (s *WebServer) getArticleByMessageId(c *Context) (line ~428)
//   API endpoint for "/api/v1/groups/:group/message/:messageId" to return article JSON
// - func (s *WebServer) getGroupThreads(c *Context) (line ~447)
//   API endpoint for "/api/v1/groups/:group/threads" to return group threads JSON
// - func (s *WebServer) getStats(c *Context) (line ~466)
//   API endpoint for "/api/v1/stats" to return server statistics JSON

func (s *WebServer) listGroups(c *Context) {
	// Get pagination parameters
	page := 1
	//pageSize := 50 // Default page size

	if p := c.Query("page"); p != "" && p != "1" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = parsed
		}
	}

	groups, totalCount, err := s.DB.GetNewsgroupsPaginated(page, LIMIT_listGroups)
	if err != nil {
		log.Printf("[API]: listGroups page=%d: %v", page, err)
		c.JSON(http.StatusInternalServerError, H{"error": "Internal server error"})
		return
	}

	totalPages := (totalCount + LIMIT_listGroups - 1) / LIMIT_listGroups
	if totalPages == 0 {
		totalPages = 1
	}

	response := models.PaginatedResponse{
		Data:       groups,
		Page:       page,
		PageSize:   LIMIT_listGroups,
		TotalCount: totalCount,
		TotalPages: totalPages,
		HasNext:    page < totalPages,
		HasPrev:    page > 1,
	}

	c.JSON(http.StatusOK, response)
}

func (s *WebServer) getGroupOverview(c *Context) {
	groupName := c.Param("group")

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccessAPI(c, groupName) {
		return // Error response already sent by checkGroupAccessAPI
	}

	// Get pagination parameters
	page := 1
	//pageSize := 50 // Default page size for articles (standardized)
	var lastArticleNum int64

	if p := c.Query("page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = clampOffsetPage(parsed, LIMIT_listGroups, maxOffsetArticles)
			if page != parsed {
				c.Header("X-Page-Clamped", "1")
			}
		}
	}

	// Support cursor-based pagination for better performance
	if cursor := c.Query("cursor"); cursor != "" {
		if parsed, err := strconv.ParseInt(cursor, 10, 64); err == nil && parsed > 0 {
			lastArticleNum = parsed
			page = 0 // Indicate cursor-based pagination
		}
	}

	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		c.JSON(http.StatusNotFound, H{"error": "Group not found"})
		return
	}
	defer groupDB.Return()

	// Handle page-based to cursor conversion for compatibility
	pastEnd := false // the page lies behind the last article: it is empty, not the first page
	if page > 1 && lastArticleNum == 0 {
		skipCount := (page - 1) * LIMIT_listGroups
		var cursorArticleNum int64
		err = database.RetryableQueryRowScan(groupDB.DB, `
			SELECT article_num FROM articles
			WHERE hide = 0
			ORDER BY article_num DESC
			LIMIT 1 OFFSET ?`, []interface{}{skipCount - 1}, &cursorArticleNum)
		switch {
		case err == nil:
			lastArticleNum = cursorArticleNum
		case errors.Is(err, sql.ErrNoRows):
			pastEnd = true
		default:
			log.Printf("[API]: getGroupOverview group='%s' page %d: %v", groupName, page, err)
			c.JSON(http.StatusInternalServerError, H{"error": "Internal server error"})
			return
		}
	}

	var overviews []*models.Overview
	var totalCount int
	var hasMore bool
	if pastEnd {
		totalCount = -1 // as GetOverviewsPaginated: only the count, no page is loaded
		if g, gerr := s.DB.MainDBGetNewsgroup(groupDB.Newsgroup); gerr == nil && g != nil {
			totalCount = int(g.MessageCount)
		}
	} else {
		overviews, totalCount, hasMore, err = s.DB.GetOverviewsPaginated(groupDB, lastArticleNum, LIMIT_listGroups)
		if err != nil {
			log.Printf("[API]: getGroupOverview group='%s': %v", groupName, err)
			c.JSON(http.StatusInternalServerError, H{"error": "Internal server error"})
			return
		}
	}
	if overviews == nil {
		overviews = []*models.Overview{} // an empty page is an empty list, not null
	}

	var totalPages int
	var hasNext, hasPrev bool

	if page > 0 {
		// Page-based response
		totalPages = (totalCount + LIMIT_listGroups - 1) / LIMIT_listGroups
		if totalPages == 0 {
			totalPages = 1
		}
		// a page above the clamp is answered with this one again: no next page after it
		hasNext = page < min(totalPages, maxOffsetArticles/LIMIT_listGroups+1)
		hasPrev = page > 1
	} else {
		// Cursor-based response
		totalPages = (totalCount + LIMIT_listGroups - 1) / LIMIT_listGroups
		hasNext = hasMore
		hasPrev = lastArticleNum > 0
		page = 1 // For response consistency
	}

	response := models.PaginatedResponse{
		Data:       overviews,
		Page:       page,
		PageSize:   LIMIT_listGroups,
		TotalCount: totalCount,
		TotalPages: totalPages,
		HasNext:    hasNext,
		HasPrev:    hasPrev,
	}

	c.JSON(http.StatusOK, response)
}

func (s *WebServer) getArticle(c *Context) {
	groupName := c.Param("group")
	articleNumStr := c.Param("articleNum")

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccessAPI(c, groupName) {
		return // Error response already sent by checkGroupAccessAPI
	}

	articleNum, err := strconv.ParseInt(articleNumStr, 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, H{"error": "Invalid article number"})
		return
	}

	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		c.JSON(http.StatusNotFound, H{"error": "Group not found"})
		return
	}
	defer groupDB.Return()
	article, err := s.DB.GetArticleByNum(groupDB, articleNum)
	if err != nil {
		c.JSON(http.StatusNotFound, H{"error": "Article not found"})
		return
	}
	// Hidden articles do not exist for token holders: a token is never an admin (D2).
	if _, hide, err := s.DB.GetArticleFlags(groupDB, articleNum); err != nil || hide > 0 {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[WEB]: API getArticle: GetArticleFlags(%s/%d): %v", groupName, articleNum, err)
		}
		c.JSON(http.StatusNotFound, H{"error": "Article not found"})
		return
	}

	c.JSON(http.StatusOK, article)
}

func (s *WebServer) getArticleByMessageId(c *Context) {
	groupName := c.Param("group")
	messageId := c.Param("messageId")

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccessAPI(c, groupName) {
		return // Error response already sent by checkGroupAccessAPI
	}

	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		c.JSON(http.StatusNotFound, H{"error": "Group not found"})
		return
	}
	defer groupDB.Return()
	article, err := s.DB.GetArticleByMessageID(groupDB, messageId)
	if err != nil {
		c.JSON(http.StatusNotFound, H{"error": "Article not found"})
		return
	}
	// Hidden articles do not exist for token holders: a token is never an admin (D2).
	if _, _, hide, err := s.DB.GetArticleFlagsByMessageID(groupDB, messageId); err != nil || hide > 0 {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[WEB]: API getArticleByMessageId: GetArticleFlagsByMessageID(%s): %v", groupName, err)
		}
		c.JSON(http.StatusNotFound, H{"error": "Article not found"})
		return
	}

	c.JSON(http.StatusOK, article)
}

func (s *WebServer) getGroupThreads(c *Context) {
	groupName := c.Param("group")

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccessAPI(c, groupName) {
		return // Error response already sent by checkGroupAccessAPI
	}

	limit := apiThreadsDefaultLimit
	if v := c.Query("limit"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			limit = min(max(parsed, 1), apiThreadsMaxLimit)
		}
	}
	offset := 0
	if v := c.Query("offset"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			offset = min(max(parsed, 0), apiThreadsMaxOffset)
		}
	}

	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		c.JSON(http.StatusNotFound, H{"error": "Group not found"})
		return
	}
	defer groupDB.Return()
	threads, err := s.DB.GetThreadsPaged(groupDB, limit, offset)
	if err != nil {
		log.Printf("[API]: getGroupThreads group='%s' limit=%d offset=%d: %v", groupName, limit, offset, err)
		c.JSON(http.StatusInternalServerError, H{"error": "Internal server error"})
		return
	}

	if next := nextThreadsOffsetHeader(offset, limit, len(threads), apiThreadsMaxOffset); next != "" {
		c.Header("X-Next-Offset", next)
	}
	c.JSON(http.StatusOK, threads)
}

// nextThreadsOffsetHeader returns the X-Next-Offset value for a threads page, or "" when
// there is no next page to advertise: either the page was short, or the next offset would
// be beyond maxOffset, where getGroupThreads clamps and would serve this page again (F9).
func nextThreadsOffsetHeader(offset, limit, n, maxOffset int) string {
	if n != limit || offset+limit > maxOffset {
		return ""
	}
	return strconv.Itoa(offset + limit)
}

// getStats returns JSON statistics data for the API (cached for apiStatsTTL).
// When the cache is cold or expired, only one request recomputes; the others wait for it.
func (s *WebServer) getStats(c *Context) {
	// The cached map is never modified after it is stored, so it can be served without the lock.
	var mine chan struct{}
	for {
		apiStatsCache.mu.Lock()
		if cached := apiStatsCache.stats; cached != nil && time.Since(apiStatsCache.at) < apiStatsTTL {
			apiStatsCache.mu.Unlock()
			c.JSON(http.StatusOK, cached)
			return
		}
		if loading := apiStatsCache.loading; loading != nil {
			apiStatsCache.mu.Unlock()
			<-loading // another request is computing: serve its result (or compute if it failed)
			continue
		}
		mine = make(chan struct{})
		apiStatsCache.loading = mine
		apiStatsCache.mu.Unlock()
		break
	}
	// This request computes; every other one waits on mine until this returns.
	defer func() {
		apiStatsCache.mu.Lock()
		if apiStatsCache.loading == mine {
			apiStatsCache.loading = nil
		}
		apiStatsCache.mu.Unlock()
		close(mine)
	}()
	statsComputeCount.Add(1)

	groups, err := s.DB.GetActiveNewsgroups()
	if err != nil {
		c.JSON(http.StatusInternalServerError, H{"error": "Failed to get statistics"})
		return
	}

	// Calculate total articles and other stats
	var totalArticles int64 = 0
	totalThreads := 0
	activeGroups := 0
	var oldestArticle, newestArticle time.Time
	topGroups := make([]H, 0)

	for _, group := range groups {
		if group.MessageCount > 0 {
			activeGroups++
			totalArticles += group.MessageCount

			// Add to top groups (for now, all groups - could be limited/sorted later)
			topGroups = append(topGroups, H{
				"name":          group.Name,
				"article_count": int(group.MessageCount), // Convert to int for consistency
				"total_size":    0,                       // Could calculate actual size if needed
			})
		}

		// Update oldest/newest article dates (simplified - could get actual dates from DB)
		if !group.CreatedAt.IsZero() {
			if oldestArticle.IsZero() || group.CreatedAt.Before(oldestArticle) {
				oldestArticle = group.CreatedAt
			}
			if newestArticle.IsZero() || group.CreatedAt.After(newestArticle) {
				newestArticle = group.CreatedAt
			}
		}
	}

	// Sort top groups by article count (descending)
	sort.Slice(topGroups, func(i, j int) bool {
		return topGroups[i]["article_count"].(int) > topGroups[j]["article_count"].(int)
	})

	// Limit to top 10
	if len(topGroups) > 10 {
		topGroups = topGroups[:10]
	}

	stats := H{
		"total_groups":    len(groups),
		"active_groups":   activeGroups,
		"total_articles":  int(totalArticles), // Convert to int for JSON
		"total_threads":   totalThreads,       // Could calculate actual thread count if needed
		"total_size":      0,                  // Could calculate actual size if needed
		"top_groups":      topGroups,
		"last_update":     time.Now().Format(time.RFC3339),
		"backend_version": config.AppVersion, // Use the server's version
		"uptime":          "Running",         // Could track actual uptime
	}

	if !oldestArticle.IsZero() {
		stats["oldest_article"] = oldestArticle.Format(time.RFC3339)
	}
	if !newestArticle.IsZero() {
		stats["newest_article"] = newestArticle.Format(time.RFC3339)
	}

	apiStatsCache.mu.Lock()
	apiStatsCache.stats = stats
	apiStatsCache.at = time.Now()
	apiStatsCache.mu.Unlock()
	c.JSON(http.StatusOK, stats)
}

// getArticlePreview handles public article preview requests (no auth required)
func (s *WebServer) getArticlePreview(c *Context) {
	groupName := c.Param("group")
	articleNumStr := c.Param("articleNum")

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccessAPI(c, groupName) {
		return // Error response already sent by checkGroupAccessAPI
	}

	articleNum, err := strconv.ParseInt(articleNumStr, 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, H{"error": "Invalid article number"})
		return
	}

	// Get group database
	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		c.JSON(http.StatusNotFound, H{"error": "Group not found"})
		return
	}
	defer groupDB.Return()

	// Hidden articles are not found for non-admins (flags from the group DB, not a cached article).
	if _, hide, err := s.DB.GetArticleFlags(groupDB, articleNum); err != nil || s.articleHiddenFor(c, hide) {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[WEB]: getArticlePreview: GetArticleFlags(%s/%d): %v", groupName, articleNum, err)
		}
		c.JSON(http.StatusNotFound, H{"error": "Article not found"})
		return
	}

	// Get article overview for basic info
	overview, err := s.DB.GetOverviewByArticleNum(groupDB, articleNum)
	if err != nil {
		c.JSON(http.StatusNotFound, H{"error": "Article not found"})
		return
	}

	// Get article content (limited for preview)
	article, err := s.DB.GetArticleByNum(groupDB, articleNum)
	if err != nil {
		c.JSON(http.StatusNotFound, H{"error": "Article content not found"})
		return
	}

	// Create preview response with limited content
	// Plain text, not HTML-escaped: a client must insert it as text, never as HTML. No served
	// script fetches it (TestAdfXSSStaticJSNoHTMLSinks keeps HTML sinks out of /static/js).
	// Decoded like the article page body (Content-Transfer-Encoding and charset of the stored
	// headers); encoded words and HTML entities in a body are text and stay as they are.
	// The article may be shared through the article cache: read it under its lock.
	article.Mux.RLock()
	bodyText, headers := article.BodyText, article.HeadersJSON
	article.Mux.RUnlock()
	fullBodyDecoded := models.DecodeBodyText(bodyText, headers)
	bodyPreview := truncateRunes(fullBodyDecoded, 500)

	response := H{
		"article_num": articleNum,
		"group":       groupName,
		"subject":     string(overview.PrintSanitized("subject", groupName)),
		"from":        string(overview.PrintSanitized("fromheader", groupName)),
		"date":        overview.DateSent.Format("2006-01-02 15:04:05"),
		"lines":       overview.Lines,
		"body":        bodyPreview,
	}

	c.JSON(http.StatusOK, response)
}
