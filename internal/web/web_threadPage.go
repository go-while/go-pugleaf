// Package web provides the HTTP server and web interface for go-pugleaf
package web

import (
	"database/sql"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// The "read whole thread" page /groups/{group}/thread/{threadRoot}: every article of the
// thread with its full body, ThreadMessages_perPage replies per page (the root comes first on
// page 1). The articles look like the article pane (template "article-block" of
// pane_article.html). The tree of the thread is the reader's thread view
// /groups/{group}/threads/{root}.

const ThreadMessages_perPage int = 50 // Static page size for optimal caching

// ThreadPageData is the data of thread.html.
type ThreadPageData struct {
	TemplateData
	Group        string
	Root         int64
	Subject      string // plain-text subject of the root
	RootHidden   bool   // the root is hidden (only admins get here): badge
	Messages     []*ArticleView
	MessageCount int // root + replies (display only)
	Page         int
	TotalPages   int
	Pager        ThreadPager
	GroupHref    string // the group's reader
	TreeHref     string // the reader's thread view of the root
}

// ThreadPager is the pager of the whole-thread page; "" where there is no such page.
type ThreadPager struct {
	FirstHref string
	PrevHref  string
	NextHref  string
	LastHref  string
}

// threadPageHref is page p of the whole-thread page of root.
func threadPageHref(group string, root int64, p int) string {
	href := readerFlatThreadHref(group, root)
	if p > 1 {
		href += "?page=" + strconv.Itoa(p)
	}
	return href
}

// singleThreadPage displays all messages in a single thread as a flat list with pagination.
// A missing root, and a hidden one for non-admins, answers 404 (the same page for both);
// hidden replies are left out by GetCachedThreadReplies. A root without a thread_cache row
// (a -no-threading group, a partial thread index) is shown alone.
func (s *WebServer) singleThreadPage(c *Context) {
	groupName := c.Param("group")
	threadRootStr := c.Param("threadRoot")

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccess(c, groupName) {
		return // Error response already sent by checkGroupAccess
	}

	threadRoot, err := strconv.ParseInt(threadRootStr, 10, 64)
	if err != nil {
		s.renderError(c, http.StatusBadRequest, "Invalid Thread", "Invalid thread root parameter")
		return
	}

	// Get pagination parameters
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || page < 1 {
		page = 1
	}

	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		log.Printf("[WEB]: singleThreadPage: GetGroupDB(%s): %v", groupName, err)
		s.renderError(c, http.StatusNotFound, "Group not found", publicErrorDetail)
		return
	}
	defer groupDB.Return()

	notFound := func() {
		s.renderError(c, http.StatusNotFound, "Thread Not Found", "This thread does not exist (any more).")
	}
	// Get the thread root overview first; hidden = not found for non-admins (D2).
	rootOverview, err := s.DB.GetOverviewByArticleNum(groupDB, threadRoot)
	if err != nil || rootOverview == nil {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[WEB]: singleThreadPage: root %d of %s: %v", threadRoot, groupName, err)
		}
		notFound()
		return
	}
	if s.articleHiddenFor(c, rootOverview.Hide) {
		notFound()
		return
	}

	// Use cached thread replies with pagination
	fetchedPage := page
	threadReplies, totalReplies, err := s.threadPageReplies(groupDB, threadRoot, fetchedPage)
	if err != nil {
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
		threadReplies, _, err = s.threadPageReplies(groupDB, threadRoot, page)
		if err != nil {
			s.renderError(c, http.StatusInternalServerError, "Failed to load thread replies", publicErrorDetail)
			return
		}
	}

	// Prepare overviews for this page (root + current page of replies)
	var pageOverviews []*models.Overview
	if page == 1 {
		pageOverviews = append(pageOverviews, rootOverview)
	}
	pageOverviews = append(pageOverviews, threadReplies...)

	session := s.getWebSession(c)
	canPost := session != nil && session.User != nil
	isAdmin := s.isAdminRequest(c)

	// Load full articles for the current page only (at most ThreadMessages_perPage+1). The
	// counters come from the overview rows just read, never from a cached article.
	var articles []*models.Article
	var views []*ArticleView
	for _, overview := range pageOverviews {
		if overview == nil || (overview.Hide != 0 && (overview.ArticleNum != threadRoot || !isAdmin)) {
			continue // hidden replies are never listed; a hidden root reaches admins only
		}
		article, err := s.DB.GetArticleByNum(groupDB, overview.ArticleNum)
		if err != nil || article == nil {
			log.Printf("[WEB]: singleThreadPage: article %d of %s: %v", overview.ArticleNum, groupName, err)
			continue
		}
		articles = append(articles, article)
		views = append(views, &ArticleView{
			Group:   groupName,
			Num:     overview.ArticleNum,
			Article: article,
			Spam:    overview.Spam,
			Hide:    overview.Hide,
			ID:      "article-" + strconv.FormatInt(overview.ArticleNum, 10),
			IsRoot:  overview.ArticleNum == threadRoot,
			CanPost: canPost,
			IsAdmin: isAdmin,
		})
	}

	// Batch sanitize all thread articles for better performance
	models.BatchSanitizeArticles(articles, groupName)
	for _, v := range views {
		v.Body = articleBodyLines(v.Article, groupName)
	}

	subject := rootOverview.GetCleanSubject()
	data := ThreadPageData{
		TemplateData: s.getBaseTemplateData(c, subject+" - Thread"),
		Group:        groupName,
		Root:         threadRoot,
		Subject:      subject,
		RootHidden:   rootOverview.Hide > 0,
		Messages:     views,
		MessageCount: totalMessages,
		Page:         page,
		TotalPages:   totalPages,
		GroupHref:    "/groups/" + url.PathEscape(groupName),
		TreeHref:     "/groups/" + url.PathEscape(groupName) + "/threads/" + strconv.FormatInt(threadRoot, 10),
	}
	if page > 1 {
		data.Pager.FirstHref = threadPageHref(groupName, threadRoot, 1)
		data.Pager.PrevHref = threadPageHref(groupName, threadRoot, page-1)
	}
	if page < totalPages {
		data.Pager.NextHref = threadPageHref(groupName, threadRoot, page+1)
		data.Pager.LastHref = threadPageHref(groupName, threadRoot, totalPages)
	}

	s.renderPage(c, http.StatusOK, data, "thread.html", "pane_article.html")
}

// threadPageReplies returns one page of the visible replies of root and the number of
// replies. A root without a thread_cache row has none.
func (s *WebServer) threadPageReplies(groupDB *database.GroupDB, root int64, page int) ([]*models.Overview, int, error) {
	replies, total, err := s.DB.GetCachedThreadReplies(groupDB, root, page, ThreadMessages_perPage)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		log.Printf("[WEB]: singleThreadPage: GetCachedThreadReplies(%s/%d page=%d): %v", groupDB.Newsgroup, root, page, err)
		return nil, 0, err
	}
	// The reply rows carry no counters: read spam and hide of this page's replies (at most
	// ThreadMessages_perPage rows) from the group DB, so the action buttons show the stored
	// counts and a reply hidden since the first query is left out.
	if len(replies) > 0 {
		nums := make([]int64, 0, len(replies))
		for _, r := range replies {
			if r != nil {
				nums = append(nums, r.ArticleNum)
			}
		}
		flags, err := s.DB.GetOverviewsByArticleNums(groupDB, nums)
		if err != nil {
			log.Printf("[WEB]: singleThreadPage: counters of %s/%d page=%d: %v", groupDB.Newsgroup, root, page, err)
			return nil, 0, err
		}
		for _, r := range replies {
			if r == nil {
				continue
			}
			if f := flags[r.ArticleNum]; f != nil {
				r.Spam, r.Hide = f.Spam, f.Hide
			}
		}
	}
	return replies, total, nil
}
