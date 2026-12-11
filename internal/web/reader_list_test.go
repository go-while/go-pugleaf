package web

// Tests for the reader-list slice of plan web-redesign: the list pane of /groups/{g} (threads
// and flat views, their defaults, -no-threading groups), the thread view
// /groups/{g}/threads/{root}, the legacy redirects, the pane fragments, the hidden-article
// rule, escaping, the row budgets, the flat view's keyset cursor, the pager at the end, the
// no-JS twisty links and that no GET writes to the group database. Identifiers use the
// rl/TestReaderList prefixes.

import (
	"bytes"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
)

// rlArt is one article of an rlGroup.
type rlArt struct {
	num      int64
	parent   int64  // 0: a thread root
	subject  string // default "rl subject <num>"
	from     string // default "Poster <num> <p<num>@test.invalid>"
	minute   int    // date_sent = base + minute minutes (default: num)
	hide     int
	spam     int
	noThread bool // no threads/thread_cache rows for it (like a -no-threading import)
	nullDate bool // date_sent NULL (legacy rows)
}

// rlDateKey returns the flat view's cursor key (?cdate=) of article num of group: its stored
// date, or "null".
func rlDateKey(t *testing.T, group string, num int64) string {
	t.Helper()
	groupDB, err := w0DB(t).GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()
	var key string
	if err := database.RetryableQueryRowScan(groupDB.DB,
		"SELECT COALESCE(strftime('%Y-%m-%d %H:%M:%S', date_sent), 'null') FROM articles WHERE article_num = ?", []interface{}{num}, &key); err != nil {
		t.Fatalf("date of %d: %v", num, err)
	}
	return key
}

// rlCursor returns the query of a flat-view cursor at article num of group (as a Next link
// carries it).
func rlCursor(t *testing.T, group string, num int64) string {
	t.Helper()
	return fmt.Sprintf("cursor=%d&cdate=%s", num, url.QueryEscape(rlDateKey(t, group, num)))
}

// rlMID is the message-id of article num of group.
func rlMID(group string, num int64) string {
	return fmt.Sprintf("<rl-%d-%s@test.invalid>", num, group)
}

// rlGroup creates an active group w0Name(prefix) holding arts and returns its name. Each
// article references its ancestors. With threaded, every article that is not noThread gets
// its threads row and every root a thread_cache row (all its descendants as child list,
// last_activity = its newest article), as the threading code writes them.
func rlGroup(t *testing.T, prefix string, arts []rlArt, threaded bool) string {
	t.Helper()
	db := w0DB(t)
	group := w0Name(prefix)
	var maxNum int64
	for _, a := range arts {
		maxNum = max(maxNum, a.num)
	}
	if _, err := database.RetryableExec(db.GetMainDB(),
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (?, 'rl test group', ?, ?, 1, ?)",
		group, maxNum, len(arts), database.ExtractHierarchyFromGroupName(group)); err != nil {
		t.Fatalf("insert newsgroup: %v", err)
	}
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()

	base := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	byNum := make(map[int64]rlArt, len(arts))
	for _, a := range arts {
		byNum[a.num] = a
	}
	date := func(a rlArt) time.Time {
		m := a.minute
		if m == 0 {
			m = int(a.num)
		}
		return base.Add(time.Duration(m) * time.Minute)
	}
	chain := func(a rlArt) []int64 { // ancestors, root first
		var out []int64
		for p := a.parent; p != 0; p = byNum[p].parent {
			out = append([]int64{p}, out...)
		}
		return out
	}
	const dbDate = "2006-01-02 15:04:05"

	rlBatch := func(head, row string, n int, args func(i int) []any) {
		for start := 0; start < n; start += 100 {
			end := min(start+100, n)
			var q strings.Builder
			var all []any
			q.WriteString(head)
			for i := start; i < end; i++ {
				if i > start {
					q.WriteString(",")
				}
				q.WriteString(row)
				all = append(all, args(i)...)
			}
			if _, err := database.RetryableExec(groupDB.DB, q.String(), all...); err != nil {
				t.Fatalf("%s: %v", head, err)
			}
		}
	}

	rlBatch(`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string,
			"references", bytes, lines, reply_count, path, headers_json, body_text, downloaded, spam, hide) VALUES `,
		"(?, ?, ?, ?, ?, 'Thu, 15 Oct 2026 10:00:00 +0000', ?, 100, ?, 0, '.POSTED!not-for-mail', '', 'rl body', 1, ?, ?)",
		len(arts), func(i int) []any {
			a := arts[i]
			subject, from := a.subject, a.from
			if subject == "" {
				subject = fmt.Sprintf("rl subject %d", a.num)
			}
			if from == "" {
				from = fmt.Sprintf("Poster %d <p%d@test.invalid>", a.num, a.num)
			}
			var refs []string
			for _, p := range chain(a) {
				refs = append(refs, rlMID(group, p))
			}
			var sent any = date(a).Format(dbDate)
			if a.nullDate {
				sent = nil
			}
			return []any{a.num, rlMID(group, a.num), subject, from, sent, strings.Join(refs, " "), int(a.num%50) + 1, a.spam, a.hide}
		})
	if !threaded {
		return group
	}

	var threadArts []rlArt
	for _, a := range arts {
		if !a.noThread {
			threadArts = append(threadArts, a)
		}
	}
	rlBatch("INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES ",
		"(?, ?, ?, ?, ?)", len(threadArts), func(i int) []any {
			a := threadArts[i]
			c := chain(a)
			if len(c) == 0 {
				return []any{a.num, nil, a.num, 0, 0}
			}
			return []any{c[0], a.parent, a.num, len(c), i}
		})
	children := make(map[int64][]int64)
	last := make(map[int64]time.Time)
	for _, a := range threadArts {
		root := a.num
		if c := chain(a); len(c) > 0 {
			root = c[0]
			children[root] = append(children[root], a.num)
		}
		if d := date(a); d.After(last[root]) {
			last[root] = d
		}
	}
	for _, a := range threadArts {
		if a.parent != 0 {
			continue
		}
		kids := children[a.num]
		sort.Slice(kids, func(i, j int) bool { return kids[i] < kids[j] })
		strs := make([]string, len(kids))
		lastChild := a.num
		for i, k := range kids {
			strs[i] = fmt.Sprint(k)
			lastChild = max(lastChild, k)
		}
		if _, err := database.RetryableExec(groupDB.DB,
			"INSERT INTO thread_cache (thread_root, root_date, message_count, child_articles, last_child_number, last_activity) VALUES (?, ?, ?, ?, ?, ?)",
			a.num, date(a).Format(dbDate), len(kids)+1, strings.Join(strs, ","), lastChild, last[a.num].Format(dbDate)); err != nil {
			t.Fatalf("insert thread_cache %d: %v", a.num, err)
		}
	}
	return group
}

// rlGet serves path (GET) with cookies and returns status, body and headers.
func rlGet(t *testing.T, path string, cookies ...*http.Cookie) (int, string, http.Header) {
	t.Helper()
	rec := w0Do(t, w0Req{Path: path, Cookies: cookies})
	return rec.Code, rec.Body.String(), rec.Header()
}

// rlRows counts the article rows of a reader body.
func rlRows(body string) int {
	return strings.Count(body, `<tr id="article-`)
}

// rlHas reports whether body has the row of article n.
func rlHas(body string, n int64) bool {
	return strings.Contains(body, fmt.Sprintf(`<tr id="article-%d"`, n))
}

// TestReaderListViews: a group with a thread index defaults to the threads view, one without
// to the flat view with a note; ?view= switches, a cursor implies the flat view.
func TestReaderListViews(t *testing.T) {
	threaded := rlGroup(t, "rlviews", []rlArt{{num: 1}, {num: 2, parent: 1}, {num: 3}}, true)
	code, body, _ := rlGet(t, "/groups/"+threaded)
	if code != http.StatusOK || !strings.Contains(body, `role="treegrid"`) || !strings.Contains(body, `<tbody id="thread-1"`) ||
		!strings.Contains(body, `<tbody id="thread-3"`) || rlHas(body, 2) {
		t.Fatalf("threaded default = %d, want the threads view with collapsed threads 1 and 3: %.3000s", code, body)
	}
	if !strings.Contains(body, `class="active" aria-current="page"><i class="bi bi-diagram-2" aria-hidden="true"></i> Threads</a>`) {
		t.Errorf("threads view does not mark Threads as current")
	}
	if strings.Contains(body, "no thread index") {
		t.Errorf("threaded group shows the no-thread-index note")
	}
	code, body, _ = rlGet(t, "/groups/"+threaded+"?view=flat")
	if code != http.StatusOK || !strings.Contains(body, `<tbody id="pl-flat-rows"`) || !rlHas(body, 1) || !rlHas(body, 2) || !rlHas(body, 3) {
		t.Fatalf("?view=flat = %d, want every article in the flat list: %.3000s", code, body)
	}
	// Newest first.
	if i, j := strings.Index(body, `id="article-3"`), strings.Index(body, `id="article-1"`); i < 0 || j < 0 || i > j {
		t.Errorf("flat view is not newest first")
	}
	if code, body, _ = rlGet(t, "/groups/"+threaded+"?"+rlCursor(t, threaded, 3)); code != http.StatusOK || !strings.Contains(body, `<tbody id="pl-flat-rows"`) ||
		rlHas(body, 3) || !rlHas(body, 2) {
		t.Errorf("?cursor=3 = %d, want the flat view after article 3", code)
	}

	flat := rlGroup(t, "rlviewsflat", []rlArt{{num: 1}, {num: 2, parent: 1}}, false)
	code, body, _ = rlGet(t, "/groups/"+flat)
	if code != http.StatusOK || !strings.Contains(body, `<tbody id="pl-flat-rows"`) || !rlHas(body, 1) || !rlHas(body, 2) ||
		!strings.Contains(body, "no thread index") {
		t.Fatalf("group without thread index = %d, want the flat view with the note: %.3000s", code, body)
	}
	code, body, _ = rlGet(t, "/groups/"+flat+"?view=threads")
	if code != http.StatusOK || !strings.Contains(body, "no thread index") || rlRows(body) != 0 {
		t.Fatalf("?view=threads without thread index = %d, want 200 with the note and no rows", code)
	}

	// Sorts: a sort within the page says so and marks its column.
	_, body, _ = rlGet(t, "/groups/"+threaded+"?sort=subject")
	if !strings.Contains(body, "Sorted within this page") || !strings.Contains(body, `class="pl-col-subject" aria-sort="ascending"`) {
		t.Errorf("?sort=subject lacks the within-page note or aria-sort")
	}
	_, body, _ = rlGet(t, "/groups/"+threaded+"?sort=replies")
	if strings.Contains(body, "Sorted within this page") || !strings.Contains(body, `class="pl-col-replies" aria-sort="descending"`) {
		t.Errorf("?sort=replies: want a whole-group sort marked descending")
	}
}

// TestReaderListNoThreading: groups imported with -no-threading (no or a partial thread
// index) render, in every view and fragment, and the thread view of an unthreaded article
// shows it alone.
func TestReaderListNoThreading(t *testing.T) {
	none := rlGroup(t, "rlnothread", []rlArt{{num: 1}, {num: 2, parent: 1}, {num: 3, parent: 1}}, false)
	for _, path := range []string{"", "?view=threads", "?view=threads&expand=all", "?view=threads&open=1", "?pane=list",
		"?view=threads&pane=list&open=1", "?sort=lines", "/threads/1?pane=list"} {
		code, body, _ := rlGet(t, "/groups/"+none+path)
		if code != http.StatusOK {
			t.Errorf("no thread index %s = %d, want 200: %.500s", path, code, body)
		}
	}
	if code, body, _ := rlGet(t, "/groups/"+none+"/threads/2"); code != http.StatusOK || !rlHas(body, 2) || rlRows(body) != 1 {
		t.Errorf("thread view of an unthreaded article = %d, want 200 with it alone", code)
	}

	// Partial: one thread indexed, articles 3 and 4 not.
	partial := rlGroup(t, "rlpartial", []rlArt{{num: 1}, {num: 2, parent: 1}, {num: 3, noThread: true}, {num: 4, parent: 3, noThread: true}}, true)
	code, body, _ := rlGet(t, "/groups/"+partial)
	if code != http.StatusOK || !rlHas(body, 1) || rlHas(body, 3) {
		t.Fatalf("partial thread index = %d, want the threads view with thread 1 only", code)
	}
	code, body, _ = rlGet(t, "/groups/"+partial+"?view=flat")
	if code != http.StatusOK || rlRows(body) != 4 {
		t.Fatalf("partial thread index, flat view = %d with %d rows, want all 4", code, rlRows(body))
	}
	if code, body, _ := rlGet(t, "/groups/"+partial+"/threads/4"); code != http.StatusOK || !rlHas(body, 4) {
		t.Errorf("thread view of an unindexed reply = %d, want 200 with it", code)
	}
}

// TestReaderListLegacyRedirects: /groups/{g}/threads and the group and section tree pages
// answer 301 to the reader (GET and HEAD) after the group checks (404) and the number check
// (400) they had.
func TestReaderListLegacyRedirects(t *testing.T) {
	group := rlGroup(t, "rlredir", []rlArt{{num: 1}, {num: 2, parent: 1}}, true)
	section := lo2PagesSection(t)
	lo2PagesAssign(t, section.ID, group)
	g := "/groups/" + group
	for _, tc := range []struct{ path, want string }{
		{g + "/threads", g + "?view=threads"},
		{g + "/threads?page=1", g + "?view=threads"},
		{g + "/threads?page=3", g + "?view=threads&page=3"},
		{g + "/threads?page=abc", g + "?view=threads"},
		{g + "/threads?page=-4", g + "?view=threads"},
		{g + fmt.Sprintf("/threads?page=%d", listMaxPage()+50), g + fmt.Sprintf("?view=threads&page=%d", listMaxPage())},
		{g + "/tree/1", g + "/threads/1"},
		{g + "/tree/999999", g + "/threads/999999"},
		{"/" + section.Name + "/" + group + "/tree/2", g + "/threads/2"},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := w0Do(t, w0Req{Method: method, Path: tc.path})
			if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != tc.want {
				t.Errorf("%s %s = %d Location %q, want 301 %q", method, tc.path, rec.Code, rec.Header().Get("Location"), tc.want)
			}
		}
	}
	// The thread view of a reply moves to its thread: 302, as the answer depends on the viewer.
	if rec := w0Do(t, w0Req{Path: g + "/threads/2"}); rec.Code != http.StatusFound || rec.Header().Get("Location") != g+"/threads/1" {
		t.Errorf("thread view of reply 2 = %d %q, want 302 to the thread of 1", rec.Code, rec.Header().Get("Location"))
	}

	unknown := w0Name("rlredir.unknown")
	inactive := w0NewGroup(t, false)
	other := lo2PagesSection(t)
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/groups/" + unknown + "/threads", http.StatusNotFound},
		{"/groups/" + unknown + "/tree/1", http.StatusNotFound},
		{"/groups/" + unknown + "/tree/x", http.StatusNotFound},
		{"/groups/" + inactive + "/threads", http.StatusNotFound},
		{"/groups/" + inactive + "/tree/1", http.StatusNotFound},
		{g + "/tree/x", http.StatusBadRequest},
		{g + "/threads/x", http.StatusBadRequest},
		{"/" + section.Name + "/" + group + "/tree/x", http.StatusBadRequest},
		{"/" + other.Name + "/" + group + "/tree/1", http.StatusNotFound},
	} {
		if rec := w0Do(t, w0Req{Path: tc.path}); rec.Code != tc.code {
			t.Errorf("GET %s = %d, want %d", tc.path, rec.Code, tc.code)
		}
	}
	w1APINoGroupFile(t, unknown)
	w1APINoGroupFile(t, inactive)
}

// TestReaderListFragments: ?pane=list answers only the list pane of the same state as the
// page (a twisty's ?open=R included), never indexed or stored; the thread view's fragment of a
// hidden root is 404 for non-admins. There is no rows fragment: ?pane=rows is the whole page.
func TestReaderListFragments(t *testing.T) {
	group := rlGroup(t, "rlfrag", []rlArt{
		{num: 1}, {num: 2, parent: 1}, {num: 3, parent: 2},
		{num: 4}, {num: 5, parent: 4},
		{num: 6, hide: 1, subject: "rl frag hidden root secret"}, {num: 7, parent: 6},
	}, true)
	g := "/groups/" + group
	checkFragment := func(path string, code int) string {
		t.Helper()
		rec := w0Do(t, w0Req{Path: path})
		if rec.Code != code {
			t.Fatalf("%s = %d, want %d: %.500s", path, rec.Code, code, rec.Body.String())
		}
		if rec.Header().Get("X-Robots-Tag") != "noindex" || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s: X-Robots-Tag %q, Cache-Control %q, want noindex and private, no-store", path,
				rec.Header().Get("X-Robots-Tag"), rec.Header().Get("Cache-Control"))
		}
		body := rec.Body.String()
		if strings.Contains(body, "rl frag hidden root secret") {
			t.Errorf("%s shows the hidden root", path)
		}
		return body
	}

	body := checkFragment(g+"?pane=list", http.StatusOK)
	if strings.Contains(body, "<!DOCTYPE") || strings.Contains(body, "pl-header") || !strings.Contains(body, `id="pl-list"`) ||
		!strings.Contains(body, `role="treegrid"`) || !rlHas(body, 1) || !rlHas(body, 4) || rlHas(body, 6) {
		t.Errorf("?pane=list is not the bare list pane: %.1500s", body)
	}
	// A twisty: the list pane with thread 1 expanded, the others collapsed, and its links in
	// that state (the collapse link back to the bare list).
	body = checkFragment(g+"?pane=list&open=1", http.StatusOK)
	if !rlHas(body, 2) || !rlHas(body, 3) || rlHas(body, 5) || !strings.Contains(body, `aria-expanded="true"`) ||
		!strings.Contains(body, `href="`+g+`#thread-1" rel="nofollow" data-pl-twisty aria-label="Collapse thread"`) ||
		!strings.Contains(body, `href="`+g+`?open=4#thread-4"`) {
		t.Errorf("?pane=list&open=1 is not the list with thread 1 expanded: %.2000s", body)
	}
	// The state is the page's: expand=all expands every thread here too.
	if body = checkFragment(g+"?pane=list&expand=all", http.StatusOK); !rlHas(body, 3) || !rlHas(body, 5) {
		t.Errorf("?pane=list&expand=all does not expand every thread")
	}
	// A hidden root is not listed, also when asked to open it.
	if body = checkFragment(g+"?pane=list&open=6", http.StatusOK); rlHas(body, 6) || rlHas(body, 7) {
		t.Errorf("?pane=list&open=6 shows the hidden thread")
	}
	if body = checkFragment(g+"/threads/1?pane=list", http.StatusOK); !rlHas(body, 3) || strings.Contains(body, "<!DOCTYPE") {
		t.Errorf("thread view ?pane=list: want the bare pane with thread 1")
	}
	checkFragment(g+"/threads/6?pane=list", http.StatusNotFound)

	// An admin sees the hidden thread.
	_, adminCookie := w0NewUser(t, true)
	rec := w0Do(t, w0Req{Path: g + "/threads/6?pane=list", Cookies: []*http.Cookie{adminCookie}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "rl frag hidden root secret") || !rlHas(rec.Body.String(), 7) {
		t.Errorf("admin fragment of the hidden thread = %d, want 200 with root and reply", rec.Code)
	}

	// The whole page is not a fragment, and neither is ?pane=rows (no such fragment).
	for _, path := range []string{g, g + "?pane=rows&open=1"} {
		if rec := w0Do(t, w0Req{Path: path}); rec.Header().Get("X-Robots-Tag") != "" || !strings.Contains(rec.Body.String(), "<!DOCTYPE") {
			t.Errorf("%s is answered like a fragment", path)
		}
	}
	// ?open= pages are not indexed and name their canonical URL.
	_, body, _ = rlGet(t, g+"?open=1")
	if !strings.Contains(body, `<meta name="robots" content="noindex, follow">`) || !strings.Contains(body, `<link rel="canonical" href="`+g+`">`) {
		t.Errorf("?open=1 page lacks robots noindex or the canonical link")
	}
}

// TestReaderListHiddenReply: a hidden reply keeps its place in an expanded thread as
// "[hidden article]" without data or link for non-admins; admins see it.
func TestReaderListHiddenReply(t *testing.T) {
	const secret = "rl hidden reply secret subject"
	group := rlGroup(t, "rlhidden", []rlArt{
		{num: 1}, {num: 2, parent: 1, hide: 1, subject: secret, from: "Hidden Poster <hidden@test.invalid>"}, {num: 3, parent: 2},
	}, true)
	g := "/groups/" + group
	_, userCookie := w0NewUser(t, false)
	for _, path := range []string{g + "?open=1", g + "?expand=all", g + "/threads/1", g + "?pane=list&open=1"} {
		for _, cookies := range [][]*http.Cookie{nil, {userCookie}} {
			code, body, _ := rlGet(t, path, cookies...)
			if code != http.StatusOK {
				t.Fatalf("%s = %d", path, code)
			}
			if strings.Contains(body, secret) || strings.Contains(body, "Hidden Poster") || strings.Contains(body, g+"/articles/2") {
				t.Errorf("%s shows data or the link of the hidden reply", path)
			}
			if !rlHas(body, 2) || !strings.Contains(body, hiddenArticleSubject) || !rlHas(body, 3) || !strings.Contains(body, g+"/articles/3") {
				t.Errorf("%s: want the placeholder row 2 and the visible reply 3: %.2000s", path, body)
			}
		}
	}
	_, adminCookie := w0NewUser(t, true)
	code, body, _ := rlGet(t, g+"/threads/1", adminCookie)
	if code != http.StatusOK || !strings.Contains(body, secret) || strings.Contains(body, hiddenArticleSubject) {
		t.Errorf("admin thread view = %d, want the hidden subject and no placeholder", code)
	}
	// The flat view never lists the hidden reply, for anybody.
	for _, cookies := range [][]*http.Cookie{nil, {adminCookie}} {
		if _, body, _ := rlGet(t, g+"?view=flat", cookies...); rlHas(body, 2) || strings.Contains(body, secret) {
			t.Errorf("flat view lists the hidden reply")
		}
	}
}

// TestReaderListEscaping: hostile subjects, authors and group names are escaped everywhere,
// in text and in links.
func TestReaderListEscaping(t *testing.T) {
	const subj = `<script>alert(1)</script>`
	const from = `"<img src=x onerror=alert(2)>" <x@test.invalid>`
	group := rlGroup(t, "rlxss.a&b+c", []rlArt{{num: 1, subject: subj, from: from}, {num: 2, parent: 1, subject: `Re: "><svg onload=alert(3)>`}}, true)
	g := "/groups/" + group
	for _, path := range []string{g, g + "?open=1", g + "?view=flat", g + "/threads/1", g + "?pane=list", g + "?pane=list&open=1"} {
		code, body, _ := rlGet(t, path)
		if code != http.StatusOK {
			t.Fatalf("%s = %d", path, code)
		}
		for _, raw := range []string{subj, "<img src=x", "<svg onload", "a&b+c"} {
			if strings.Contains(body, raw) {
				t.Errorf("%s contains %q unescaped", path, raw)
			}
		}
		if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
			t.Errorf("%s lacks the escaped subject", path)
		}
		// html/template writes & and + inside attributes as &amp; and &#43;.
		if !strings.Contains(body, `href="/groups/`+strings.NewReplacer("&", "&amp;", "+", "&#43;").Replace(group)+`/articles/1`) {
			t.Errorf("%s lacks the escaped article link: %.2000s", path, body)
		}
	}

	// The sidebar tree fragment escapes what it lists.
	tmpl, err := loadTemplates("rl-navtree", nil, "reader.html")
	if err != nil {
		t.Fatalf("load reader.html: %v", err)
	}
	var buf bytes.Buffer
	data := NavTreeData{ID: `pl-nav-a"b`, Items: []NavTreeItem{
		{Label: `<b>x&y</b>`, Href: `/groups/"><script>`, Title: `" onmouseover="alert(4)`, Icon: "folder", Path: `a"b`, Count: 2},
	}, MoreHref: "javascript:alert(5)"}
	if err := tmpl.ExecuteTemplate(&buf, "nav_tree", data); err != nil {
		t.Fatalf("execute nav_tree: %v", err)
	}
	out := buf.String()
	for _, raw := range []string{"<b>x", `"><script>`, `" onmouseover`, "javascript:alert", `id="pl-nav-a"b"`} {
		if strings.Contains(out, raw) {
			t.Errorf("nav_tree contains %q unescaped:\n%s", raw, out)
		}
	}
	if !strings.Contains(out, "&lt;b&gt;x&amp;y&lt;/b&gt;") {
		t.Errorf("nav_tree lacks the escaped label:\n%s", out)
	}
}

// TestReaderListNavTree: /nav/tree checks its path and answers a fragment.
func TestReaderListNavTree(t *testing.T) {
	for _, bad := range []string{"", ".comp", "comp.", "comp..lang", "comp<x", "comp%20lang", strings.Repeat("a", navTreeMaxPath+1)} {
		rec := w0Do(t, w0Req{Path: "/nav/tree?path=" + bad})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("/nav/tree?path=%q = %d, want 400", bad, rec.Code)
		}
	}
	rlGroup(t, "rlnav.sub", []rlArt{{num: 1}}, false)
	rec := w0Do(t, w0Req{Path: "/nav/tree?path=rlnav"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="pl-nav-rlnav"`) || strings.Contains(rec.Body.String(), "<!DOCTYPE") {
		t.Fatalf("/nav/tree?path=rlnav = %d, want the bare level fragment: %.500s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Robots-Tag") != "noindex" || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Errorf("/nav/tree headers: X-Robots-Tag %q, Cache-Control %q", rec.Header().Get("X-Robots-Tag"), rec.Header().Get("Cache-Control"))
	}
}

// TestReaderListExpandBudget: ?expand=all expands threads only while their whole child list
// fits into what is left of ListPageRowBudget; the rest stay collapsed with a link to the
// thread view, which shows the whole thread (within ListThreadRowBudget).
func TestReaderListExpandBudget(t *testing.T) {
	const replies = 700 // two threads of 700 replies: together over ListPageRowBudget
	if 2*replies+2 <= ListPageRowBudget || replies+1 > ListThreadRowBudget || replies > nextThreadBudget(2) {
		t.Fatalf("fixture does not fit the budgets (%d/%d)", ListPageRowBudget, ListThreadRowBudget)
	}
	arts := []rlArt{{num: 1}, {num: 2}}
	for i := 0; i < replies; i++ {
		arts = append(arts, rlArt{num: int64(3 + i), parent: 1}, rlArt{num: int64(3 + replies + i), parent: 2})
	}
	group := rlGroup(t, "rlbudget", arts, true)
	g := "/groups/" + group

	code, body, _ := rlGet(t, g+"?expand=all")
	if code != http.StatusOK {
		t.Fatalf("?expand=all = %d", code)
	}
	if n := rlRows(body); n > ListPageRowBudget || n != replies+2 {
		t.Fatalf("?expand=all rendered %d rows, want %d (one thread expanded, one collapsed, at most %d)", n, replies+2, ListPageRowBudget)
	}
	// Thread 2 has the newest activity: listed first and expanded; thread 1 only its root and a note.
	if !rlHas(body, int64(3+2*replies-1)) || rlHas(body, 3) {
		t.Errorf("?expand=all did not expand exactly the first thread")
	}
	if !strings.Contains(body, "too large to expand on this page") || !strings.Contains(body, `href="`+g+`/threads/1"`) {
		t.Errorf("collapsed thread lacks its note with the thread view link")
	}
	// ?open=1 alone fits.
	if _, body, _ = rlGet(t, g+"?open=1"); rlRows(body) != replies+2 || !rlHas(body, 3) {
		t.Errorf("?open=1 rendered %d rows, want %d", rlRows(body), replies+2)
	}
	if code, body, _ = rlGet(t, g+"/threads/1"); code != http.StatusOK || rlRows(body) != replies+1 {
		t.Errorf("thread view of 1 = %d with %d rows, want %d", code, rlRows(body), replies+1)
	}
}

// TestReaderListTooLargeThread: a thread whose child list is over the cut-off, or longer than
// ListThreadRowBudget, is never built: the thread view and ?open= show its root with a link to
// the paged flat thread view, not an error.
func TestReaderListTooLargeThread(t *testing.T) {
	group := rlGroup(t, "rltoolarge", []rlArt{{num: 1, noThread: true}, {num: 2, noThread: true}}, true)
	groupDB, err := w0DB(t).GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	long := make([]string, 0, 3000) // 8 bytes per entry: over ThreadChildListDefaultMaxLen
	for i := 0; i < 3000; i++ {
		long = append(long, fmt.Sprint(1_000_000+i))
	}
	many := make([]string, 0, ListThreadRowBudget+100) // short numbers: under the cut-off, over the budget
	for i := 0; i < ListThreadRowBudget+100; i++ {
		many = append(many, fmt.Sprint(10+i))
	}
	if len(strings.Join(long, ",")) <= database.ThreadChildListDefaultMaxLen || len(strings.Join(many, ",")) > database.ThreadChildListDefaultMaxLen {
		t.Fatalf("fixture child lists do not straddle the cut-off")
	}
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	for _, st := range []struct {
		root int64
		list []string
	}{{1, long}, {2, many}} {
		if _, err := database.RetryableExec(groupDB.DB,
			"INSERT INTO thread_cache (thread_root, root_date, message_count, child_articles, last_child_number, last_activity) VALUES (?, ?, ?, ?, ?, ?)",
			st.root, now, len(st.list)+1, strings.Join(st.list, ","), st.root, now); err != nil {
			groupDB.Return()
			t.Fatalf("insert thread_cache: %v", err)
		}
	}
	groupDB.Return()

	g := "/groups/" + group
	for _, root := range []int64{1, 2} {
		flat := fmt.Sprintf(`href="%s/thread/%d"`, g, root)
		for _, path := range []string{fmt.Sprintf("%s/threads/%d", g, root), fmt.Sprintf("%s?open=%d", g, root), fmt.Sprintf("%s?pane=list&open=%d", g, root)} {
			code, body, _ := rlGet(t, path)
			if code != http.StatusOK {
				t.Fatalf("%s = %d, want 200: %.500s", path, code, body)
			}
			if !strings.Contains(body, "too large to show as a tree") || !strings.Contains(body, flat) || !rlHas(body, root) {
				t.Errorf("%s lacks the root row or the too-large note with the flat thread link: %.2000s", path, body)
			}
		}
	}
	if code, _, _ := rlGet(t, g+"?expand=all"); code != http.StatusOK {
		t.Errorf("?expand=all with too large threads = %d, want 200", code)
	}
}

// TestReaderListHiddenCursor: the flat view's cursor is the key its links carry
// (?cursor=<num>&cdate=<date>); it is never looked up. A cursor without a valid key starts at
// the newest page and is not carried on. A key continues after itself whether its row is
// visible, hidden or gone, with the same result for hidden and expired rows (no leak), for
// anonymous viewers and admins alike.
func TestReaderListHiddenCursor(t *testing.T) {
	group := rlGroup(t, "rlcursor", []rlArt{{num: 1, minute: 10}, {num: 2, minute: 20, hide: 1}, {num: 3, minute: 30}}, false)
	g := "/groups/" + group
	key2 := url.QueryEscape(rlDateKey(t, group, 2))
	for _, q := range []string{"cursor=2", "cursor=3", "cursor=999", "cursor=0", "cursor=x", "cursor=2&cdate=x",
		"cursor=3&cdate=2026-13-01+00%3A00%3A00", "cursor=3&cdate=NULL", "cdate=" + key2} {
		code, body, _ := rlGet(t, g+"?"+q)
		if code != http.StatusOK || !rlHas(body, 3) || !rlHas(body, 1) || rlHas(body, 2) {
			t.Errorf("anonymous ?%s = %d, want the list from the start (3, 1) without 2", q, code)
		}
		if regexp.MustCompile(`href="[^"]*(cursor|cdate)=`).MatchString(body) {
			t.Errorf("anonymous ?%s: an invalid cursor is carried into a link", q)
		}
	}
	_, body, _ := rlGet(t, g+"?"+rlCursor(t, group, 3))
	if rlHas(body, 3) || !rlHas(body, 1) || !strings.Contains(body, `href="`+g+`" data-pl-list-nav>`) {
		t.Errorf("cursor at 3: want only article 1 and a link to the first page")
	}
	// The hidden row's own key (as an old link of an admin could carry it) and the same key
	// on a number that does not exist give the same page: after the key, without row 2.
	_, adminCookie := w0NewUser(t, true)
	var pages []string
	for _, q := range []string{"cursor=2&cdate=" + key2, "cursor=999&cdate=" + key2} {
		for _, cookies := range [][]*http.Cookie{nil, {adminCookie}} {
			_, body, _ := rlGet(t, g+"?"+q, cookies...)
			if rlHas(body, 3) || !rlHas(body, 1) || rlHas(body, 2) {
				t.Errorf("?%s: want only article 1", q)
			}
			pages = append(pages, strings.Join(regexp.MustCompile(`<tr id="article-\d+"`).FindAllString(body, -1), " "))
		}
	}
	for _, p := range pages[1:] {
		if p != pages[0] {
			t.Errorf("hidden and expired cursor rows give different pages: %v", pages)
		}
	}
}

// TestReaderListFlatPaging: the Next link carries the cursor key of the last row shown; it
// keeps working after that row expired or was hidden; NULL-dated (legacy) rows are listed
// once, after the dated ones, also across a page boundary inside the NULL block; and the links
// of a later page (rows, sorts within the page) keep the key.
func TestReaderListFlatPaging(t *testing.T) {
	per := ListFlatPerPage
	var arts []rlArt
	for i := 1; i <= per-1; i++ { // dated: newest first are per-1 ... 1
		arts = append(arts, rlArt{num: int64(i)})
	}
	for i := 0; i < 3; i++ { // NULL-dated: after the dated rows, by number
		arts = append(arts, rlArt{num: int64(5000 + i), nullDate: true})
	}
	group := rlGroup(t, "rlflatpage", arts, false)
	g := "/groups/" + group
	nextRe := regexp.MustCompile(`<a href="([^"]*)" rel="next"`)

	_, body, _ := rlGet(t, g)
	if rlRows(body) != per || !rlHas(body, 1) || !rlHas(body, 5000) || rlHas(body, 5001) {
		t.Fatalf("page 1: %d rows, want the %d dated rows and the first NULL row", rlRows(body), per-1)
	}
	m := nextRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("page 1 has no next link")
	}
	next := html.UnescapeString(m[1])
	if want := g + "?cdate=null&cursor=5000"; next != want {
		t.Fatalf("page 1 next link %q, want %q", next, want)
	}
	check2 := func(label string) {
		t.Helper()
		_, body := rlGetBody(t, next)
		if rlRows(body) != 2 || !rlHas(body, 5001) || !rlHas(body, 5002) || nextRe.MatchString(body) {
			t.Errorf("%s: page 2 has %d rows, want the NULL rows 5001 and 5002 and no next link", label, rlRows(body))
		}
		for _, want := range []string{g + "/articles/5001?cdate=null&amp;cursor=5000", g + "?cdate=null&amp;cursor=5000&amp;sort=subject"} {
			if !strings.Contains(body, `href="`+want+`"`) {
				t.Errorf("%s: page 2 lacks the link %s", label, want)
			}
		}
	}
	check2("present")

	// The cursor row expires, then (another group) is hidden: the page is the same.
	groupDB, err := w0DB(t).GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	if _, err := database.RetryableExec(groupDB.DB, "UPDATE articles SET hide = 1 WHERE article_num = 5000"); err != nil {
		groupDB.Return()
		t.Fatalf("hide: %v", err)
	}
	check2("hidden")
	if _, err := database.RetryableExec(groupDB.DB, "DELETE FROM articles WHERE article_num = 5000"); err != nil {
		groupDB.Return()
		t.Fatalf("delete: %v", err)
	}
	groupDB.Return()
	check2("expired")

	// A dated cursor whose row is gone continues after its key.
	_, body = rlGetBody(t, g+"?cursor=99999&cdate="+url.QueryEscape(rlDateKey(t, group, 3)))
	if rlHas(body, 3) || !rlHas(body, 2) || !rlHas(body, 1) || !rlHas(body, 5001) {
		t.Errorf("dated key of a missing row: want the rows after it (2, 1, NULL rows)")
	}
}

// rlGetBody serves path anonymously and fails unless it answers 200.
func rlGetBody(t *testing.T, path string) (int, string) {
	t.Helper()
	code, body, _ := rlGet(t, path)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d", path, code)
	}
	return code, body
}

// TestReaderListPagerEnd: the threads pager links a next page only when one exists (hidden
// roots count in the thread_cache total but are never listed), and a page past the end is an
// empty page with links back, not an error.
func TestReaderListPagerEnd(t *testing.T) {
	var arts []rlArt
	for i := 1; i <= ListThreadsPerPage+1; i++ {
		arts = append(arts, rlArt{num: int64(i)})
	}
	for i := 0; i < 5; i++ { // the newest roots are hidden
		arts = append(arts, rlArt{num: int64(1000 + i), minute: 5000 + i, hide: 1})
	}
	group := rlGroup(t, "rlpager", arts, true)
	g := "/groups/" + group

	_, body, _ := rlGet(t, g)
	if rlRows(body) != ListThreadsPerPage || !strings.Contains(body, `href="`+g+`?page=2" rel="next"`) {
		t.Fatalf("page 1: %d rows, want %d and a next link to page 2: %.2000s", rlRows(body), ListThreadsPerPage, body)
	}
	_, body, _ = rlGet(t, g+"?page=2")
	if rlRows(body) != 1 || !rlHas(body, 1) || strings.Contains(body, `rel="next"`) || !strings.Contains(body, `href="`+g+`" rel="prev"`) {
		t.Fatalf("page 2: %d rows, want the oldest thread, a previous and no next link: %.2000s", rlRows(body), body)
	}
	code, body, _ := rlGet(t, g+"?page=3")
	if code != http.StatusOK || rlRows(body) != 0 || strings.Contains(body, `rel="next"`) || !strings.Contains(body, "There are no threads on page 3.") {
		t.Fatalf("page 3 = %d with %d rows, want the empty page without next link", code, rlRows(body))
	}
	if code, _, _ := rlGet(t, g+"?page=999999999999"); code != http.StatusOK {
		t.Errorf("a huge page = %d, want 200", code)
	}
}

// TestReaderListTwistyNoJS: without JavaScript the twisty and the sort headers are plain
// links: a collapsed thread links ?open=R, the expanded thread shows its rows with guides and
// treegrid attributes and links back to the collapsed list.
func TestReaderListTwistyNoJS(t *testing.T) {
	group := rlGroup(t, "rltwisty", []rlArt{{num: 1}, {num: 2, parent: 1}, {num: 3, parent: 2}, {num: 4, parent: 1}}, true)
	g := "/groups/" + group
	_, body, _ := rlGet(t, g)
	expand := `<a class="pl-twisty" href="` + g + `?open=1#thread-1" rel="nofollow" data-pl-twisty aria-label="Expand thread">`
	if !strings.Contains(body, expand) || !strings.Contains(body, `aria-expanded="false"`) || rlHas(body, 2) {
		t.Fatalf("collapsed list lacks the expand link %q: %.2000s", expand, body)
	}
	for _, link := range []string{`href="` + g + `?sort=subject"`, `href="` + g + `?expand=all"`, `href="` + g + `?view=flat"`} {
		if !strings.Contains(body, link) {
			t.Errorf("collapsed list lacks the link %s", link)
		}
	}
	_, body, _ = rlGet(t, g+"?open=1")
	collapse := `<a class="pl-twisty is-open" href="` + g + `#thread-1" rel="nofollow" data-pl-twisty aria-label="Collapse thread">`
	if !strings.Contains(body, collapse) {
		t.Errorf("expanded thread lacks the collapse link %q", collapse)
	}
	for _, want := range []string{
		`<tr id="article-2" role="row" class="pl-row" aria-level="2" aria-posinset="1" aria-setsize="2" aria-expanded="true">`,
		`<tr id="article-3" role="row" class="pl-row" aria-level="3" aria-posinset="1" aria-setsize="1">`,
		`<tr id="article-4" role="row" class="pl-row" aria-level="2" aria-posinset="2" aria-setsize="2">`,
		`<span class="pl-guide pl-guide-tee" aria-hidden="true"></span>`,
		`<span class="pl-guide pl-guide-pipe" aria-hidden="true"></span><span class="pl-guide pl-guide-elbow" aria-hidden="true"></span>`,
		`href="` + g + `/articles/3?open=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expanded thread lacks %q", want)
		}
	}
}

// TestReaderListNoWritesDuringGET: no reader URL writes to the group database: the
// cached_trees and tree_stats rows the old tree page stored stay as they are (the tree
// builder, which does store them, shows the check would see a write).
func TestReaderListNoWritesDuringGET(t *testing.T) {
	group := rlGroup(t, "rlnowrite", []rlArt{{num: 1}, {num: 2, parent: 1}, {num: 3, parent: 2}, {num: 4}}, true)
	g := "/groups/" + group
	counts := func() (int, int) {
		t.Helper()
		groupDB, err := w0DB(t).GetGroupDB(group)
		if err != nil {
			t.Fatalf("GetGroupDB: %v", err)
		}
		defer groupDB.Return()
		var trees, stats int
		if err := database.RetryableQueryRowScan(groupDB.DB, "SELECT COUNT(*) FROM cached_trees", nil, &trees); err != nil {
			t.Fatalf("count cached_trees: %v", err)
		}
		if err := database.RetryableQueryRowScan(groupDB.DB, "SELECT COUNT(*) FROM tree_stats", nil, &stats); err != nil {
			t.Fatalf("count tree_stats: %v", err)
		}
		return trees, stats
	}
	trees0, stats0 := counts()
	_, adminCookie := w0NewUser(t, true)
	for _, path := range []string{g, g + "?open=1", g + "?expand=all", g + "?view=flat", g + "?cursor=2", g + "/threads/1", g + "/threads/3",
		g + "?pane=list", g + "?pane=list&open=1", g + "/threads/1?pane=list", g + "/threads", g + "/tree/1"} {
		for _, cookies := range [][]*http.Cookie{nil, {adminCookie}} {
			if code, _, _ := rlGet(t, path, cookies...); code != http.StatusOK && code != http.StatusMovedPermanently && code != http.StatusFound {
				t.Fatalf("%s = %d", path, code)
			}
		}
	}
	if trees, stats := counts(); trees != trees0 || stats != stats0 {
		t.Fatalf("reader GETs wrote tree rows: cached_trees %d -> %d, tree_stats %d -> %d", trees0, trees, stats0, stats)
	}
	// Positive control: the tree builder of the former /api/thread-tree stores rows.
	groupDB, err := w0DB(t).GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	_, err = w0DB(t).GetThreadTreeView(groupDB, 1, database.TreeViewOptions{IncludeOverview: true, SortBy: "date"})
	groupDB.Return()
	if err != nil {
		t.Fatalf("GetThreadTreeView: %v", err)
	}
	if trees, stats := counts(); trees == trees0 && stats == stats0 {
		t.Errorf("the tree builder stored no row either: the check cannot see a write")
	}
}

// TestReaderListWrapRows: aria positions count the shown siblings under the same parent row.
func TestReaderListWrapRows(t *testing.T) {
	depths := []int{0, 1, 2, 2, 1, 2}
	rows := make([]ThreadRow, len(depths))
	for i, d := range depths {
		rows[i] = ThreadRow{ArticleNum: int64(i + 1), Depth: d}
	}
	got := readerWrapRows(rows, true)
	wantPos := []int{1, 1, 1, 2, 2, 1}
	wantSize := []int{1, 2, 2, 2, 2, 1}
	for i, r := range got {
		if r.Level != depths[i]+1 || r.PosInSet != wantPos[i] || r.SetSize != wantSize[i] || !r.ShowReplies {
			t.Errorf("row %d: level %d pos %d size %d, want %d %d %d", i, r.Level, r.PosInSet, r.SetSize, depths[i]+1, wantPos[i], wantSize[i])
		}
	}
}

// TestReaderListSpamHideReturn: the spam, hide, decrement-spam and unhide actions go back to
// the reader URL of the Referer with its list state (plain values of view/sort/order/page/
// cursor/open/expand and a valid cursor key cdate only) and the row anchor #article-N (on every
// reader view: list rows are id="article-N"); the legacy threads URL becomes ?view=threads; an
// article page Referer returns to that article page (reader_article_test.go covers the
// article and whole-thread Referers in full); a Referer of another site or group, or with
// hostile values, returns to the group's reader URL; the admin spam tab keeps its own rules.
func TestReaderListSpamHideReturn(t *testing.T) {
	group := rlGroup(t, "rlreturn", []rlArt{{num: 1}, {num: 2, parent: 1}, {num: 3, parent: 1}}, true)
	g := "/groups/" + group
	post := func(action string, num int, referer string, cookie *http.Cookie) string {
		t.Helper()
		hdr := map[string]string{}
		if referer != "" {
			hdr["Referer"] = referer
		}
		rec := w0Do(t, w0Req{Method: http.MethodPost, Path: fmt.Sprintf("%s/articles/%d/%s", g, num, action), Header: hdr, Cookies: []*http.Cookie{cookie}})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("POST %s of %d (Referer %q) = %d, want 303", action, num, referer, rec.Code)
		}
		return rec.Header().Get("Location")
	}
	newUser := func() *http.Cookie {
		_, c := w0NewUser(t, false)
		return c
	}

	for _, tc := range []struct{ referer, want string }{
		{"http://example.com" + g + "?sort=subject&open=1&pane=rows&x=1", g + "?open=1&sort=subject#article-2"},
		{g + "?view=flat&cursor=3&order=asc", g + "?cursor=3&order=asc&view=flat#article-2"},
		{g + "?view=flat&cursor=3&cdate=2026-10-02+00%3A00%3A00", g + "?cdate=2026-10-02+00%3A00%3A00&cursor=3&view=flat#article-2"},
		{g + "?view=flat&cursor=3&cdate=null", g + "?cdate=null&cursor=3&view=flat#article-2"},
		{g + "?view=flat&cursor=3&cdate=2026-10-02%0d%0a", g + "?cursor=3&view=flat#article-2"},
		{g + "/threads/1?sort=lines", g + "/threads/1?sort=lines#article-2"},
		{g + "/threads?page=2", g + "?page=2&view=threads#article-2"},
		{g + "/articles/3?expand=all&page=4", g + "/articles/3?expand=all&page=4#article-2"},
		{"https://evil.example" + g + "?open=1", g + "#article-2"},
		{"//evil.example" + g + "?open=1", g + "#article-2"},
		{"/groups/" + group + "x?open=1", g + "#article-2"},
		{g + "?open=1%0d%0aSet-Cookie:%20x&sort=%3Cscript%3E", g + "#article-2"},
		{"", g},
	} {
		if got := post("spam", 2, tc.referer, newUser()); got != tc.want {
			t.Errorf("spam with Referer %q: Location %q, want %q", tc.referer, got, tc.want)
		}
	}
	// A second flag by the same user: back without a row anchor, as before.
	user := newUser()
	post("spam", 3, g, user)
	if got := post("spam", 3, g+"/threads/1?sort=lines&open=1", user); got != g+"/threads/1?open=1&sort=lines" {
		t.Errorf("repeated flag: Location %q, want the thread view with its state and no anchor", got)
	}

	_, adminCookie := w0NewUser(t, true)
	for _, action := range []string{"hide", "decrement-spam", "unhide"} {
		if got := post(action, 2, g+"?expand=all&open=1", adminCookie); got != g+"?expand=all&open=1#article-2" {
			t.Errorf("admin %s: Location %q, want the reader URL with its state", action, got)
		}
		if got := post(action, 2, "https://evil.example/x", adminCookie); got != g+"#article-2" {
			t.Errorf("admin %s with a foreign Referer: Location %q, want the group's reader URL", action, got)
		}
	}
	if got := post("hide", 2, "/admin?tab=spam&page=2", adminCookie); got != "/admin?tab=spam" {
		t.Errorf("admin hide from the spam tab: Location %q, want /admin?tab=spam", got)
	}
	if got := post("unhide", 2, "/admin?tab=spam&page=2", adminCookie); got != "/admin?tab=spam&page=2" {
		t.Errorf("admin unhide from the spam tab: Location %q, want /admin?tab=spam&page=2", got)
	}
}

// TestReaderListCSSScoped: reader.css is loaded on every non-admin page, so none of its rules
// may restyle the shared components of pugleaf.css (.pl-list on the home page, .pl-panel, ...):
// no selector starts with a pugleaf.css class, and every selector names a class of its own (or
// a data-pl- hook), so it matches reader markup only.
func TestReaderListCSSScoped(t *testing.T) {
	get := func(path string) string {
		t.Helper()
		rec := w0Do(t, w0Req{Path: path})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		return regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(rec.Body.String(), "")
	}
	classRe := regexp.MustCompile(`\.([A-Za-z0-9_-]+)`)
	shared := map[string]bool{}
	for _, m := range classRe.FindAllStringSubmatch(get("/static/css/pugleaf.css"), -1) {
		if strings.HasPrefix(m[1], "pl-") {
			shared[m[1]] = true
		}
	}
	for _, c := range []string{"pl-list", "pl-panel", "pl-table", "pl-page-head"} {
		if !shared[c] {
			t.Fatalf("pugleaf.css does not define .%s any more: update this test", c)
		}
	}
	reader := get("/static/css/reader.css")
	n := 0
	for _, m := range regexp.MustCompile(`([^{}]+)\{`).FindAllStringSubmatch(reader, -1) {
		prelude := strings.TrimSpace(m[1])
		if strings.HasPrefix(prelude, "@") {
			continue
		}
		for _, sel := range strings.Split(prelude, ",") {
			sel = strings.TrimSpace(sel)
			n++
			first := regexp.MustCompile(`[\s>+~]`).Split(sel, 2)[0]
			for _, c := range classRe.FindAllStringSubmatch(first, -1) {
				if shared[c[1]] {
					t.Errorf("reader.css selector %q starts with the shared class .%s", sel, c[1])
				}
			}
			own := strings.Contains(sel, "[data-pl-")
			for _, c := range classRe.FindAllStringSubmatch(sel, -1) {
				if !shared[c[1]] {
					own = true
				}
			}
			if !own {
				t.Errorf("reader.css selector %q names no reader class", sel)
			}
		}
	}
	if n < 50 {
		t.Fatalf("parsed only %d selectors from reader.css", n)
	}
}
