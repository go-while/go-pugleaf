package web

// The reader of a group (plan web-redesign, "URLs and panes" and "Thread list (no DB writes
// during GET)"): the list pane (threads view as a treegrid, or the flat date list) and, on
// group and thread URLs, the group summary in the article pane (the article URLs are in
// web_articlePage.go). The handlers read with the queries of
// internal/database/thread_list.go only; nothing here writes to a database (unlike
// BuildThreadTree/GetThreadTreeView, which store cached_trees/tree_stats rows).
//
// Bounds of one request:
//   - threads view: at most ListThreadsPerPage+1 roots, one child-list query for the threads to
//     expand and one overview query for their replies. A thread is expanded only when all of its
//     replies fit into what is left of ListPageRowBudget, so one page builds trees of at most
//     ListPageRowBudget articles (buildTreeFromOverviews logs one line per reply whose parent is
//     outside the group, so this also bounds the log lines of a page view);
//   - single thread view: at most ListThreadRowBudget articles; a longer thread, or one whose
//     child list is over database.ThreadChildListDefaultMaxLen, is shown collapsed with a link to
//     the paged flat thread view;
//   - flat view: one keyset page of ListFlatPerPage articles.
//
// Hidden articles (decision D2): hidden roots are never listed (GetThreadRootsPage), a hidden
// root is 404 for non-admins on the thread view and its fragment, a hidden reply shows only the
// "[hidden article]" placeholder (threadRow). The flat view's keyset cursor is carried in its
// links (?cursor=<num>&cdate=<date>, built from the last row the viewer saw) and never looked
// up, so it neither depends on that row still being there nor tells hidden from expired rows.

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// Fragments of the reader (?pane=): the same URL answers only the list pane or only the
// article pane (reader.js). The article pane of a group or thread URL is the group summary.
const (
	readerPaneList    = "list"
	readerPaneArticle = "article"
)

// readerCursorKeyParam is the query parameter of the flat view's cursor date key
// (database.DateCursor.DateKey), next to ListState's ?cursor=.
const readerCursorKeyParam = "cdate"

// Limits of the sidebar tree fragment (/nav/tree).
const (
	navTreeLimit   = 100 // sub-hierarchies and groups listed per level; the rest via "More"
	navTreeMaxPath = 255 // longest accepted ?path=
	navTreeMaxHier = 4   // the hierarchy routes go four segments deep
)

// query_readerHasThreadIndex reports whether the group has any thread_cache row (groups
// imported with -no-threading have none and default to the flat view).
const query_readerHasThreadIndex = `SELECT EXISTS(SELECT 1 FROM thread_cache)`

// ReaderPageData is the data of reader.html.
type ReaderPageData struct {
	TemplateData
	Group       string
	Star        FavStarData
	Info        *ReaderGroupInfo // nil when the newsgroups row could not be read
	List        *ReaderList
	Article     *ArticlePane // the article pane of an article URL; nil: the group summary
	Canonical   string       // rel=canonical of this pane state
	NoIndex     bool         // ?open= and ?expand= variants: robots noindex
	DefaultView string       // the group's default list view (reader.js names it in list links of an article URL)
}

// readerSummaryPane is the data of the "pane_article_empty" fragment: the group summary of
// the article pane (?pane=article on a group or thread URL).
type readerSummaryPane struct {
	Group string
	Info  *ReaderGroupInfo
}

// ReaderGroupInfo is the group summary of the empty article pane.
type ReaderGroupInfo struct {
	Description  string
	MessageCount int64
}

// ReaderList is the data of the list pane (pane_threadlist.html).
type ReaderList struct {
	Group       string
	State       ListState
	Flat        bool              // flat view: Rows; threads and thread view: Blocks
	Thread      *ReaderThreadHead // single thread view (/groups/{g}/threads/{root})
	Blocks      []ReaderBlock
	Rows        []ReaderRow
	Columns     []ReaderColumn
	ColSpan     int
	Views       []ReaderViewLink
	ExpandHref  string // threads view: toggles ?expand=all
	ExpandLabel string
	SortNote    string // "sorted within this page" for subject, from and lines
	Notice      string // e.g. no thread index
	Empty       string // text when there is no row
	Label       string // accessible name of the table
	Pager       ReaderPager
}

// ReaderThreadHead is the header of the single thread view.
type ReaderThreadHead struct {
	Root     int64
	Subject  string
	BackHref string // the group's list in the same list state
	FlatHref string // /groups/{g}/thread/{root}: the paged flat thread view
}

// ReaderBlock is one thread of the list: <tbody id="thread-Root">.
type ReaderBlock struct {
	Root     int64
	Rows     []ReaderRow
	Note     string // shown below the rows: thread too large, replies left out
	NoteHref string
}

// ReaderRow is one row of the treegrid. ThreadRow carries the hidden-article rule; the rest is
// what the template cannot compute (aria positions, links, formatted dates).
type ReaderRow struct {
	ThreadRow
	Level       int    // aria-level (Depth+1)
	PosInSet    int    // aria-posinset among the shown siblings
	SetSize     int    // aria-setsize: shown siblings
	TwistyHref  string // root rows of the threads view: expand or collapse link (works without JS)
	TwistyOpen  bool   // the twisty collapses
	ShowReplies bool   // the Replies column exists (not in the flat view)
	DateISO     string // <time datetime>, "" when unknown or hidden
	DateText    string
}

// ReaderColumn is one column header; Href sorts by it.
type ReaderColumn struct {
	Key      string
	Label    string
	Href     string
	Title    string
	AriaSort string // "ascending" or "descending" on the sorted column
}

// ReaderViewLink is one entry of the view switch.
type ReaderViewLink struct {
	Label   string
	Icon    string
	Href    string
	Current bool
}

// ReaderPager is the pager below the list.
type ReaderPager struct {
	Show      bool
	Label     string
	FirstHref string
	PrevHref  string
	NextHref  string
}

// NavTreeData is the data of the "nav_tree" fragment (reader.html).
type NavTreeData struct {
	ID       string
	Items    []NavTreeItem
	MoreHref string
}

// NavTreeItem is one entry of a sidebar tree level.
type NavTreeItem struct {
	Label string
	Href  string
	Path  string // hierarchy path for a further /nav/tree request; "" for groups
	Title string
	Icon  string
	Count int
}

// readerPane returns the requested fragment (?pane=list or ?pane=article) or "" for the whole
// page.
func readerPane(c *Context) string {
	switch p := c.Query("pane"); p {
	case readerPaneList, readerPaneArticle:
		return p
	}
	return ""
}

// setReaderFragmentHeaders marks a fragment response: never indexed, never stored by a cache
// (its content depends on the viewer).
func setReaderFragmentHeaders(c *Context) {
	c.Header("X-Robots-Tag", "noindex")
	c.Header("Cache-Control", "private, no-store")
}

// readerHasThreadIndex reports whether the group's thread_cache has any row.
func readerHasThreadIndex(groupDB *database.GroupDB) (bool, error) {
	var n int
	if err := database.RetryableQueryRowScan(groupDB.DB, query_readerHasThreadIndex, nil, &n); err != nil {
		return false, err
	}
	return n != 0, nil
}

// readerDefaultView is the view of a group without ?view=.
func readerDefaultView(hasIndex bool) string {
	if hasIndex {
		return ListViewThreads
	}
	return ListViewFlat
}

// serveReaderList serves /groups/{g}: the reader page or one of its fragments. The group
// access check is done and groupDB is open.
func (s *WebServer) serveReaderList(c *Context, groupDB *database.GroupDB, groupName, pane string) {
	if pane == readerPaneArticle {
		// Only the article pane: the group summary; no list is read.
		s.renderReader(c, groupName, pane, groupName, nil, "", false)
		return
	}
	showHidden := s.isAdminRequest(c)
	hasIndex, err := readerHasThreadIndex(groupDB)
	if err != nil {
		log.Printf("[WEB]: reader: thread index of %s: %v", groupName, err)
		s.renderError(c, http.StatusInternalServerError, "Database error", publicErrorDetail)
		return
	}
	ls := parseListState(groupName, c.Request.URL.Query(), readerDefaultView(hasIndex))

	list, err := s.readerStateList(groupDB, ls, showHidden, hasIndex)
	if err != nil {
		log.Printf("[WEB]: reader: list of %s (%s): %v", groupName, ls.View, err)
		s.renderError(c, http.StatusInternalServerError, "Database error", publicErrorDetail)
		return
	}
	canon := list.State
	canon.Open, canon.ExpandAll = 0, false
	s.renderReader(c, groupName, pane, groupName, list, canon.Href(), ls.Open > 0 || ls.ExpandAll)
}

// readerStateList builds the list pane of the list state ls: the threads view or the flat view.
func (s *WebServer) readerStateList(groupDB *database.GroupDB, ls ListState, showHidden, hasIndex bool) (*ReaderList, error) {
	if ls.View == ListViewThreads {
		return s.readerThreadsList(groupDB, ls, showHidden, hasIndex)
	}
	return s.readerFlatList(groupDB, ls, showHidden, hasIndex)
}

// readerThreadPage serves /groups/{group}/threads/{threadRoot}: the thread expanded in the
// list pane. A hidden or missing root is 404 for non-admins (the same answer for both).
func (s *WebServer) readerThreadPage(c *Context) {
	groupName := c.Param("group")
	pane := readerPane(c)
	if pane != "" {
		setReaderFragmentHeaders(c)
	}
	if !s.checkGroupAccess(c, groupName) {
		return // Error response already sent by checkGroupAccess
	}
	root, err := strconv.ParseInt(c.Param("threadRoot"), 10, 64)
	if err != nil {
		s.renderError(c, http.StatusBadRequest, "Invalid Thread", "Invalid thread root parameter")
		return
	}
	groupDB, err := s.DB.GetGroupDB(groupName)
	if err != nil {
		log.Printf("[WEB]: reader: GetGroupDB(%s): %v", groupName, err)
		s.renderError(c, http.StatusInternalServerError, "Database error", publicErrorDetail)
		return
	}
	defer groupDB.Return()

	showHidden := s.isAdminRequest(c)
	hasIndex, err := readerHasThreadIndex(groupDB)
	if err != nil {
		log.Printf("[WEB]: reader: thread index of %s: %v", groupName, err)
		s.renderError(c, http.StatusInternalServerError, "Database error", publicErrorDetail)
		return
	}
	ls := parseListState(groupName, c.Request.URL.Query(), readerDefaultView(hasIndex))

	list, redirect, found, err := s.readerThreadList(groupDB, ls, root, showHidden)
	if err != nil {
		log.Printf("[WEB]: reader: thread %d in %s: %v", root, groupName, err)
		s.renderError(c, http.StatusInternalServerError, "Database error", publicErrorDetail)
		return
	}
	if !found {
		s.renderError(c, http.StatusNotFound, "Thread Not Found", "This thread does not exist (any more).")
		return
	}
	if redirect > 0 {
		q := ls.Query()
		if pane != "" {
			q.Set("pane", pane)
		}
		target := ls.ThreadHref(redirect)
		if len(q) > 0 {
			target += "?" + q.Encode()
		}
		// 302, not 301: whether a reply moves to its thread depends on the viewer (the root
		// must be visible to them), so no cache may keep the answer.
		c.Redirect(http.StatusFound, target)
		return
	}
	s.renderReader(c, groupName, pane, list.Thread.Subject, list, ls.ThreadHref(root), false)
}

// renderReader writes the reader page of a group or thread URL (the article pane shows the
// group summary), or only the requested pane.
func (s *WebServer) renderReader(c *Context, groupName, pane, title string, list *ReaderList, canonical string, noIndex bool) {
	switch pane {
	case readerPaneList:
		s.renderReaderFragment(c, "pane_threadlist", list)
		return
	case readerPaneArticle:
		s.renderArticleFragment(c, "pane_article_empty", readerSummaryPane{Group: groupName, Info: s.readerGroupInfo(groupName)})
		return
	}
	data := ReaderPageData{
		TemplateData: s.getBaseTemplateData(c, title),
		Group:        groupName,
		Star:         s.favStarData(c, groupName),
		Info:         s.readerGroupInfo(groupName),
		List:         list,
		Canonical:    canonical,
		NoIndex:      noIndex,
	}
	if list != nil {
		data.DefaultView = list.State.defaultViewOrThreads()
	}
	s.renderReaderPage(c, data)
}

// renderReaderPage writes reader.html with its panes.
func (s *WebServer) renderReaderPage(c *Context, data ReaderPageData) {
	s.renderPage(c, http.StatusOK, data, "reader.html", "pane_threadlist.html", "pane_article.html", "fav_star.html")
}

// renderReaderFragment writes one template of pane_threadlist.html without the page shell.
func (s *WebServer) renderReaderFragment(c *Context, exec string, data *ReaderList) {
	if err := writeTemplateSet(c, http.StatusOK, "reader-pane", nil, exec, data, "pane_threadlist.html"); err != nil {
		log.Printf("[WEB]: reader: fragment %s: %v", exec, err)
		s.renderError(c, http.StatusInternalServerError, "Template error", publicErrorDetail)
	}
}

// renderArticleFragment writes one template of pane_article.html without the page shell.
func (s *WebServer) renderArticleFragment(c *Context, exec string, data any) {
	if err := writeTemplateSet(c, http.StatusOK, "reader-article-pane", nil, exec, data, "pane_article.html"); err != nil {
		log.Printf("[WEB]: reader: fragment %s: %v", exec, err)
		s.renderError(c, http.StatusInternalServerError, "Template error", publicErrorDetail)
	}
}

// readerGroupInfo returns the summary of the empty article pane, or nil.
func (s *WebServer) readerGroupInfo(groupName string) *ReaderGroupInfo {
	ng, err := s.DB.GetNewsgroupByName(groupName)
	if err != nil || ng == nil {
		return nil
	}
	return &ReaderGroupInfo{Description: ng.Description, MessageCount: ng.MessageCount}
}

// readerThreadsList builds the threads view of one page.
func (s *WebServer) readerThreadsList(groupDB *database.GroupDB, ls ListState, showHidden, hasIndex bool) (*ReaderList, error) {
	list := s.readerNewList(ls, hasIndex)
	sortKey, desc := ls.GroupSort()
	page, err := s.DB.GetThreadRootsPage(groupDB, sortKey, desc, ls.Offset(), ListThreadsPerPage+1)
	if err != nil {
		return nil, err
	}
	entries := page.Entries
	// One root more than a page tells whether a next page exists (Total counts hidden roots, an
	// upper bound, so it is not used for that).
	more := len(entries) > ListThreadsPerPage
	if more {
		entries = entries[:ListThreadsPerPage]
	}

	wanted := make(map[int64]bool)
	for _, e := range entries {
		if e == nil || e.Root == nil {
			continue
		}
		if ls.ExpandAll || e.Root.ArticleNum == ls.Open {
			wanted[e.Root.ArticleNum] = true
		}
	}
	blocks, notes, err := s.readerBlocks(groupDB, entries, wanted, nil, ls, showHidden, nextThreadBudget)
	if err != nil {
		return nil, err
	}
	sortBlocksWithinPage(blocks, ls.Sort, ls.Order == ListOrderDesc)
	list.Blocks = readerWrapBlocks(blocks, notes, ls, true)

	list.Pager.Label = "Page " + strconv.Itoa(ls.Page)
	if ls.Page > 1 {
		list.Pager.FirstHref = ls.WithOpen(0).WithPage(1).Href()
		list.Pager.PrevHref = ls.WithOpen(0).WithPage(ls.Page - 1).Href()
	}
	if more && ls.Page < listMaxPage() {
		list.Pager.NextHref = ls.WithOpen(0).WithPage(ls.Page + 1).Href()
	}
	list.Pager.Show = ls.Page > 1 || list.Pager.NextHref != ""
	switch {
	case len(list.Blocks) > 0:
	case ls.Page > 1:
		list.Empty = "There are no threads on page " + strconv.Itoa(ls.Page) + "."
	case hasIndex:
		list.Empty = "There are no threads to show."
	default:
		list.Empty = "There are no threads to show: this group has no thread index."
	}
	return list, nil
}

// readerThreadList builds the single thread view of root. redirect is the root of the thread
// root belongs to, when root is a reply whose (visible) thread has a thread_cache row; found
// is false when root does not exist or is hidden from the viewer.
func (s *WebServer) readerThreadList(groupDB *database.GroupDB, ls ListState, root int64, showHidden bool) (list *ReaderList, redirect int64, found bool, err error) {
	rootOv, err := s.readerVisibleArticle(groupDB, root, showHidden)
	if err != nil || rootOv == nil {
		return nil, 0, false, err
	}
	cls, err := s.DB.GetThreadChildLists(groupDB, []int64{root}, 0)
	if err != nil {
		return nil, 0, false, err
	}
	cl := cls[root]
	if cl == nil {
		// Not a thread root (or a group without a thread index): a reply goes to its thread
		// when that thread is listed (has a thread_cache row) and visible to the viewer;
		// otherwise the article is shown as a thread of its own.
		if r, ok, err := s.DB.GetThreadRootOf(groupDB, root); err != nil {
			log.Printf("[WEB]: reader: thread of %d in %s: %v", root, groupDB.Newsgroup, err)
		} else if ok && r != root {
			if target, err := s.readerVisibleArticle(groupDB, r, showHidden); err != nil {
				return nil, 0, false, err
			} else if target != nil {
				rcls, err := s.DB.GetThreadChildLists(groupDB, []int64{r}, 0)
				if err != nil {
					return nil, 0, false, err
				}
				if rcls[r] != nil {
					return nil, r, true, nil
				}
			}
		}
	}
	entry := &database.ThreadRootEntry{Root: rootOv}
	if cl != nil {
		entry.Replies = cl.Count
	}
	budget := func(used int) int { return ListThreadRowBudget - used }
	blocks, notes, err := s.readerBlocks(groupDB, []*database.ThreadRootEntry{entry}, map[int64]bool{root: true}, cls, ls, showHidden, budget)
	if err != nil {
		return nil, 0, false, err
	}
	list = s.readerNewList(ls, true)
	list.Views, list.ExpandHref, list.ExpandLabel, list.SortNote, list.Notice = nil, "", "", "", ""
	list.Blocks = readerWrapBlocks(blocks, notes, ls, false)
	subject := hiddenArticleSubject
	if len(list.Blocks) > 0 && len(list.Blocks[0].Rows) > 0 {
		subject = list.Blocks[0].Rows[0].Subject
	}
	back := ls
	back.Open = 0
	list.Thread = &ReaderThreadHead{
		Root:     root,
		Subject:  subject,
		BackHref: back.Href(),
		FlatHref: readerFlatThreadHref(ls.Group, root),
	}
	list.Label = "Thread " + subject
	// The thread keeps its tree order: no sort links. The Replies column is there whatever
	// the list's view (the rows carry it).
	list.Columns = []ReaderColumn{
		{Key: ListSortSubject, Label: "Subject"},
		{Key: ListSortFrom, Label: "From"},
		{Key: ListSortDate, Label: "Date"},
		{Key: ListSortLines, Label: "Lines"},
		{Key: ListSortReplies, Label: "Replies"},
	}
	list.ColSpan = len(list.Columns)
	return list, 0, true, nil
}

// readerFlatList builds one page of the flat date list. A page after the first is reached with
// ?cursor=<num>&cdate=<key>: the key of the last row of the previous page as its Next link
// carried it (database.DateCursor; parseListState keeps a cursor only with a valid key). The
// key is used as given, never looked up, so the page continues the same when that row has
// expired or was hidden since. Every link of the page that keeps the cursor (rows, sorts within
// the page, the canonical URL) carries its key, as ListState.Query does.
func (s *WebServer) readerFlatList(groupDB *database.GroupDB, ls ListState, showHidden, hasIndex bool) (*ReaderList, error) {
	cur := ls.DateCursor()
	if cur.Num <= 0 {
		ls = ls.WithCursor(database.DateCursor{})
	}
	list := s.readerNewList(ls, hasIndex)
	_, desc := ls.GroupSort()
	ovs, next, more, err := s.DB.GetOverviewsByDatePage(groupDB, cur, ListFlatPerPage, !desc)
	if err != nil {
		return nil, err
	}
	rows := flatRows(ovs, ls, showHidden)
	sortRowsWithinPage(rows, ls.Sort, ls.Order == ListOrderDesc)
	list.Flat = true
	list.Rows = readerWrapRows(rows, false)

	if ls.Cursor > 0 {
		list.Pager.FirstHref = ls.WithCursor(database.DateCursor{}).Href()
	}
	if more && next.Num > 0 {
		// The keyset continues after the last row in date order (not after the last row of a
		// sort within the page), a row this viewer was shown.
		list.Pager.NextHref = ls.WithCursor(next).Href()
	}
	list.Pager.Show = list.Pager.FirstHref != "" || list.Pager.NextHref != ""
	if len(list.Rows) == 0 {
		if ls.Cursor > 0 {
			list.Empty = "There are no more articles."
		} else {
			list.Empty = "There are no articles in this group yet."
		}
	}
	return list, nil
}

// readerNewList returns a list with the parts every view shares: columns, view switch and
// notes.
func (s *WebServer) readerNewList(ls ListState, hasIndex bool) *ReaderList {
	list := &ReaderList{Group: ls.Group, State: ls}
	threads := ls.View == ListViewThreads
	dateKey := ListSortDate
	if threads {
		dateKey = ListSortActivity
	}
	cols := []ReaderColumn{
		{Key: ListSortSubject, Label: "Subject", Title: "Sort this page by subject"},
		{Key: ListSortFrom, Label: "From", Title: "Sort this page by author"},
		{Key: dateKey, Label: "Date"},
		{Key: ListSortLines, Label: "Lines", Title: "Sort this page by length"},
	}
	if threads {
		cols[2].Title = "Sort by latest activity"
		cols = append(cols, ReaderColumn{Key: ListSortReplies, Label: "Replies", Title: "Sort by replies"})
	} else {
		cols[2].Title = "Sort by date"
	}
	for i := range cols {
		cols[i].Href = ls.WithSort(cols[i].Key).Href()
		if ls.Sort == cols[i].Key {
			if ls.Order == ListOrderAsc {
				cols[i].AriaSort = "ascending"
			} else {
				cols[i].AriaSort = "descending"
			}
		}
	}
	list.Columns = cols
	list.ColSpan = len(cols)
	list.Views = []ReaderViewLink{
		{Label: "Threads", Icon: "diagram-2", Href: ls.WithView(ListViewThreads).Href(), Current: threads},
		{Label: "Flat", Icon: "list-ul", Href: ls.WithView(ListViewFlat).Href(), Current: !threads},
	}
	if threads {
		t := ls.WithOpen(0)
		t.ExpandAll = !ls.ExpandAll
		list.ExpandHref = t.Href()
		if ls.ExpandAll {
			list.ExpandLabel = "Collapse all"
		} else {
			list.ExpandLabel = "Expand all"
		}
		list.Label = "Threads of " + ls.Group
	} else {
		list.Label = "Articles of " + ls.Group
	}
	if ls.SortedWithinPage() {
		list.SortNote = "Sorted within this page"
	}
	if !hasIndex {
		if threads {
			list.Notice = "This group has no thread index (it was imported without threading). The flat view lists all articles by date."
		} else {
			list.Notice = "This group has no thread index, so its articles are listed by date."
		}
	}
	return list
}

// readerVisibleArticle returns the overview of num when it exists and the viewer may see it
// (admins see hidden articles), else nil.
func (s *WebServer) readerVisibleArticle(groupDB *database.GroupDB, num int64, showHidden bool) (*models.Overview, error) {
	if num <= 0 {
		return nil, nil
	}
	ovs, err := s.DB.GetOverviewsByArticleNums(groupDB, []int64{num})
	if err != nil {
		return nil, err
	}
	ov := ovs[num]
	if ov == nil || (ov.Hide > 0 && !showHidden) {
		return nil, nil
	}
	return ov, nil
}

// readerBlockNote says why a thread was not (fully) expanded.
type readerBlockNote struct {
	tooLarge bool // over the row budget left on the page: the thread view can show it
	tooLong  bool // over ListThreadRowBudget or the child list cut-off: only the flat thread view
	omitted  int  // rows the budget left out
}

// readerBlocks returns one block per entry, in entry order, and the notes of the blocks that
// were not fully expanded. A thread in wanted is expanded when its whole child list fits into
// budget(rows used so far) (nextThreadBudget on a page; every root counts as one row from the
// start), so trees are only built for the threads shown and never larger than the budget. cls
// may hold the child lists already read; missing ones are read in one query. Replies whose
// article row is gone are left out of the tree.
func (s *WebServer) readerBlocks(groupDB *database.GroupDB, entries []*database.ThreadRootEntry, wanted map[int64]bool,
	cls map[int64]*database.ThreadChildList, ls ListState, showHidden bool, budget func(used int) int) ([]ThreadBlock, map[int64]readerBlockNote, error) {

	notes := make(map[int64]readerBlockNote)
	var need []int64
	for _, e := range entries {
		if e == nil || e.Root == nil {
			continue
		}
		r := e.Root.ArticleNum
		if wanted[r] && e.Replies > 0 && (cls == nil || cls[r] == nil) {
			need = append(need, r)
		}
	}
	if len(need) > 0 {
		got, err := s.DB.GetThreadChildLists(groupDB, need, 0)
		if err != nil {
			return nil, nil, err
		}
		merged := make(map[int64]*database.ThreadChildList, len(got)+len(cls))
		for k, v := range cls {
			merged[k] = v
		}
		for k, v := range got {
			merged[k] = v
		}
		cls = merged
	}

	// Decide which threads to expand: whole child lists only, within the budget.
	used := len(entries)
	expand := make(map[int64][]int64)
	var nums []int64
	for _, e := range entries {
		if e == nil || e.Root == nil {
			continue
		}
		r := e.Root.ArticleNum
		if !wanted[r] || e.Replies <= 0 {
			continue
		}
		cl := cls[r]
		switch {
		case cl == nil:
			continue // no child list (any more): a single row
		case cl.TooLong || len(cl.Children) >= ListThreadRowBudget:
			notes[r] = readerBlockNote{tooLong: true}
			continue
		case len(cl.Children) > budget(used):
			notes[r] = readerBlockNote{tooLarge: true}
			continue
		}
		expand[r] = cl.Children
		nums = append(nums, cl.Children...)
		used += len(cl.Children)
	}

	var ovs map[int64]*models.Overview
	if len(nums) > 0 {
		var err error
		ovs, err = s.readerOverviews(groupDB, nums)
		if errors.Is(err, database.ErrTooManyArticleNums) {
			// Not reached with the budgets above; never a 500 for a large thread.
			for r := range expand {
				notes[r] = readerBlockNote{tooLong: true}
			}
			expand, ovs = nil, nil
		} else if err != nil {
			return nil, nil, err
		}
	}

	blocks := make([]ThreadBlock, 0, len(entries))
	for _, e := range entries {
		if e == nil || e.Root == nil {
			continue
		}
		r := e.Root.ArticleNum
		children, ok := expand[r]
		if !ok {
			n := notes[r]
			blocks = append(blocks, ThreadBlock{Root: r, Rows: []ThreadRow{collapsedThreadRow(e, ls, showHidden)}, TooLong: n.tooLong || n.tooLarge})
			continue
		}
		m := make(map[int64]*models.Overview, len(children)+1)
		m[r] = e.Root
		for _, n := range children {
			if ov := ovs[n]; ov != nil {
				m[n] = ov
			}
		}
		tree, err := database.BuildThreadTreeFromOverviews(r, m)
		if err != nil {
			return nil, nil, err
		}
		rows, omitted := flattenThread(tree, ls, showHidden, len(children)+1)
		if omitted > 0 {
			notes[r] = readerBlockNote{omitted: omitted}
		}
		blocks = append(blocks, ThreadBlock{Root: r, Rows: rows, Omitted: omitted})
	}
	return blocks, notes, nil
}

// readerOverviews returns the overviews of nums. When the batch read fails for another reason
// than ErrTooManyArticleNums (one row that does not scan fails a whole IN list), each number is
// read on its own with treeOverviewFiller, as the old tree page did: a broken row costs only its
// node, and a hidden one keeps its hide counter, so it stays hidden. The callers' budgets bound
// nums (at most ListThreadRowBudget).
func (s *WebServer) readerOverviews(groupDB *database.GroupDB, nums []int64) (map[int64]*models.Overview, error) {
	ovs, err := s.DB.GetOverviewsByArticleNums(groupDB, nums)
	if err == nil || errors.Is(err, database.ErrTooManyArticleNums) {
		return ovs, err
	}
	log.Printf("[WEB]: reader: overviews of %d articles in %s: %v (reading them one by one)", len(nums), groupDB.Newsgroup, err)
	fill := s.treeOverviewFiller(groupDB, true)
	out := make(map[int64]*models.Overview, len(nums))
	for _, n := range nums {
		if ov := fill(n); ov != nil {
			out[n] = ov
		}
	}
	return out, nil
}

// readerWrapBlocks turns sorted thread blocks into template blocks: aria positions, twisty
// links (list view only) and the notes of threads that were not fully expanded.
func readerWrapBlocks(blocks []ThreadBlock, notes map[int64]readerBlockNote, ls ListState, listView bool) []ReaderBlock {
	out := make([]ReaderBlock, 0, len(blocks))
	for i, b := range blocks {
		rb := ReaderBlock{Root: b.Root, Rows: readerWrapRows(b.Rows, true)}
		if len(rb.Rows) > 0 {
			root := &rb.Rows[0]
			if listView {
				root.PosInSet, root.SetSize = i+1, len(blocks)
				switch {
				case len(rb.Rows) > 1:
					c := ls
					c.Open, c.ExpandAll = 0, false
					root.TwistyHref, root.TwistyOpen = c.Href()+"#thread-"+strconv.FormatInt(b.Root, 10), true
				case root.HasChildren && b.TooLong:
					root.TwistyHref = ls.ThreadHref(b.Root)
				case root.HasChildren:
					c := ls.WithOpen(b.Root)
					c.ExpandAll = false
					root.TwistyHref = c.Href() + "#thread-" + strconv.FormatInt(b.Root, 10)
				}
			}
		}
		n := notes[b.Root]
		switch {
		case n.tooLong:
			rb.Note = "This thread is too large to show as a tree here. Read the whole thread page by page."
			rb.NoteHref = readerFlatThreadHref(ls.Group, b.Root)
		case n.tooLarge:
			rb.Note = "This thread is too large to expand on this page. Open it in the thread view."
			rb.NoteHref = ls.ThreadHref(b.Root)
		case n.omitted > 0:
			rb.Note = strconv.Itoa(n.omitted) + " more articles of this thread are not shown. Read the whole thread page by page."
			rb.NoteHref = readerFlatThreadHref(ls.Group, b.Root)
		}
		out = append(out, rb)
	}
	return out
}

// readerWrapRows adds the aria positions and display strings to rows in display order (depth
// first). Siblings are the shown rows with the same parent row.
func readerWrapRows(rows []ThreadRow, showReplies bool) []ReaderRow {
	out := make([]ReaderRow, len(rows))
	parentOf := make([]int, len(rows))
	children := make(map[int]int)
	last := make([]int, 0, 8) // last[d]: index of the latest row at depth d
	for i, r := range rows {
		d := max(r.Depth, 0)
		if d > len(last) {
			d = len(last) // a gap in the depths (not expected): attach to the deepest open row
		}
		last = append(last[:d], i)
		p := -1
		if d > 0 {
			p = last[d-1]
		}
		parentOf[i] = p
		children[p]++
		out[i] = ReaderRow{ThreadRow: r, Level: r.Depth + 1, PosInSet: children[p], ShowReplies: showReplies}
		if !r.Date.IsZero() {
			out[i].DateISO = r.Date.UTC().Format(time.RFC3339)
			out[i].DateText = r.Date.UTC().Format("2006-01-02 15:04")
		}
	}
	for i := range out {
		out[i].SetSize = children[parentOf[i]]
	}
	return out
}

// readerFlatThreadHref is the paged flat view of a whole thread.
func readerFlatThreadHref(group string, root int64) string {
	return "/groups/" + url.PathEscape(group) + "/thread/" + strconv.FormatInt(root, 10)
}

// navTreePathValid reports whether p is a hierarchy path the sidebar may ask for: the
// characters of a newsgroup name, no empty component.
func navTreePathValid(p string) bool {
	if p == "" || len(p) > navTreeMaxPath || strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".") || strings.Contains(p, "..") {
		return false
	}
	for _, r := range p {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".+-_&", r)) {
			return false
		}
	}
	return true
}

// navHierarchyHref links the hierarchy page of path (at most navTreeMaxHier segments deep).
func navHierarchyHref(path string) string {
	parts := strings.Split(path, ".")
	if len(parts) > navTreeMaxHier {
		parts = parts[:navTreeMaxHier]
	}
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return "/hierarchy/" + strings.Join(parts, "/")
}

// navTreeFragment serves /nav/tree?path=<hierarchy>: the sub-hierarchies and groups below one
// level of the sidebar tree, as a fragment for reader.js (active groups only, like the
// hierarchy pages).
func (s *WebServer) navTreeFragment(c *Context) {
	setReaderFragmentHeaders(c)
	path := c.Query("path")
	if !navTreePathValid(path) {
		c.String(http.StatusBadRequest, "Invalid path")
		return
	}
	subs, totalSubs, err := s.DB.GetHierarchySubLevels(path, 1, navTreeLimit)
	if err != nil {
		log.Printf("[WEB]: nav tree: sub-levels of %s: %v", path, err)
		c.String(http.StatusInternalServerError, "Database error")
		return
	}
	groups, totalGroups, err := s.DB.GetDirectGroupsAtLevel(path, "name", 1, navTreeLimit)
	if err != nil {
		log.Printf("[WEB]: nav tree: groups of %s: %v", path, err)
		c.String(http.StatusInternalServerError, "Database error")
		return
	}

	data := NavTreeData{ID: "pl-nav-" + path}
	names := make([]string, 0, len(subs))
	for name := range subs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		sub := path + "." + name
		if !navTreePathValid(sub) {
			continue
		}
		data.Items = append(data.Items, NavTreeItem{Label: name, Href: navHierarchyHref(sub), Path: sub, Title: sub, Icon: "folder", Count: subs[name]})
	}
	for _, g := range groups {
		if g == nil || g.Name == "" {
			continue
		}
		title := g.Name
		if g.Description != "" {
			title += " – " + g.Description
		}
		data.Items = append(data.Items, NavTreeItem{
			Label: strings.TrimPrefix(g.Name, path+"."),
			Href:  "/groups/" + url.PathEscape(g.Name),
			Title: title,
			Icon:  "chat-left-text",
		})
	}
	if totalSubs > len(subs) || totalGroups > len(groups) {
		data.MoreHref = navHierarchyHref(path)
	}
	if err := writeTemplateSet(c, http.StatusOK, "reader-navtree", nil, "nav_tree", data, "reader.html"); err != nil {
		log.Printf("[WEB]: nav tree: template: %v", err)
		c.String(http.StatusInternalServerError, "Template error")
	}
}
