package web

// View model of the Thunderbird-style thread list and the article body (plan web-redesign,
// "Thread list (no DB writes during GET)" and "Article pane"). Nothing here touches a
// database: the reader handlers load roots, child lists and overviews with the read-only
// queries of internal/database/thread_list.go and turn them into rows here.
//
// Every string in a ThreadRow or BodyLine is plain text: html/template escapes it when the
// page is rendered. No field is template.HTML.

import (
	"html"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// List views (?view=).
const (
	ListViewThreads = "threads"
	ListViewFlat    = "flat"
)

// List sorts (?sort=). Activity and replies sort a whole group's threads, date a whole group's
// flat list; subject, from and lines sort the rows of the current page only ("sorted within
// page"): the page itself is the one of the view's default order.
const (
	ListSortActivity = database.ThreadSortActivity
	ListSortReplies  = database.ThreadSortReplies
	ListSortDate     = "date"
	ListSortSubject  = "subject"
	ListSortFrom     = "from"
	ListSortLines    = "lines"
)

// List orders (?order=).
const (
	ListOrderAsc  = "asc"
	ListOrderDesc = "desc"
)

// Page sizes and row budgets of the list pane.
const (
	ListThreadsPerPage  = 50   // threads per page of the threads view
	ListFlatPerPage     = 100  // articles per page of the flat view
	ListPageRowBudget   = 1000 // rows of one page, all expanded threads together
	ListThreadRowBudget = 2000 // rows of one thread (the single thread view)
	// listMaxGuides caps the connector cells of a row: a deeper row keeps the guides of its
	// innermost levels (Depth still tells the real level), so a long reply chain costs
	// O(rows) memory and markup, not O(rows*depth).
	listMaxGuides = 24
)

// Subjects of rows that show no article data.
const (
	hiddenArticleSubject      = "[hidden article]"
	unavailableArticleSubject = "[article not available]"
)

// ListState is the state of the list pane, carried in the query string so every pane state
// has its own URL. Parse it with parseListState; build links with Href, ArticleHref and the
// With* copies, which keep the other parameters.
type ListState struct {
	Group     string // newsgroup name (raw; escaped only when a URL is built)
	View      string // ListViewThreads or ListViewFlat
	Sort      string // a ListSort* valid for View
	Order     string // ListOrderAsc or ListOrderDesc
	Page      int    // threads view: 1-based page, clamped to the thread offset cap; flat view: 1
	Cursor    int64  // flat view: article number of the last row of the previous page (0: start)
	CursorKey string // flat view: the cursor's date key (?cdate=, database.DateCursor.DateKey); set iff Cursor > 0
	Open      int64  // threads view: root of the expanded thread (0: none)
	ExpandAll bool   // threads view: ?expand=all, every thread of the page expanded
	Selected  int64  // highlighted article (from the article URL, never from the query)
	// Explicit: the article URL gave a list state, so its links keep one (at least ?view=)
	// even when it is the default: a bare article URL is a deep link with a list of its own.
	Explicit bool

	defaultView string // the group's default view: a parameter equal to it is left out of URLs
}

// listDefaultSort returns the default sort of a view.
func listDefaultSort(view string) string {
	if view == ListViewFlat {
		return ListSortDate
	}
	return ListSortActivity
}

// listDefaultOrder returns the default order of a sort: newest, largest and longest first,
// subject and author A-Z.
func listDefaultOrder(sortKey string) string {
	switch sortKey {
	case ListSortSubject, ListSortFrom:
		return ListOrderAsc
	}
	return ListOrderDesc
}

// listSortValid reports whether sortKey is a sort of view.
func listSortValid(view, sortKey string) bool {
	switch sortKey {
	case ListSortSubject, ListSortFrom, ListSortLines:
		return true
	case ListSortActivity, ListSortReplies:
		return view == ListViewThreads
	case ListSortDate:
		return view == ListViewFlat
	}
	return false
}

// listPageSorted reports whether sortKey only sorts within the page.
func listPageSorted(sortKey string) bool {
	switch sortKey {
	case ListSortSubject, ListSortFrom, ListSortLines:
		return true
	}
	return false
}

// listMaxPage is the last page number of the threads view (database.ThreadRootsMaxOffset).
func listMaxPage() int {
	return clampOffsetPage(int(^uint(0)>>1), ListThreadsPerPage, database.ThreadRootsMaxOffset)
}

// parsePositive returns the positive integer in s, or 0.
func parsePositive(s string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// parseListState reads the list state of group from q. defaultView (ListViewThreads when
// the group has a thread index, else ListViewFlat) applies when ?view= is missing or invalid.
// A cursor implies the flat view; it is kept only together with a valid date key (?cdate=,
// database.ParseDateCursor), so a cursor without one (old links, edited URLs) starts at the
// newest page. Every value is validated: an unknown sort or order falls back to the view's
// default, numbers that do not parse or are not positive count as unset, the page is clamped,
// and parameters that do not apply to the view are dropped.
func parseListState(group string, q url.Values, defaultView string) ListState {
	if defaultView != ListViewFlat {
		defaultView = ListViewThreads
	}
	ls := ListState{Group: group, defaultView: defaultView, View: defaultView, Page: 1}
	switch q.Get("view") {
	case ListViewThreads:
		ls.View = ListViewThreads
	case ListViewFlat:
		ls.View = ListViewFlat
	}
	if c := parsePositive(q.Get("cursor")); c > 0 {
		ls.View = ListViewFlat
		if cur, ok := database.ParseDateCursor(c, q.Get(readerCursorKeyParam)); ok {
			ls = ls.WithCursor(cur)
		}
	}
	ls.Sort = q.Get("sort")
	if !listSortValid(ls.View, ls.Sort) {
		ls.Sort = listDefaultSort(ls.View)
	}
	ls.Order = q.Get("order")
	if ls.Order != ListOrderAsc && ls.Order != ListOrderDesc {
		ls.Order = listDefaultOrder(ls.Sort)
	}
	if ls.View == ListViewThreads {
		if p := parsePositive(q.Get("page")); p > 1 {
			if p > int64(listMaxPage()) {
				p = int64(listMaxPage())
			}
			ls.Page = int(p)
		}
		ls.Open = parsePositive(q.Get("open"))
		ls.ExpandAll = q.Get("expand") == "all"
	}
	return ls
}

// Query returns the query parameters of ls that differ from the defaults, so the default
// state has a bare URL and parseListState(ls.Group, ls.Query(), default view) gives ls back
// (without Selected and Explicit); an Explicit default state is ?view=<view>.
func (ls ListState) Query() url.Values {
	q := url.Values{}
	if ls.View != ls.defaultViewOrThreads() {
		q.Set("view", ls.View)
	}
	if ls.Sort != listDefaultSort(ls.View) {
		q.Set("sort", ls.Sort)
	}
	if ls.Order != listDefaultOrder(ls.Sort) {
		q.Set("order", ls.Order)
	}
	if ls.View == ListViewThreads {
		if ls.Page > 1 {
			q.Set("page", strconv.Itoa(ls.Page))
		}
		if ls.Open > 0 {
			q.Set("open", strconv.FormatInt(ls.Open, 10))
		}
		if ls.ExpandAll {
			q.Set("expand", "all")
		}
	} else if ls.Cursor > 0 {
		q.Set("cursor", strconv.FormatInt(ls.Cursor, 10))
		q.Set(readerCursorKeyParam, ls.CursorKey)
	}
	if ls.Explicit && len(q) == 0 {
		// The default state, given explicitly: a bare article URL would be a deep link.
		q.Set("view", ls.View)
	}
	return q
}

func (ls ListState) defaultViewOrThreads() string {
	if ls.defaultView == ListViewFlat {
		return ListViewFlat
	}
	return ListViewThreads
}

// withQuery appends the encoded query of ls to path.
func (ls ListState) withQuery(path string) string {
	if q := ls.Query(); len(q) > 0 {
		return path + "?" + q.Encode()
	}
	return path
}

// groupPath returns "/groups/<group>" with the group name escaped as one path segment.
func (ls ListState) groupPath() string {
	return "/groups/" + url.PathEscape(ls.Group)
}

// Href returns the URL of the group page in this list state.
func (ls ListState) Href() string {
	return ls.withQuery(ls.groupPath())
}

// ArticleHref returns the URL of article n in this list state (the list pane keeps its state
// while the article pane shows n).
func (ls ListState) ArticleHref(n int64) string {
	return ls.withQuery(ls.groupPath() + "/articles/" + strconv.FormatInt(n, 10))
}

// ThreadHref returns the canonical URL of the thread view of root.
func (ls ListState) ThreadHref(root int64) string {
	return ls.groupPath() + "/threads/" + strconv.FormatInt(root, 10)
}

// Offset is the database offset of the threads view's page.
func (ls ListState) Offset() int {
	if ls.Page < 1 {
		return 0
	}
	return (ls.Page - 1) * ListThreadsPerPage
}

// SortedWithinPage reports whether the sort only orders the rows of the current page.
func (ls ListState) SortedWithinPage() bool {
	return listPageSorted(ls.Sort)
}

// GroupSort returns the whole-group order of the page: the sort itself for activity, replies
// and date, the view's default order for a sort within the page.
func (ls ListState) GroupSort() (sortKey string, desc bool) {
	if ls.SortedWithinPage() {
		s := listDefaultSort(ls.View)
		return s, listDefaultOrder(s) == ListOrderDesc
	}
	return ls.Sort, ls.Order == ListOrderDesc
}

// WithPage returns ls on page p (clamped; threads view only).
func (ls ListState) WithPage(p int) ListState {
	if p < 1 {
		p = 1
	}
	if p > listMaxPage() {
		p = listMaxPage()
	}
	ls.Page = p
	return ls
}

// WithCursor returns ls continuing after the keyset position cur (flat view): the cursor and
// its date key. A cursor with Num <= 0 (the zero DateCursor) starts at the newest page.
func (ls ListState) WithCursor(cur database.DateCursor) ListState {
	if cur.Num <= 0 {
		ls.Cursor, ls.CursorKey = 0, ""
		return ls
	}
	ls.Cursor, ls.CursorKey = cur.Num, cur.DateKey()
	return ls
}

// DateCursor returns the flat view's keyset position of ls: the zero DateCursor without a
// (valid) cursor.
func (ls ListState) DateCursor() database.DateCursor {
	if ls.Cursor <= 0 {
		return database.DateCursor{}
	}
	cur, ok := database.ParseDateCursor(ls.Cursor, ls.CursorKey)
	if !ok {
		return database.DateCursor{}
	}
	return cur
}

// WithOpen returns ls with thread root expanded (0 closes it).
func (ls ListState) WithOpen(root int64) ListState {
	if root < 0 {
		root = 0
	}
	ls.Open = root
	return ls
}

// WithSort returns the state a column header links to: the same sort toggles the order, a
// new sort starts with its default order. When the whole-group order changes, the list goes
// back to its first page and closes the open thread; a sort within the page keeps the page.
func (ls ListState) WithSort(sortKey string) ListState {
	if !listSortValid(ls.View, sortKey) {
		return ls
	}
	oldSort, oldDesc := ls.GroupSort()
	if sortKey == ls.Sort {
		if ls.Order == ListOrderAsc {
			ls.Order = ListOrderDesc
		} else {
			ls.Order = ListOrderAsc
		}
	} else {
		ls.Sort = sortKey
		ls.Order = listDefaultOrder(sortKey)
	}
	if newSort, newDesc := ls.GroupSort(); newSort != oldSort || newDesc != oldDesc {
		ls.Page, ls.Cursor, ls.CursorKey, ls.Open = 1, 0, "", 0
	}
	return ls
}

// WithView returns ls switched to view with its default sort on the first page.
func (ls ListState) WithView(view string) ListState {
	if view != ListViewFlat {
		view = ListViewThreads
	}
	ls.View = view
	ls.Sort = listDefaultSort(view)
	ls.Order = listDefaultOrder(ls.Sort)
	ls.Page, ls.Cursor, ls.CursorKey, ls.Open, ls.ExpandAll = 1, 0, "", 0, false
	return ls
}

// GuideKind is one connector cell left of a row's subject.
type GuideKind uint8

const (
	GuideBlank GuideKind = iota // no line: the ancestor at this level was the last child
	GuidePipe                   // vertical line: the ancestor at this level has later siblings
	GuideTee                    // ├ : this row, more siblings follow
	GuideElbow                  // └ : this row, the last sibling
)

// String returns the CSS class suffix of the guide (blank, pipe, tee, elbow).
func (g GuideKind) String() string {
	switch g {
	case GuidePipe:
		return "pipe"
	case GuideTee:
		return "tee"
	case GuideElbow:
		return "elbow"
	}
	return "blank"
}

// Glyph returns the box-drawing character of the guide (a space for blank).
func (g GuideKind) Glyph() string {
	switch g {
	case GuidePipe:
		return "│"
	case GuideTee:
		return "├"
	case GuideElbow:
		return "└"
	}
	return " "
}

// ThreadRow is one row of the list pane.
type ThreadRow struct {
	ArticleNum  int64
	Root        int64       // root of the row's thread (0 in the flat view)
	Depth       int         // 0 for the root (aria-level is Depth+1)
	Guides      []GuideKind // connector cells, at most listMaxGuides (the innermost levels)
	HasChildren bool
	Expanded    bool
	Hidden      bool // the article is hidden; for non-admins the row shows only the placeholder
	Selected    bool
	Subject     string    // decoded plain text; "[hidden article]" for a hidden row a non-admin sees
	From        string    // display name (models.DisplayFrom), never the address
	Date        time.Time // zero when unknown or hidden
	Lines       int
	Bytes       int
	Replies     int    // replies of the thread (root rows only)
	Spam        int    // spam counter
	Href        string // article URL in the list state; "" when the row must not link
}

// threadRow returns the row of article num with overview ov (nil: no row in the database).
// A hidden article seen by a non-admin (showHidden false) keeps only its number and
// structure: placeholder subject, no author, date, sizes, counters or link (the same rule
// treeForViewer applies to the /api/thread-tree JSON and GetThreadTreeHTMLFor to the HTML tree).
func threadRow(num, root int64, depth int, ov *models.Overview, ls ListState, showHidden bool) ThreadRow {
	row := ThreadRow{ArticleNum: num, Root: root, Depth: depth, Selected: ls.Selected > 0 && num == ls.Selected}
	switch {
	case ov == nil:
		row.Subject = unavailableArticleSubject
	case ov.Hide > 0 && !showHidden:
		row.Hidden = true
		row.Subject = hiddenArticleSubject
	default:
		row.Hidden = ov.Hide > 0
		row.Subject = ov.GetCleanSubject()
		row.From = models.DisplayFrom(ov.FromHeader)
		row.Date = ov.DateSent
		row.Lines = ov.Lines
		row.Bytes = ov.Bytes
		row.Spam = ov.Spam
		row.Href = ls.ArticleHref(num)
	}
	return row
}

// collapsedThreadRow returns the single row of a thread that is not expanded.
func collapsedThreadRow(e *database.ThreadRootEntry, ls ListState, showHidden bool) ThreadRow {
	if e == nil {
		return ThreadRow{}
	}
	var num int64
	if e.Root != nil {
		num = e.Root.ArticleNum
	}
	row := threadRow(num, num, 0, e.Root, ls, showHidden)
	row.HasChildren = e.Replies > 0
	row.Replies = e.Replies
	return row
}

// flatRows returns the rows of the flat view for ovs, in their order.
func flatRows(ovs []*models.Overview, ls ListState, showHidden bool) []ThreadRow {
	rows := make([]ThreadRow, 0, len(ovs))
	for _, ov := range ovs {
		if ov == nil {
			continue
		}
		rows = append(rows, threadRow(ov.ArticleNum, 0, 0, ov, ls, showHidden))
	}
	return rows
}

// nextThreadBudget returns the row budget of the next expanded thread on a page that already
// holds used rows: what is left of ListPageRowBudget, at most ListThreadRowBudget, 0 when the
// page is full.
func nextThreadBudget(used int) int {
	left := ListPageRowBudget - used
	if left <= 0 {
		return 0
	}
	return min(left, ListThreadRowBudget)
}

// flattenThread returns the rows of the expanded thread tree in display order (depth first,
// children in the tree's order: date, then number) with their connector guides, and how many
// nodes the budget left out. budget is the most rows returned: pass nextThreadBudget(used) on a
// page, ListThreadRowBudget for the single thread view. budget < 1 returns no rows and reports
// every node as omitted, so a full page stays full. showHidden is the viewer's right to see
// hidden articles (admins); see threadRow for the placeholder rule. The tree is only read.
func flattenThread(tree *database.ThreadTree, ls ListState, showHidden bool, budget int) ([]ThreadRow, int) {
	if tree == nil || tree.RootNode == nil {
		return nil, 0
	}
	total := max(tree.TotalNodes, len(tree.NodeMap), 1)
	if budget < 1 {
		return nil, total
	}

	type frame struct {
		node  *database.TreeNode
		depth int
		last  bool
		anc   []bool // per ancestor level (innermost last, at most listMaxGuides-1): later siblings follow
	}
	rows := make([]ThreadRow, 0, min(budget, max(total, 1)))
	visited := make(map[*database.TreeNode]bool, min(budget, max(total, 1)))
	stack := []frame{{node: tree.RootNode, last: true}}
	for len(stack) > 0 && len(rows) < budget {
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if f.node == nil || visited[f.node] {
			continue
		}
		visited[f.node] = true

		row := threadRow(f.node.ArticleNum, tree.ThreadRoot, f.depth, f.node.Overview, ls, showHidden)
		row.HasChildren = len(f.node.Children) > 0
		row.Expanded = row.HasChildren
		if f.depth == 0 {
			row.Replies = max(total-1, 0)
		} else {
			row.Guides = make([]GuideKind, 0, len(f.anc)+1)
			for _, cont := range f.anc {
				if cont {
					row.Guides = append(row.Guides, GuidePipe)
				} else {
					row.Guides = append(row.Guides, GuideBlank)
				}
			}
			if f.last {
				row.Guides = append(row.Guides, GuideElbow)
			} else {
				row.Guides = append(row.Guides, GuideTee)
			}
		}
		rows = append(rows, row)

		// Ancestor flags of the children: this row's own flag joins the chain below the root.
		var childAnc []bool
		if f.depth > 0 {
			childAnc = append(make([]bool, 0, len(f.anc)+1), f.anc...)
			childAnc = append(childAnc, !f.last)
			if len(childAnc) > listMaxGuides-1 {
				childAnc = childAnc[len(childAnc)-(listMaxGuides-1):]
			}
		}
		for i := len(f.node.Children) - 1; i >= 0; i-- {
			stack = append(stack, frame{node: f.node.Children[i], depth: f.depth + 1, last: i == len(f.node.Children)-1, anc: childAnc})
		}
	}
	omitted := total - len(rows)
	if omitted < 0 {
		omitted = 0
	}
	return rows, omitted
}

// ThreadBlock is one thread of the threads view: its rows (the root alone when collapsed)
// render as one <tbody id="thread-R">.
type ThreadBlock struct {
	Root    int64
	Rows    []ThreadRow
	Omitted int  // nodes the row budget left out ("open thread view" for the rest)
	TooLong bool // the child list was over the cut-off and not loaded
}

// subjectSortKey is the subject without reply prefixes, case-folded.
func subjectSortKey(s string) string {
	s = strings.TrimSpace(s)
	for {
		l := strings.ToLower(s)
		switch {
		case strings.HasPrefix(l, "re:"):
			s = strings.TrimSpace(s[3:])
		case strings.HasPrefix(l, "aw:"):
			s = strings.TrimSpace(s[3:])
		default:
			return strings.ToLower(s)
		}
	}
}

// rowLess compares two rows for a sort within the page; ties keep article number order.
func rowLess(a, b *ThreadRow, sortKey string, desc bool) bool {
	var c int
	switch sortKey {
	case ListSortSubject:
		c = strings.Compare(subjectSortKey(a.Subject), subjectSortKey(b.Subject))
	case ListSortFrom:
		c = strings.Compare(strings.ToLower(a.From), strings.ToLower(b.From))
	case ListSortLines:
		c = a.Lines - b.Lines
	}
	if c == 0 {
		return a.ArticleNum < b.ArticleNum
	}
	if desc {
		return c > 0
	}
	return c < 0
}

// sortRowsWithinPage sorts the rows of a flat page by subject, from or lines (other sorts
// leave rows unchanged). Rows are compared by their shown values, so a hidden placeholder
// sorts by its placeholder text and reveals nothing about the hidden article.
func sortRowsWithinPage(rows []ThreadRow, sortKey string, desc bool) {
	if !listPageSorted(sortKey) {
		return
	}
	sort.SliceStable(rows, func(i, j int) bool { return rowLess(&rows[i], &rows[j], sortKey, desc) })
}

// sortBlocksWithinPage sorts the threads of a page by their root rows (subject, from or
// lines); the rows of each thread keep their tree order. A block without rows sorts last.
func sortBlocksWithinPage(blocks []ThreadBlock, sortKey string, desc bool) {
	if !listPageSorted(sortKey) {
		return
	}
	sort.SliceStable(blocks, func(i, j int) bool {
		a, b := blocks[i].Rows, blocks[j].Rows
		if len(a) == 0 || len(b) == 0 {
			return len(a) > 0 && len(b) == 0
		}
		return rowLess(&a[0], &b[0], sortKey, desc)
	})
}

// Quote depth cap of the article body (classes q1..q4).
const maxQuoteDepth = 4

// BodyLine is one line of an article body for <pre class="pl-body">.
type BodyLine struct {
	Depth int    // quote depth 0..maxQuoteDepth (leading ">" markers, capped)
	IsSig bool   // in the signature (after the last "-- " line, the separator included)
	Text  string // plain text of the line; html/template escapes it
}

// articleBodyLines splits the article body for display. The body is the decoded and
// HTML-escaped PrintSanitized("bodytext") text (the sanitized cache serves it); quote markers
// are counted on the escaped text ("&gt;", optionally separated by spaces), and each line is
// unescaped back to plain text, which html/template escapes again when rendered: no line is
// ever trusted as HTML. Lines end at "\n" (a trailing "\r" is dropped, one trailing empty line
// is not a line).
func articleBodyLines(article *models.Article, group string) []BodyLine {
	if article == nil {
		return nil
	}
	body := string(article.PrintSanitized("bodytext", group))
	if body == "" {
		return nil
	}
	parts := strings.Split(body, "\n")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	sig := -1
	for i, p := range parts {
		parts[i] = strings.TrimSuffix(p, "\r")
		if parts[i] == "-- " {
			sig = i
		}
	}
	lines := make([]BodyLine, len(parts))
	for i, p := range parts {
		line := BodyLine{IsSig: sig >= 0 && i >= sig, Text: html.UnescapeString(p)}
		if !line.IsSig {
			line.Depth = quoteDepth(p)
		}
		lines[i] = line
	}
	return lines
}

// quoteDepth counts the leading "&gt;" markers of an escaped line (spaces between markers
// allowed), capped at maxQuoteDepth.
func quoteDepth(escaped string) int {
	const marker = "&gt;"
	d := 0
	s := escaped
	for strings.HasPrefix(s, marker) {
		d++
		if d == maxQuoteDepth {
			break
		}
		s = strings.TrimLeft(s[len(marker):], " ")
	}
	return d
}
