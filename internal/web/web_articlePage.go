// Package web provides the HTTP server and web interface for go-pugleaf
package web

// The article view of the reader (plan web-redesign, "URLs and panes" and "Article pane"):
// /groups/{g}/articles/{n} and /groups/{g}/message/{mid} serve the reader (reader.html) with
// the article in the article pane and the list pane beside it, or only one pane with
// ?pane=article or ?pane=list (reader.js).
//
// The list pane shows the list state of the query with row n selected. A bare URL (no list
// state) is a deep link: the list pane shows n's thread when its root is visible to the viewer
// and has a thread_cache row, else the flat date list positioned at n.
//
// Hidden articles (decision D2): for non-admins a hidden article, its fragments and its
// message-id URL answer the same 404 as a missing one; thread navigation reads the rows of
// threadRow (a hidden row has no link) and older/newer come from GetAdjacentArticleNums,
// which skips hidden articles, so no link names a hidden article. Admins see a hidden article
// with a badge.
//
// Nothing here writes to a database. Bounds of one request: the list pane as in
// web_readerPage.go, one child-list and one overview read for the thread navigation (at most
// ListThreadRowBudget articles), one read for older/newer, and for a deep link's flat list one
// date-key read (plus one row for article 1).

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

// query_articleDateKey reads the flat view's date key of one article: its date_sent as stored
// (the text the keyset of GetOverviewsByDatePage compares), or database.DateCursorNull for a
// NULL date.
const query_articleDateKey = `SELECT CASE WHEN date_sent IS NULL THEN 'null'
	ELSE CAST(date_sent AS TEXT) END FROM articles WHERE article_num = ?`

// query_articleFlatBeforeDated and query_articleFlatBeforeNull read the visible row just before
// article 1 in the flat view's order (date_sent DESC as stored, article_num ASC; NULL dates
// last): the last row of the earliest date later than ? (article 1 is dated), or the last
// dated row (article 1 is NULL-dated). Both walk idx_articles_hide_date backwards, one row.
const (
	query_articleFlatBeforeDated = `SELECT CAST(date_sent AS TEXT), article_num FROM articles
	WHERE hide = 0 AND date_sent > ? ORDER BY date_sent ASC, article_num DESC LIMIT 1`
	query_articleFlatBeforeNull = `SELECT CAST(date_sent AS TEXT), article_num FROM articles
	WHERE hide = 0 AND date_sent IS NOT NULL ORDER BY date_sent ASC, article_num DESC LIMIT 1`
)

// articleListPaneID is the id of the list pane: the mobile "Back to list" link of the article
// pane jumps there (the list keeps its state; no request).
const articleListPaneID = "pl-list-pane"

// ArticleView is one article as the article pane and the whole-thread page show it: header,
// actions, details and body (template "article-block" in pane_article.html). The header
// strings are the article's PrintSanitized output (escaped once, by the sanitizer); Body is
// plain text that html/template escapes.
type ArticleView struct {
	Group   string
	Num     int64
	Article *models.Article
	Spam    int // spam counter, read from the group DB (not from the cached Article)
	Hide    int // hide counter, read from the group DB; > 0 only reaches admins (badge)
	Body    []BodyLine
	ID      string // id of the <article> element; "" in the article pane (its wrapper is #pl-article)
	IsRoot  bool   // the thread root (whole-thread page)
	CanPost bool   // logged in: reply and spam forms
	IsAdmin bool   // admin forms
}

// ActionURL is the form action of a spam/hide action on the article: the POST routes
// /groups/{group}/articles/{n}/{action} with the group escaped as one path segment.
func (v ArticleView) ActionURL(action string) string {
	return articleHref(v.Group, v.Num) + "/" + action
}

// Href is the article's canonical URL (no list state).
func (v ArticleView) Href() string {
	return articleHref(v.Group, v.Num)
}

// ArticlePane is the data of the "pane_article" fragment: the article and its navigation.
// Every link keeps the list state of the request; "" means there is no such article.
type ArticlePane struct {
	View           *ArticleView
	Title          string // plain-text subject (document title after a pane swap)
	BackHref       string // mobile: "Back to list" (the list pane on the same page)
	PrevThreadHref string // previous visible article of the thread, in tree order
	NextThreadHref string // next visible article of the thread, in tree order
	ParentHref     string // the visible parent article
	OlderHref      string // older visible article of the group (by number)
	NewerHref      string // newer visible article of the group (by number)
	ThreadHref     string // "Read whole thread": /groups/{g}/thread/{root}
}

// ArticleNavLink is one button of the article pane's navigation; without Href it is shown
// disabled.
type ArticleNavLink struct {
	Href  string
	Icon  string // Bootstrap Icons name
	Label string
	Title string
}

// ThreadLinks are the thread navigation buttons: previous, next, parent.
func (p *ArticlePane) ThreadLinks() []ArticleNavLink {
	return []ArticleNavLink{
		{Href: p.PrevThreadHref, Icon: "arrow-up", Label: "Previous", Title: "Previous article in this thread"},
		{Href: p.NextThreadHref, Icon: "arrow-down", Label: "Next", Title: "Next article in this thread"},
		{Href: p.ParentHref, Icon: "arrow-90deg-up", Label: "Parent", Title: "The article this one replies to"},
	}
}

// GroupLinks are the group navigation buttons: older, newer (by article number).
func (p *ArticlePane) GroupLinks() []ArticleNavLink {
	return []ArticleNavLink{
		{Href: p.OlderHref, Icon: "chevron-left", Label: "Older", Title: "Older article in this group"},
		{Href: p.NewerHref, Icon: "chevron-right", Label: "Newer", Title: "Newer article in this group"},
	}
}

// articleHref is the canonical URL of article num of group.
func articleHref(group string, num int64) string {
	return "/groups/" + url.PathEscape(group) + "/articles/" + strconv.FormatInt(num, 10)
}

// articlePage serves /groups/{group}/articles/{articleNum}.
func (s *WebServer) articlePage(c *Context) {
	groupName := c.Param("group")
	pane := readerPane(c)
	if pane != "" {
		setReaderFragmentHeaders(c)
	}

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccess(c, groupName) {
		return // Error response already sent by checkGroupAccess
	}

	articleNum, err := strconv.ParseInt(c.Param("articleNum"), 10, 64)
	if err != nil {
		s.renderError(c, http.StatusBadRequest, "Invalid Article Number", "The article number must be a valid integer.")
		return
	}

	groupDB, ok := s.articleGroupDB(c, groupName)
	if !ok {
		return
	}
	defer groupDB.Return()
	s.serveArticle(c, groupDB, groupName, articleNum, pane)
}

// articleByMessageIdPage serves /groups/{group}/message/{messageId}: the article view of
// that article (rel=canonical to its /groups/{group}/articles/{n} URL).
func (s *WebServer) articleByMessageIdPage(c *Context) {
	groupName := c.Param("group")
	messageId := c.Param("messageId")
	pane := readerPane(c)
	if pane != "" {
		setReaderFragmentHeaders(c)
	}

	// Check if user can access this group (active status + admin bypass)
	if !s.checkGroupAccess(c, groupName) {
		return // Error response already sent by checkGroupAccess
	}

	groupDB, ok := s.articleGroupDB(c, groupName)
	if !ok {
		return
	}
	defer groupDB.Return()

	// Flags straight from the group DB (never from a cached article): hidden = not found for non-admins.
	articleNum, _, hide, err := s.DB.GetArticleFlagsByMessageID(groupDB, messageId)
	if err != nil || s.articleHiddenFor(c, hide) {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[WEB]: articleByMessageIdPage: GetArticleFlagsByMessageID(%s, %q): %v", groupName, messageId, err)
		}
		s.renderArticleNotFound(c)
		return
	}
	s.serveArticle(c, groupDB, groupName, articleNum, pane)
}

// articleGroupDB opens the group database of an article route (the access check is done);
// on failure it renders the 404 page, as the article routes always did.
func (s *WebServer) articleGroupDB(c *Context, groupName string) (*database.GroupDB, bool) {
	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil || groupDB == nil {
		log.Printf("[WEB]: article: GetGroupDB(%s): %v", groupName, err)
		s.renderError(c, http.StatusNotFound, "Group not found", publicErrorDetail)
		return nil, false
	}
	return groupDB, true
}

// renderArticleNotFound answers a missing article, and a hidden one for non-admins, with the
// same 404 page.
func (s *WebServer) renderArticleNotFound(c *Context) {
	s.renderError(c, http.StatusNotFound, "Article not found",
		"The article does not exist in this group (any more), or it has not been downloaded yet.")
}

// articleHiddenFor reports whether an article with this hide counter is invisible to the
// requester: hidden articles (hide > 0) exist only for admins (D2). Callers read hide with
// GetArticleFlags/GetArticleFlagsByMessageID, never from a cached article.
func (s *WebServer) articleHiddenFor(c *Context, hide int) bool {
	return hide > 0 && !s.isAdminRequest(c)
}

// articleListStateGiven reports whether q carries a list state (any list-state parameter
// with a value); without one an article URL is a deep link.
func articleListStateGiven(q url.Values) bool {
	for _, k := range readerReturnKeys {
		if q.Get(k) != "" {
			return true
		}
	}
	return false
}

// serveArticle serves the article view of num (the page, or the pane in pane). groupDB is
// open and the group access check is done.
func (s *WebServer) serveArticle(c *Context, groupDB *database.GroupDB, groupName string, num int64, pane string) {
	// Flags straight from the group DB (never from a cached article): hidden = not found for non-admins.
	spam, hide, err := s.DB.GetArticleFlags(groupDB, num)
	if err != nil || s.articleHiddenFor(c, hide) {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[WEB]: article: GetArticleFlags(%s/%d): %v", groupName, num, err)
		}
		s.renderArticleNotFound(c)
		return
	}
	showHidden := s.isAdminRequest(c)

	var article *models.Article
	if pane != readerPaneList {
		article, err = s.DB.GetArticleByNum(groupDB, num)
		if err != nil || article == nil {
			s.renderArticleNotFound(c)
			return
		}
		models.BatchSanitizeArticles([]*models.Article{article}, groupName)
	}

	hasIndex, err := readerHasThreadIndex(groupDB)
	if err != nil {
		log.Printf("[WEB]: article: thread index of %s: %v", groupName, err)
		s.renderError(c, http.StatusInternalServerError, "Database error", publicErrorDetail)
		return
	}
	q := c.Request.URL.Query()
	ls := parseListState(groupName, q, readerDefaultView(hasIndex))
	ls.Selected = num
	ls.Explicit = articleListStateGiven(q) // the links of this page keep the given state

	root, rootFound, err := s.DB.GetThreadRootOf(groupDB, num)
	if err != nil {
		log.Printf("[WEB]: article: thread of %d in %s: %v", num, groupName, err)
		rootFound = false
	}

	var list *ReaderList
	if pane != readerPaneArticle {
		list, err = s.articleList(groupDB, ls, ls.Explicit, num, root, rootFound, showHidden, hasIndex)
		if err != nil {
			log.Printf("[WEB]: article: list of %s for %d: %v", groupName, num, err)
			if pane == readerPaneList {
				s.renderError(c, http.StatusInternalServerError, "Database error", publicErrorDetail)
				return
			}
			// The article is what was asked for: show it with an empty list.
			list = s.readerNewList(ls, hasIndex)
			list.Empty = "The message list could not be loaded."
		}
		if pane == readerPaneList {
			s.renderReaderFragment(c, "pane_threadlist", list)
			return
		}
	}

	ap := s.articlePane(c, groupDB, groupName, article, spam, hide, ls, list, root, rootFound, showHidden)
	if pane == readerPaneArticle {
		s.renderArticleFragment(c, "pane_article", ap)
		return
	}
	data := ReaderPageData{
		TemplateData: s.getBaseTemplateData(c, ap.Title),
		Group:        groupName,
		Star:         s.favStarData(c, groupName),
		List:         list,
		Article:      ap,
		Canonical:    articleHref(groupName, num),
		NoIndex:      ls.Open > 0 || ls.ExpandAll,
		DefaultView:  readerDefaultView(hasIndex),
	}
	s.renderReaderPage(c, data)
}

// articleList returns the list pane of an article URL: the list state of the query when one
// is given, else n's thread (articleThreadList), else the flat list positioned at n.
func (s *WebServer) articleList(groupDB *database.GroupDB, ls ListState, stateGiven bool, num, root int64, rootFound, showHidden, hasIndex bool) (*ReaderList, error) {
	if stateGiven {
		return s.readerStateList(groupDB, ls, showHidden, hasIndex)
	}
	if rootFound {
		list, ok, err := s.articleThreadList(groupDB, ls, root, showHidden)
		if err != nil || ok {
			return list, err
		}
	}
	flat := ls.WithView(ListViewFlat)
	var key sql.NullString
	if err := database.RetryableQueryRowScan(groupDB.DB, query_articleDateKey, []interface{}{num}, &key); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	} else {
		cur, ok, err := articleFlatCursor(groupDB, num, key.String)
		if err != nil {
			return nil, err
		}
		if ok {
			flat = flat.WithCursor(cur)
		}
	}
	return s.readerFlatList(groupDB, flat, showHidden, hasIndex)
}

// articleThreadList returns the single thread view of root for the list pane of a deep link,
// with ok false when root is not visible to the viewer (a hidden root stays unrevealed for
// non-admins) or has no thread_cache row (the thread is not listed).
func (s *WebServer) articleThreadList(groupDB *database.GroupDB, ls ListState, root int64, showHidden bool) (list *ReaderList, ok bool, err error) {
	cls, err := s.DB.GetThreadChildLists(groupDB, []int64{root}, 0)
	if err != nil {
		return nil, false, err
	}
	if cls[root] == nil {
		return nil, false, nil
	}
	list, redirect, found, err := s.readerThreadList(groupDB, ls, root, showHidden)
	if err != nil {
		return nil, false, err
	}
	if !found || redirect > 0 || list == nil {
		return nil, false, nil
	}
	return list, true, nil
}

// articleFlatCursor returns the flat view's cursor that starts a page (newest first) with
// article num, whose date key (stored date_sent text, or "null") is key: the keyset position
// just before num. For num > 1 that is (key, num-1): the rows of num's date with a number
// below num precede it, the others follow, num first. Article 1 has no smaller number: its
// cursor is the visible row just before it in that order, read from the group DB; with none,
// article 1 heads the list and ok is false (no cursor). ok is also false when key, or the
// preceding row's date, is no date key (the list then starts at the newest page).
func articleFlatCursor(groupDB *database.GroupDB, num int64, key string) (database.DateCursor, bool, error) {
	if num > 1 {
		cur, ok := database.ParseDateCursor(num-1, key)
		return cur, ok, nil
	}
	if num != 1 {
		return database.DateCursor{}, false, nil
	}
	query, args := query_articleFlatBeforeNull, []interface{}(nil)
	if key != database.DateCursorNull {
		if _, ok := database.ParseDateCursor(1, key); !ok {
			return database.DateCursor{}, false, nil
		}
		query, args = query_articleFlatBeforeDated, []interface{}{key}
	}
	var before string
	var beforeNum int64
	if err := database.RetryableQueryRowScan(groupDB.DB, query, args, &before, &beforeNum); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return database.DateCursor{}, false, nil
		}
		return database.DateCursor{}, false, err
	}
	cur, ok := database.ParseDateCursor(beforeNum, before)
	return cur, ok, nil
}

// articlePane builds the article pane of article num.
func (s *WebServer) articlePane(c *Context, groupDB *database.GroupDB, groupName string, article *models.Article,
	spam, hide int, ls ListState, list *ReaderList, root int64, rootFound, showHidden bool) *ArticlePane {

	num := ls.Selected
	session := s.getWebSession(c)
	view := &ArticleView{
		Group:   groupName,
		Num:     num,
		Article: article,
		Spam:    spam,
		Hide:    hide,
		Body:    articleBodyLines(article, groupName),
		CanPost: session != nil && session.User != nil,
		IsAdmin: showHidden,
	}
	ap := &ArticlePane{View: view, Title: article.GetCleanSubject(), BackHref: "#" + articleListPaneID}

	if older, newer, err := s.DB.GetAdjacentArticleNums(groupDB, num); err != nil {
		log.Printf("[WEB]: article: neighbours of %d in %s: %v", num, groupName, err)
	} else {
		if older > 0 {
			ap.OlderHref = ls.ArticleHref(older)
		}
		if newer > 0 {
			ap.NewerHref = ls.ArticleHref(newer)
		}
	}

	if !rootFound {
		return ap
	}
	var rows []ThreadRow
	if list != nil && list.Thread != nil && list.Thread.Root == root && len(list.Blocks) > 0 {
		// The list pane is this thread, built with the same list state.
		for _, r := range list.Blocks[0].Rows {
			rows = append(rows, r.ThreadRow)
		}
	} else {
		var err error
		if rows, err = s.articleThreadRows(groupDB, ls, root, showHidden); err != nil {
			log.Printf("[WEB]: article: thread %d of %d in %s: %v", root, num, groupName, err)
			return ap
		}
	}
	if len(rows) > 0 && rows[0].ArticleNum == root && rows[0].Href != "" {
		ap.ThreadHref = readerFlatThreadHref(groupName, root)
	}
	prev, next, parent := threadNeighbours(rows, num)
	if prev != nil {
		ap.PrevThreadHref = prev.Href
	}
	if next != nil {
		ap.NextThreadHref = next.Href
	}
	if parent != nil {
		ap.ParentHref = parent.Href
	}
	return ap
}

// articleThreadRows returns the rows of root's thread in tree order (readerBlocks: at most
// ListThreadRowBudget articles, hidden rows as placeholders without a link), or nil when the
// root row or its thread_cache row is missing.
func (s *WebServer) articleThreadRows(groupDB *database.GroupDB, ls ListState, root int64, showHidden bool) ([]ThreadRow, error) {
	ovs, err := s.DB.GetOverviewsByArticleNums(groupDB, []int64{root})
	if err != nil {
		return nil, err
	}
	rootOv := ovs[root]
	if rootOv == nil {
		return nil, nil
	}
	cls, err := s.DB.GetThreadChildLists(groupDB, []int64{root}, 0)
	if err != nil {
		return nil, err
	}
	cl := cls[root]
	if cl == nil {
		return nil, nil
	}
	entry := &database.ThreadRootEntry{Root: rootOv, Replies: cl.Count}
	budget := func(used int) int { return ListThreadRowBudget - used }
	blocks, _, err := s.readerBlocks(groupDB, []*database.ThreadRootEntry{entry}, map[int64]bool{root: true}, cls, ls, showHidden, budget)
	if err != nil || len(blocks) == 0 {
		return nil, err
	}
	return blocks[0].Rows, nil
}

// threadNeighbours returns the rows before and after article num in rows (tree order) that
// link to an article, and its parent row when that links; nil where there is none. Rows
// without a link (hidden for the viewer, not available) are skipped, never returned.
func threadNeighbours(rows []ThreadRow, num int64) (prev, next, parent *ThreadRow) {
	at := -1
	for i := range rows {
		if rows[i].ArticleNum == num {
			at = i
			break
		}
	}
	if at < 0 {
		return nil, nil, nil
	}
	for j := at - 1; j >= 0; j-- {
		if rows[j].Href != "" {
			prev = &rows[j]
			break
		}
	}
	for j := at + 1; j < len(rows); j++ {
		if rows[j].Href != "" {
			next = &rows[j]
			break
		}
	}
	if d := rows[at].Depth; d > 0 {
		for j := at - 1; j >= 0; j-- {
			if rows[j].Depth == d-1 {
				if rows[j].Href != "" {
					parent = &rows[j]
				}
				break
			}
		}
	}
	return prev, next, parent
}
