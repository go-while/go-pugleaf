package web

// Tests for threadview.go (plan web-redesign, slice threadlist-core). Pure unit tests: the
// trees are built in memory with database.BuildThreadTreeFromOverviews. Identifiers use the
// tv/TestThreadView prefixes.

import (
	"fmt"
	"html/template"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

const tvGroup = `a"b<c`

var tvSeq atomic.Int64

// tvArt is one article of an in-memory thread; parent 0 is a reply to nothing (the root).
type tvArt struct {
	num    int64
	parent int64
	hide   int
}

func tvMID(num int64) string { return fmt.Sprintf("<tv%d@test>", num) }

// tvTree builds the thread of arts[0] from overviews; the dates ascend with the article
// number, so children come in number order.
func tvTree(t *testing.T, arts []tvArt) *database.ThreadTree {
	t.Helper()
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	byNum := map[int64]tvArt{}
	for _, a := range arts {
		byNum[a.num] = a
	}
	ov := make(map[int64]*models.Overview, len(arts))
	for _, a := range arts {
		var refs []string
		for p := a.parent; p != 0; p = byNum[p].parent {
			refs = append([]string{tvMID(p)}, refs...)
		}
		ov[a.num] = &models.Overview{ArticleNum: a.num, MessageID: tvMID(a.num), References: strings.Join(refs, " "),
			Subject: fmt.Sprintf("subject %d", a.num), FromHeader: fmt.Sprintf("Author %d <a%d@example.invalid>", a.num, a.num),
			DateSent: base.Add(time.Duration(a.num) * time.Minute), Lines: int(a.num), Bytes: int(a.num) * 100, Hide: a.hide, Spam: a.hide}
	}
	tree, err := database.BuildThreadTreeFromOverviews(arts[0].num, ov)
	if err != nil {
		t.Fatalf("BuildThreadTreeFromOverviews: %v", err)
	}
	return tree
}

func tvGlyphs(gs []GuideKind) string {
	var b strings.Builder
	for _, g := range gs {
		b.WriteString(g.Glyph())
	}
	return b.String()
}

func tvNums(rows []ThreadRow) []int64 {
	out := make([]int64, len(rows))
	for i, r := range rows {
		out[i] = r.ArticleNum
	}
	return out
}

func tvState(t *testing.T, raw string, defaultView string) ListState {
	t.Helper()
	q, err := url.ParseQuery(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parseListState(tvGroup, q, defaultView)
}

// The tree of TestThreadViewGuides:
//
//	1
//	├ 2
//	│ ├ 4
//	│ └ 5
//	│   └ 7
//	└ 3
//	  └ 6
var tvGuideArts = []tvArt{{1, 0, 0}, {2, 1, 0}, {3, 1, 0}, {4, 2, 0}, {5, 2, 0}, {6, 3, 0}, {7, 5, 0}}

func TestThreadViewGuides(t *testing.T) {
	ls := tvState(t, "", ListViewThreads)
	ls.Selected = 5
	rows, omitted := flattenThread(tvTree(t, tvGuideArts), ls, false, ListThreadRowBudget)
	if omitted != 0 {
		t.Errorf("omitted %d, want 0", omitted)
	}
	if got, want := tvNums(rows), []int64{1, 2, 4, 5, 7, 3, 6}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	want := map[int64]struct {
		depth    int
		glyphs   string
		classes  string
		children bool
	}{
		1: {0, "", "", true},
		2: {1, "├", "tee", true},
		4: {2, "│├", "pipe tee", false},
		5: {2, "│└", "pipe elbow", true},
		7: {3, "│ └", "pipe blank elbow", false},
		3: {1, "└", "elbow", true},
		6: {2, " └", "blank elbow", false},
	}
	for _, r := range rows {
		w := want[r.ArticleNum]
		var classes []string
		for _, g := range r.Guides {
			classes = append(classes, g.String())
		}
		if r.Depth != w.depth || tvGlyphs(r.Guides) != w.glyphs || strings.Join(classes, " ") != w.classes ||
			r.HasChildren != w.children || r.Expanded != w.children || r.Root != 1 {
			t.Errorf("row %d: depth %d glyphs %q classes %v children %v expanded %v root %d, want %+v",
				r.ArticleNum, r.Depth, tvGlyphs(r.Guides), classes, r.HasChildren, r.Expanded, r.Root, w)
		}
		if r.Selected != (r.ArticleNum == 5) {
			t.Errorf("row %d: Selected %v", r.ArticleNum, r.Selected)
		}
		if wantHref := "/groups/a%22b%3Cc/articles/" + fmt.Sprint(r.ArticleNum); r.Href != wantHref {
			t.Errorf("row %d: Href %q, want %q", r.ArticleNum, r.Href, wantHref)
		}
		if r.Subject != fmt.Sprintf("subject %d", r.ArticleNum) || r.From != fmt.Sprintf("Author %d", r.ArticleNum) {
			t.Errorf("row %d: subject %q from %q", r.ArticleNum, r.Subject, r.From)
		}
	}
	if rows[0].Replies != 6 {
		t.Errorf("root Replies %d, want 6", rows[0].Replies)
	}
	if flattened, n := flattenThread(nil, ls, false, 0); flattened != nil || n != 0 {
		t.Errorf("nil tree: %v %d", flattened, n)
	}
}

func TestThreadViewHiddenPlaceholder(t *testing.T) {
	arts := append([]tvArt(nil), tvGuideArts...)
	arts[4].hide = 1 // article 5, the parent of 7
	tree := tvTree(t, arts)
	ls := tvState(t, "", ListViewThreads)

	rows, _ := flattenThread(tree, ls, false, ListThreadRowBudget)
	var hidden *ThreadRow
	for i := range rows {
		if rows[i].ArticleNum == 5 {
			hidden = &rows[i]
		}
	}
	want := ThreadRow{ArticleNum: 5, Root: 1, Depth: 2, Guides: []GuideKind{GuidePipe, GuideElbow}, HasChildren: true, Expanded: true,
		Hidden: true, Subject: hiddenArticleSubject}
	if hidden == nil || !reflect.DeepEqual(*hidden, want) {
		t.Fatalf("hidden row for a non-admin = %+v, want %+v", hidden, want)
	}
	if got := tvNums(rows); !reflect.DeepEqual(got, []int64{1, 2, 4, 5, 7, 3, 6}) {
		t.Errorf("order %v: the children of a hidden article stay in the tree", got)
	}
	if rows[4].ArticleNum != 7 || rows[4].Hidden || rows[4].Href == "" {
		t.Errorf("child of the hidden article: %+v", rows[4])
	}

	admin, _ := flattenThread(tree, ls, true, ListThreadRowBudget)
	if r := admin[3]; r.ArticleNum != 5 || !r.Hidden || r.Subject != "subject 5" || r.From != "Author 5" || r.Href == "" || r.Spam != 1 {
		t.Errorf("hidden row for an admin = %+v", r)
	}

	// A hidden root of a collapsed thread.
	e := &database.ThreadRootEntry{Root: &models.Overview{ArticleNum: 9, Subject: "secret", FromHeader: "Secret <s@example.invalid>",
		DateSent: time.Now(), Lines: 5, Bytes: 500, Hide: 1}, Replies: 2}
	r := collapsedThreadRow(e, ls, false)
	if wantRoot := (ThreadRow{ArticleNum: 9, Root: 9, HasChildren: true, Hidden: true, Subject: hiddenArticleSubject, Replies: 2}); !reflect.DeepEqual(r, wantRoot) {
		t.Errorf("collapsed hidden root = %+v, want %+v", r, wantRoot)
	}
	if strings.Contains(strings.ToLower(fmt.Sprintf("%+v", r)), "secret") {
		t.Errorf("collapsed hidden root leaks article data: %+v", r)
	}
	if r := collapsedThreadRow(e, ls, true); r.Subject != "secret" || r.Expanded || !r.HasChildren || r.Href == "" {
		t.Errorf("collapsed hidden root for an admin = %+v", r)
	}

	// A node without an overview (not in the database) shows no link.
	unavailable := threadRow(11, 1, 1, nil, ls, true)
	if unavailable.Subject != unavailableArticleSubject || unavailable.Href != "" {
		t.Errorf("row without overview = %+v", unavailable)
	}
}

func TestThreadViewBudget(t *testing.T) {
	ls := tvState(t, "", ListViewThreads)

	wide := []tvArt{{1, 0, 0}}
	for n := int64(2); n <= 31; n++ {
		wide = append(wide, tvArt{n, 1, 0})
	}
	tree := tvTree(t, wide)
	rows, omitted := flattenThread(tree, ls, false, 10)
	if len(rows) != 10 || omitted != 21 {
		t.Errorf("budget 10: %d rows, %d omitted, want 10 and 21", len(rows), omitted)
	}
	if rows, omitted = flattenThread(tree, ls, false, ListThreadRowBudget); len(rows) != 31 || omitted != 0 {
		t.Errorf("thread budget: %d rows, %d omitted", len(rows), omitted)
	}
	// A full page: the next thread gets budget 0 and adds no rows, whatever its size.
	for _, used := range []int{ListPageRowBudget, ListPageRowBudget + 1, ListPageRowBudget * 3} {
		budget := nextThreadBudget(used)
		if rows, omitted = flattenThread(tree, ls, false, budget); len(rows) != 0 || omitted != 31 {
			t.Errorf("page full (used %d, budget %d): %d rows, %d omitted, want 0 and 31", used, budget, len(rows), omitted)
		}
	}
	if rows, omitted = flattenThread(tree, ls, false, -1); len(rows) != 0 || omitted != 31 {
		t.Errorf("budget -1: %d rows, %d omitted, want 0 and 31", len(rows), omitted)
	}
	// The page bound holds over many large threads: 50 threads of 31 rows give 1000 rows.
	used := 0
	for i := 0; i < 50; i++ {
		r, _ := flattenThread(tree, ls, false, nextThreadBudget(used))
		used += len(r)
	}
	if used != ListPageRowBudget {
		t.Errorf("50 threads of 31 rows: %d rows on the page, want %d", used, ListPageRowBudget)
	}

	// A reply chain deeper than listMaxGuides keeps the innermost guides only.
	deep := []tvArt{{1, 0, 0}}
	for n := int64(2); n <= 100; n++ {
		deep = append(deep, tvArt{n, n - 1, 0})
	}
	rows, _ = flattenThread(tvTree(t, deep), ls, false, ListThreadRowBudget)
	last := rows[len(rows)-1]
	if len(rows) != 100 || last.Depth != 99 || len(last.Guides) != listMaxGuides || last.Guides[listMaxGuides-1] != GuideElbow {
		t.Fatalf("deep chain: %d rows, last depth %d, %d guides", len(rows), last.Depth, len(last.Guides))
	}
	for _, r := range rows {
		if len(r.Guides) > listMaxGuides {
			t.Fatalf("row %d: %d guides, cap %d", r.ArticleNum, len(r.Guides), listMaxGuides)
		}
	}

	for _, tc := range []struct{ used, want int }{{0, ListPageRowBudget}, {900, 100}, {ListPageRowBudget, 0}, {ListPageRowBudget + 5, 0}} {
		if got := nextThreadBudget(tc.used); got != tc.want {
			t.Errorf("nextThreadBudget(%d) = %d, want %d", tc.used, got, tc.want)
		}
	}
}

func TestThreadViewHrefRoundTrip(t *testing.T) {
	for _, dv := range []string{ListViewThreads, ListViewFlat} {
		for _, raw := range []string{
			"",
			"view=threads",
			"view=flat",
			"sort=replies&order=asc&page=3&open=42&expand=all",
			"sort=activity&order=asc",
			"sort=subject&page=2",
			"sort=lines&order=asc&page=1001",
			"view=flat&sort=from&order=desc",
			"cursor=99&cdate=2026-10-02+11%3A12%3A13&sort=subject&order=desc",
			"view=flat&sort=date&order=asc&cursor=7&cdate=null",
		} {
			ls := tvState(t, raw, dv)
			ls.Selected = 5 // never in a URL
			for _, href := range []string{ls.Href(), ls.ArticleHref(5)} {
				if strings.ContainsAny(href, "\"<> ") {
					t.Errorf("%s/%q: href %q has unescaped characters", dv, raw, href)
				}
				u, err := url.Parse(href)
				if err != nil {
					t.Fatalf("%s/%q: parse %q: %v", dv, raw, href, err)
				}
				segs := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
				if len(segs) < 2 || segs[0] != "groups" {
					t.Fatalf("%s/%q: path %q", dv, raw, u.EscapedPath())
				}
				group, err := url.PathUnescape(segs[1])
				if err != nil || group != tvGroup {
					t.Errorf("%s/%q: group %q (%v), want %q", dv, raw, group, err, tvGroup)
				}
				back := parseListState(group, u.Query(), dv)
				back.Selected = ls.Selected
				if !reflect.DeepEqual(back, ls) {
					t.Errorf("%s/%q: %q parses to %+v, want %+v", dv, raw, href, back, ls)
				}
			}
		}
	}

	if got := tvState(t, "", ListViewThreads).Href(); got != "/groups/a%22b%3Cc" {
		t.Errorf("default state Href %q", got)
	}
	if got := tvState(t, "view=threads&sort=activity&order=desc&page=1", ListViewThreads).Href(); got != "/groups/a%22b%3Cc" {
		t.Errorf("explicit defaults Href %q, want the bare group URL", got)
	}
	if got := tvState(t, "", ListViewFlat).ThreadHref(42); got != "/groups/a%22b%3Cc/threads/42" {
		t.Errorf("ThreadHref %q", got)
	}
}

func TestThreadViewParseClamp(t *testing.T) {
	maxPage := database.ThreadRootsMaxOffset/ListThreadsPerPage + 1
	for _, tc := range []struct {
		raw  string
		dv   string
		want ListState
	}{
		{"page=-1&sort=bogus&order=up&view=nope", ListViewThreads,
			ListState{View: ListViewThreads, Sort: ListSortActivity, Order: ListOrderDesc, Page: 1}},
		{"page=abc&open=-4", ListViewThreads, ListState{View: ListViewThreads, Sort: ListSortActivity, Order: ListOrderDesc, Page: 1}},
		{"page=99999999999999999999999", ListViewThreads, ListState{View: ListViewThreads, Sort: ListSortActivity, Order: ListOrderDesc, Page: 1}},
		{"page=99999999", ListViewThreads, ListState{View: ListViewThreads, Sort: ListSortActivity, Order: ListOrderDesc, Page: maxPage}},
		{"cursor=12&cdate=2026-10-02+11%3A12%3A13&page=4&open=3&expand=all&sort=replies", ListViewThreads,
			ListState{View: ListViewFlat, Sort: ListSortDate, Order: ListOrderDesc, Page: 1, Cursor: 12, CursorKey: "2026-10-02 11:12:13"}},
		// A cursor without a valid date key (an old link, an edited URL) still means the flat
		// view, but no cursor: the list starts at the newest page.
		{"cursor=12", ListViewThreads, ListState{View: ListViewFlat, Sort: ListSortDate, Order: ListOrderDesc, Page: 1}},
		{"cursor=12&cdate=2026-13-02+11%3A12%3A13", ListViewThreads, ListState{View: ListViewFlat, Sort: ListSortDate, Order: ListOrderDesc, Page: 1}},
		{"cursor=12&cdate=NULL", ListViewFlat, ListState{View: ListViewFlat, Sort: ListSortDate, Order: ListOrderDesc, Page: 1}},
		{"cdate=null", ListViewFlat, ListState{View: ListViewFlat, Sort: ListSortDate, Order: ListOrderDesc, Page: 1}},
		{"cursor=12&cdate=null", ListViewFlat, ListState{View: ListViewFlat, Sort: ListSortDate, Order: ListOrderDesc, Page: 1, Cursor: 12, CursorKey: "null"}},
		{"sort=date", ListViewThreads, ListState{View: ListViewThreads, Sort: ListSortActivity, Order: ListOrderDesc, Page: 1}},
		{"sort=subject", ListViewFlat, ListState{View: ListViewFlat, Sort: ListSortSubject, Order: ListOrderAsc, Page: 1}},
		{"view=threads&sort=from", ListViewFlat, ListState{View: ListViewThreads, Sort: ListSortFrom, Order: ListOrderAsc, Page: 1}},
		{"", "garbage", ListState{View: ListViewThreads, Sort: ListSortActivity, Order: ListOrderDesc, Page: 1}},
	} {
		got := tvState(t, tc.raw, tc.dv)
		tc.want.Group = tvGroup
		tc.want.defaultView = got.defaultView
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q (default %s): %+v, want %+v", tc.raw, tc.dv, got, tc.want)
		}
	}
	if p := tvState(t, "", ListViewThreads).WithPage(1 << 30).Page; p != maxPage {
		t.Errorf("WithPage clamp: %d, want %d", p, maxPage)
	}
	if o := tvState(t, "page=3", ListViewThreads).Offset(); o != 2*ListThreadsPerPage {
		t.Errorf("Offset of page 3: %d", o)
	}
}

func TestThreadViewWithSort(t *testing.T) {
	page3 := tvState(t, "page=3&open=8", ListViewThreads)

	s := page3.WithSort(ListSortActivity) // same sort: toggle, new group order
	if s.Sort != ListSortActivity || s.Order != ListOrderAsc || s.Page != 1 || s.Open != 0 {
		t.Errorf("toggle activity: %+v", s)
	}
	s = page3.WithSort(ListSortSubject) // within the page of the default order: keep the page
	if s.Sort != ListSortSubject || s.Order != ListOrderAsc || s.Page != 3 || s.Open != 8 || !s.SortedWithinPage() {
		t.Errorf("subject from page 3: %+v", s)
	}
	if gs, desc := s.GroupSort(); gs != ListSortActivity || !desc {
		t.Errorf("GroupSort of subject: %s %v, want activity desc", gs, desc)
	}
	s = s.WithSort(ListSortSubject)
	if s.Order != ListOrderDesc || s.Page != 3 {
		t.Errorf("toggle subject: %+v", s)
	}
	s = tvState(t, "sort=replies&page=3", ListViewThreads).WithSort(ListSortLines) // group order changes back to activity
	if s.Sort != ListSortLines || s.Order != ListOrderDesc || s.Page != 1 {
		t.Errorf("lines from replies page 3: %+v", s)
	}
	if s := page3.WithSort(ListSortDate); !reflect.DeepEqual(s, page3) {
		t.Errorf("a sort the view does not have changes nothing: %+v", s)
	}
	f := tvState(t, "cursor=40&cdate=null", ListViewThreads)
	if f.Cursor != 40 || f.CursorKey != "null" {
		t.Fatalf("flat view with a cursor: %+v", f)
	}
	f = f.WithSort(ListSortDate)
	if f.Order != ListOrderAsc || f.Cursor != 0 || f.CursorKey != "" {
		t.Errorf("toggle date in the flat view: %+v", f)
	}
	v := page3.WithView(ListViewFlat)
	if v.View != ListViewFlat || v.Sort != ListSortDate || v.Page != 1 || v.Open != 0 || v.Href() != "/groups/a%22b%3Cc?view=flat" {
		t.Errorf("WithView(flat): %+v %q", v, v.Href())
	}
}

// TestThreadViewExplicitState: an Explicit list state keeps at least ?view= in its URLs when it
// is the default; a non-default state is unchanged; without Explicit the default is bare.
func TestThreadViewExplicitState(t *testing.T) {
	ls := tvState(t, "", ListViewThreads)
	if got := ls.ArticleHref(5); got != "/groups/a%22b%3Cc/articles/5" {
		t.Errorf("default ArticleHref = %q, want the bare URL", got)
	}
	ls.Explicit = true
	if got := ls.ArticleHref(5); got != "/groups/a%22b%3Cc/articles/5?view=threads" {
		t.Errorf("explicit default ArticleHref = %q, want ?view=threads", got)
	}
	if got := ls.WithSort(ListSortSubject).ArticleHref(5); got != "/groups/a%22b%3Cc/articles/5?sort=subject" {
		t.Errorf("explicit non-default ArticleHref = %q, want only ?sort=subject", got)
	}
	f := tvState(t, "", ListViewFlat)
	f.Explicit = true
	if got := f.Href(); got != "/groups/a%22b%3Cc?view=flat" {
		t.Errorf("explicit flat default Href = %q, want ?view=flat", got)
	}
}

func TestThreadViewSortWithinPage(t *testing.T) {
	ls := tvState(t, "", ListViewFlat)
	ovs := []*models.Overview{
		{ArticleNum: 1, Subject: "Re: beta", FromHeader: "Zed <z@example.invalid>", Lines: 10},
		{ArticleNum: 2, Subject: "alpha", FromHeader: "adam <a@example.invalid>", Lines: 30},
		{ArticleNum: 3, Subject: "Gamma", FromHeader: "Mia <m@example.invalid>", Lines: 20},
		{ArticleNum: 4, Subject: "RE: Re: alpha", FromHeader: "Bob <b@example.invalid>", Lines: 20},
		{ArticleNum: 5, Subject: "zzz secret", FromHeader: "Aaron <x@example.invalid>", Lines: 99, Hide: 1},
	}
	for _, tc := range []struct {
		sort string
		desc bool
		want []int64
	}{
		{ListSortSubject, false, []int64{5, 2, 4, 1, 3}}, // "[hidden article]" sorts by its placeholder
		{ListSortSubject, true, []int64{3, 1, 2, 4, 5}},
		{ListSortFrom, false, []int64{5, 2, 4, 3, 1}}, // the placeholder has no author
		{ListSortLines, true, []int64{2, 3, 4, 1, 5}}, // ties by number; the placeholder has no lines
		{ListSortDate, true, []int64{1, 2, 3, 4, 5}},  // not a page sort: unchanged
	} {
		rows := flatRows(ovs, ls, false)
		sortRowsWithinPage(rows, tc.sort, tc.desc)
		if got := tvNums(rows); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s desc=%v: %v, want %v", tc.sort, tc.desc, got, tc.want)
		}
	}

	tree := tvTree(t, tvGuideArts) // root subject "subject 1"
	treeRows, _ := flattenThread(tree, ls, false, ListThreadRowBudget)
	blocks := []ThreadBlock{
		{Root: 1, Rows: treeRows},
		{Root: 20},
		{Root: 30, Rows: flatRows([]*models.Overview{{ArticleNum: 30, Subject: "aaa"}}, ls, false)},
	}
	sortBlocksWithinPage(blocks, ListSortSubject, false)
	if blocks[0].Root != 30 || blocks[1].Root != 1 || blocks[2].Root != 20 {
		t.Fatalf("block order %d %d %d, want 30 1 20", blocks[0].Root, blocks[1].Root, blocks[2].Root)
	}
	if got := tvNums(blocks[1].Rows); !reflect.DeepEqual(got, []int64{1, 2, 4, 5, 7, 3, 6}) {
		t.Errorf("rows inside a block were reordered: %v", got)
	}
}

func TestThreadViewArticleBodyLines(t *testing.T) {
	a := &models.Article{
		MessageID: fmt.Sprintf("<tv-body-%d@test>", tvSeq.Add(1)),
		BodyText: "Hello <b>&amp; \"q\"\r\n" +
			"> quoted <script>alert(1)</script>\n" +
			"> > deeper\n" +
			">>>>> five\n" +
			"&gt; literal\n" +
			"-- not a separator\n" +
			"-- \n" +
			"> sig <i>\n",
	}
	got := articleBodyLines(a, "tv.body")
	want := []BodyLine{
		{0, false, "Hello <b>&amp; \"q\""},
		{1, false, "> quoted <script>alert(1)</script>"},
		{2, false, "> > deeper"},
		{4, false, ">>>>> five"},
		{0, false, "&gt; literal"},
		{0, false, "-- not a separator"},
		{0, true, "-- "},
		{0, true, "> sig <i>"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lines:\n got %+v\nwant %+v", got, want)
	}

	// Rendered through html/template, every line is escaped exactly once.
	tmpl := template.Must(template.New("b").Parse(`{{range .}}<span class="q{{.Depth}}">{{.Text}}</span>{{end}}`))
	var b strings.Builder
	if err := tmpl.Execute(&b, got); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, bad := range []string{"<script>", "<b>", "<i>", "&amp;amp;amp;"} {
		if strings.Contains(out, bad) {
			t.Errorf("rendered body contains %q: %s", bad, out)
		}
	}
	for _, good := range []string{"&lt;script&gt;alert(1)&lt;/script&gt;", "Hello &lt;b&gt;&amp;amp; &#34;q&#34;", "&amp;gt; literal", "&lt;i&gt;"} {
		if !strings.Contains(out, good) {
			t.Errorf("rendered body lacks %q: %s", good, out)
		}
	}

	if articleBodyLines(nil, "tv.body") != nil {
		t.Error("nil article: want nil")
	}
	empty := &models.Article{MessageID: fmt.Sprintf("<tv-body-%d@test>", tvSeq.Add(1))}
	if lines := articleBodyLines(empty, "tv.body"); lines != nil {
		t.Errorf("empty body: %+v", lines)
	}
}
