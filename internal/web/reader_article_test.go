package web

// Tests for the reader-article slice of plan web-redesign: the article view
// /groups/{g}/articles/{n} and /groups/{g}/message/{mid} (article pane, list pane with the row
// selected, the deep-link list choice, ?pane=article / ?pane=list), the hidden-article rule,
// the thread and group navigation, the reply/spam/hide forms, the return URLs of the actions,
// the flat cursor key in article links, the section redirects (decision 1), the whole-thread
// page, escaping of hostile article data and that no GET writes. Identifiers use the
// ra/TestReaderArticle prefixes; the group fixtures are rlGroup's (reader_list_test.go).

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
)

// raRowTag returns the start tag of the list row of article n in body ("" when missing).
func raRowTag(body string, n int64) string {
	return regexp.MustCompile(fmt.Sprintf(`<tr id="article-%d"[^>]*>`, n)).FindString(body)
}

// raSelected reports whether the row of article n is the selected one.
func raSelected(body string, n int64) bool {
	tag := raRowTag(body, n)
	return strings.Contains(tag, "is-selected") && strings.Contains(tag, `aria-selected="true"`)
}

// raNav is the markup of an enabled navigation button of the article pane.
func raNav(href, title string) string {
	return `href="` + href + `" data-pl-article-nav title="` + title + `"`
}

// raGetOK serves path with cookies and fails unless it answers 200.
func raGetOK(t *testing.T, path string, cookies ...*http.Cookie) string {
	t.Helper()
	code, body, _ := rlGet(t, path, cookies...)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200: %.1500s", path, code, body)
	}
	return body
}

// TestReaderArticlePage: the article page is the reader with the article in the article pane
// (header, details, body) and the list pane beside it; a bare deep link lists the article's
// thread with its row selected; rel=canonical names the bare article URL; ?pane=article and
// ?pane=list answer only one pane, never cached or indexed.
func TestReaderArticlePage(t *testing.T) {
	group := rlGroup(t, "raview", []rlArt{{num: 1}, {num: 2, parent: 1, subject: "ra second"}, {num: 3, parent: 1}, {num: 4}}, true)
	g := "/groups/" + group
	body := raGetOK(t, g+"/articles/2")
	for _, want := range []string{
		`<div class="pl-reader pl-reader-article"`,
		`<div class="pl-article pl-article-view" id="pl-article" data-pl-article data-pl-title="ra second" data-pl-num="2" data-pl-href="` + g + `/articles/2">`,
		`<h2 class="pl-art-subject">ra second`,
		"<dt>From</dt>", `<dt class="visually-hidden">Date</dt>`, `<dt class="visually-hidden">Size</dt>`,
		`<details class="pl-art-details">`, "<dt>Message-ID</dt>", "<dt>Path</dt>", "<dt>References</dt>", "Full headers",
		`<pre class="pl-body pl-art-body"><span class="pl-line">rl body</span>`,
		`<link rel="canonical" href="` + g + `/articles/2">`,
		`href="#pl-list-pane"`, // mobile: back to the list
		`<tbody id="thread-1"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("article page lacks %q: %.4000s", want, body)
		}
	}
	if !rlHas(body, 1) || !rlHas(body, 2) || !rlHas(body, 3) || rlHas(body, 4) || !raSelected(body, 2) || raSelected(body, 1) {
		t.Errorf("deep link: want the rows of thread 1 with row 2 selected: %s / %s", raRowTag(body, 1), raRowTag(body, 2))
	}
	if strings.Contains(body, `id="article-2" class="pl-art`) || strings.Count(body, `id="article-2"`) != 1 {
		t.Errorf("the article pane doubles the row id article-2")
	}

	// ?pane=article: only the pane, no shell, private and noindex.
	code, frag, hdr := rlGet(t, g+"/articles/2?pane=article")
	if code != http.StatusOK || !strings.HasPrefix(strings.TrimSpace(frag), `<div class="pl-article pl-article-view" id="pl-article"`) ||
		strings.Contains(frag, "<html") || strings.Contains(frag, `<tbody`) || !strings.Contains(frag, "ra second") {
		t.Fatalf("?pane=article = %d, want only the article pane: %.1500s", code, frag)
	}
	if hdr.Get("X-Robots-Tag") != "noindex" || hdr.Get("Cache-Control") != "private, no-store" {
		t.Errorf("?pane=article headers: X-Robots-Tag %q, Cache-Control %q", hdr.Get("X-Robots-Tag"), hdr.Get("Cache-Control"))
	}
	// ?pane=list: only the list pane, with the row selected.
	code, frag, hdr = rlGet(t, g+"/articles/2?pane=list")
	if code != http.StatusOK || !strings.HasPrefix(strings.TrimSpace(frag), `<div class="pl-rlist" id="pl-list"`) || strings.Contains(frag, "<html") ||
		!raSelected(frag, 2) || strings.Contains(frag, `id="pl-article"`) {
		t.Fatalf("?pane=list = %d, want only the list pane with row 2 selected: %.1500s", code, frag)
	}
	if hdr.Get("X-Robots-Tag") != "noindex" || hdr.Get("Cache-Control") != "private, no-store" {
		t.Errorf("?pane=list headers: X-Robots-Tag %q, Cache-Control %q", hdr.Get("X-Robots-Tag"), hdr.Get("Cache-Control"))
	}
	// The group URL's article pane is the group summary.
	code, frag, _ = rlGet(t, g+"?pane=article")
	if code != http.StatusOK || !strings.Contains(frag, `<div class="pl-article pl-article-empty" id="pl-article"`) || strings.Contains(frag, "<html") {
		t.Errorf("group ?pane=article = %d, want the summary pane: %.800s", code, frag)
	}

	// A list state in the query: that list, the row selected, canonical to the bare URL.
	body = raGetOK(t, g+"/articles/2?view=flat")
	if !strings.Contains(body, `<tbody id="pl-flat-rows"`) || !rlHas(body, 4) || !raSelected(body, 2) ||
		!strings.Contains(body, `<link rel="canonical" href="`+g+`/articles/2">`) {
		t.Errorf("?view=flat: want the flat list with row 2 selected and the bare canonical")
	}
	body = raGetOK(t, g+"/articles/2?sort=replies")
	if !strings.Contains(body, `<tbody id="thread-4"`) || rlHas(body, 2) {
		t.Errorf("?sort=replies: want the threads view (collapsed), not the deep-link thread")
	}
	body = raGetOK(t, g+"/articles/3?open=1")
	if !raSelected(body, 3) || !strings.Contains(body, `<meta name="robots" content="noindex, follow">`) {
		t.Errorf("?open=1: want row 3 selected and noindex")
	}

	// Errors through the error page: bad number 400, missing 404, unknown group 404.
	for path, want := range map[string]int{
		g + "/articles/x":                       http.StatusBadRequest,
		g + "/articles/999":                     http.StatusNotFound,
		g + "/articles/999?pane=article":        http.StatusNotFound,
		"/groups/" + group + "nope/articles/1":  http.StatusNotFound,
		g + "/message/" + url.PathEscape("<x>"): http.StatusNotFound,
	} {
		code, body, _ := rlGet(t, path)
		if code != want || !strings.Contains(body, `<main`) {
			t.Errorf("%s = %d, want %d with the error page", path, code, want)
		}
	}
}

// TestReaderArticleDeepLinkFlat: without a listed visible thread a bare article URL lists the
// flat view positioned at the article (newest first, the article on top), also for article 1
// and NULL-dated (legacy) rows; a hidden thread root is not revealed to non-admins.
func TestReaderArticleDeepLinkFlat(t *testing.T) {
	flat := rlGroup(t, "radeepflat", []rlArt{{num: 1}, {num: 2}, {num: 3}, {num: 4}, {num: 5}}, false)
	g := "/groups/" + flat
	body := raGetOK(t, g+"/articles/3")
	if !rlHas(body, 3) || !rlHas(body, 2) || !rlHas(body, 1) || rlHas(body, 4) || rlHas(body, 5) || !raSelected(body, 3) {
		t.Errorf("deep link 3: want rows 3, 2, 1 with 3 selected")
	}
	if i, j := strings.Index(body, `id="article-3"`), strings.Index(body, `id="article-2"`); i < 0 || j < i {
		t.Errorf("deep link 3: row 3 is not on top")
	}
	// The rows keep the cursor and its date key, so another row keeps the list.
	if !strings.Contains(body, `href="`+g+`/articles/2?cdate=`) {
		t.Errorf("deep link 3: the rows do not carry the cursor key: %.3000s", body)
	}
	body = raGetOK(t, g+"/articles/1")
	if !rlHas(body, 1) || rlHas(body, 2) || !raSelected(body, 1) {
		t.Errorf("deep link 1: want only row 1, selected")
	}

	// NULL-dated rows: the list pane alone (GetArticleByNum cannot scan a NULL date_sent, so the
	// full page of such an article is 404 as before this slice; the list does not load it).
	legacy := rlGroup(t, "radeepnull", []rlArt{{num: 1, nullDate: true}, {num: 2, nullDate: true}, {num: 3}}, false)
	gl := "/groups/" + legacy
	body = raGetOK(t, gl+"/articles/2?pane=list")
	if !rlHas(body, 2) || rlHas(body, 1) || rlHas(body, 3) || !raSelected(body, 2) {
		t.Errorf("deep link to NULL-dated 2: want only row 2")
	}
	body = raGetOK(t, gl+"/articles/1?pane=list")
	if !rlHas(body, 1) || !rlHas(body, 2) || rlHas(body, 3) || !raSelected(body, 1) {
		t.Errorf("deep link to NULL-dated 1: want rows 1 and 2 (the NULL block), not 3")
	}

	// A hidden root: guests get the flat list (no thread, no hidden data), admins the thread.
	const secret = "ra secret root subject"
	hidden := rlGroup(t, "radeephidden", []rlArt{{num: 1, hide: 1, subject: secret}, {num: 2, parent: 1}}, true)
	gh := "/groups/" + hidden
	_, userCookie := w0NewUser(t, false)
	for _, cookies := range [][]*http.Cookie{nil, {userCookie}} {
		body = raGetOK(t, gh+"/articles/2", cookies...)
		if strings.Contains(body, `<tbody id="thread-1"`) || strings.Contains(body, secret) || rlHas(body, 1) ||
			!strings.Contains(body, `<tbody id="pl-flat-rows"`) || !raSelected(body, 2) {
			t.Errorf("guest deep link under a hidden root: want the flat list without the root: %.3000s", body)
		}
		if strings.Contains(body, gh+"/articles/1") || strings.Contains(body, gh+"/thread/1") {
			t.Errorf("guest deep link under a hidden root links the root or its thread")
		}
	}
	_, adminCookie := w0NewUser(t, true)
	body = raGetOK(t, gh+"/articles/2", adminCookie)
	if !strings.Contains(body, `<tbody id="thread-1"`) || !strings.Contains(body, secret) || !strings.Contains(raRowTag(body, 1), "pl-row-hidden") {
		t.Errorf("admin deep link under a hidden root: want the thread with the hidden root row")
	}
}

// raRows reports whether body lists exactly the rows want, in that order, with want[0]
// selected; it returns a description of the rows found otherwise.
func raRows(body string, want ...int64) (bool, string) {
	got := regexp.MustCompile(`<tr id="article-(\d+)"`).FindAllStringSubmatch(body, -1)
	nums := make([]string, len(got))
	for i, m := range got {
		nums[i] = m[1]
	}
	desc := fmt.Sprint(nums)
	if len(got) != len(want) || !raSelected(body, want[0]) {
		return false, desc
	}
	for i, n := range want {
		if got[i][1] != fmt.Sprint(n) {
			return false, desc
		}
	}
	return true, desc
}

// TestReaderArticleDeepLinkStoredDates: the flat list of a deep link starts at the article
// whatever its date_sent text: same-second rows of article 1 (no shifted date), rows stored in
// the driver's offset and fraction forms (the key is the stored text, compared as the keyset
// compares it), NULL-dated article 1 with and without dated rows.
func TestReaderArticleDeepLinkStoredDates(t *testing.T) {
	// Articles 1 and 2 share a second; 3 is later.
	same := rlGroup(t, "radeepsame", []rlArt{{num: 1, minute: 5}, {num: 2, minute: 5}, {num: 3, minute: 6}}, false)
	for path, want := range map[string][]int64{
		"/groups/" + same + "/articles/1": {1, 2},
		"/groups/" + same + "/articles/2": {2},
		"/groups/" + same + "/articles/3": {3, 1, 2},
	} {
		if ok, got := raRows(raGetOK(t, path), want...); !ok {
			t.Errorf("%s: rows %s, want %v with %d selected", path, got, want, want[0])
		}
	}

	// Stored texts in several forms; the flat order is the order of the text:
	// 4 "…12:02:00+00:00", 3 "…12:01:00.5+00:00", 2 "…12:00:00+00:00", 1 "…12:00:00".
	offset := rlGroup(t, "radeepoffset", nil, false)
	groupDB, err := w0DB(t).GetGroupDB(offset)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	for num, date := range map[int64]string{1: "2026-10-02 12:00:00", 2: "2026-10-02 12:00:00+00:00", 3: "2026-10-02 12:01:00.5+00:00", 4: "2026-10-02 12:02:00+00:00"} {
		if _, err = database.RetryableExec(groupDB.DB, `INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string,
				"references", bytes, lines, reply_count, path, headers_json, body_text, downloaded, spam, hide)
			 VALUES (?, ?, 'ra offset', 'Poster <p@test.invalid>', ?, 'Fri, 2 Oct 2026 12:00:00 +0000', '', 100, 1, 0, 'x', '', 'ra body', 1, 0, 0)`,
			num, rlMID(offset, num), date); err != nil {
			break
		}
	}
	groupDB.Return()
	if err != nil {
		t.Fatalf("insert offset-form article: %v", err)
	}
	g := "/groups/" + offset
	// The row links carry the cursor with the stored text verbatim (attribute form).
	for _, tc := range []struct {
		path, cursor string
		want         []int64
	}{
		{g + "/articles/1?pane=list", "cdate=2026-10-02&#43;12%3A00%3A00%2B00%3A00&amp;cursor=2", []int64{1}},
		{g + "/articles/2?pane=list", "cdate=2026-10-02&#43;12%3A00%3A00%2B00%3A00&amp;cursor=1", []int64{2, 1}},
		{g + "/articles/3?pane=list", "cdate=2026-10-02&#43;12%3A01%3A00.5%2B00%3A00&amp;cursor=2", []int64{3, 2, 1}},
		{g + "/articles/4?pane=list", "cdate=2026-10-02&#43;12%3A02%3A00%2B00%3A00&amp;cursor=3", []int64{4, 3, 2, 1}},
	} {
		body := raGetOK(t, tc.path)
		if ok, got := raRows(body, tc.want...); !ok {
			t.Errorf("%s: rows %s, want %v with %d selected", tc.path, got, tc.want, tc.want[0])
		}
		if !strings.Contains(body, fmt.Sprintf(`href="%s/articles/%d?%s"`, g, tc.want[0], tc.cursor)) {
			t.Errorf("%s: the row of %d does not carry the cursor %s", tc.path, tc.want[0], tc.cursor)
		}
	}

	// NULL-dated article 1 without any dated row: the NULL block from 1.
	nulls := rlGroup(t, "radeepnullonly", []rlArt{{num: 1, nullDate: true}, {num: 2, nullDate: true}}, false)
	if ok, got := raRows(raGetOK(t, "/groups/"+nulls+"/articles/1?pane=list"), 1, 2); !ok {
		t.Errorf("NULL-only group, deep link 1: rows %s, want [1 2]", got)
	}
	// NULL-dated article 1 after dated rows, the last dated one hidden: still the NULL block.
	mixed := rlGroup(t, "radeepnullmix", []rlArt{{num: 1, nullDate: true}, {num: 2, nullDate: true}, {num: 3, minute: 9}, {num: 4, minute: 1, hide: 1}}, false)
	if ok, got := raRows(raGetOK(t, "/groups/"+mixed+"/articles/1?pane=list"), 1, 2); !ok {
		t.Errorf("NULL-dated 1 after dated rows: rows %s, want [1 2]", got)
	}
}

// TestReaderArticleMessageID: the message-id URL is the article view of its article with
// rel=canonical to the article number URL; its fragments work the same.
func TestReaderArticleMessageID(t *testing.T) {
	group := rlGroup(t, "ramid", []rlArt{{num: 1}, {num: 2, parent: 1, subject: "ra by message-id"}}, true)
	g := "/groups/" + group
	mid := url.PathEscape(rlMID(group, 2))
	body := raGetOK(t, g+"/message/"+mid)
	if !strings.Contains(body, `<link rel="canonical" href="`+g+`/articles/2">`) || !strings.Contains(body, "ra by message-id") || !raSelected(body, 2) {
		t.Errorf("message-id page: want the article with canonical %s/articles/2: %.3000s", g, body)
	}
	if frag := raGetOK(t, g+"/message/"+mid+"?pane=article"); !strings.Contains(frag, `data-pl-num="2"`) || strings.Contains(frag, "<html") {
		t.Errorf("message-id ?pane=article: want the article pane of 2")
	}
	if frag := raGetOK(t, g+"/message/"+mid+"?pane=list"); !raSelected(frag, 2) {
		t.Errorf("message-id ?pane=list: want the list with row 2 selected")
	}
}

// TestReaderArticleNavigation: previous/next/parent in the thread and older/newer in the group
// never link a hidden article for non-admins (they skip it); admins get the thread neighbour.
func TestReaderArticleNavigation(t *testing.T) {
	group := rlGroup(t, "ranav", []rlArt{{num: 1}, {num: 2, parent: 1, hide: 1}, {num: 3, parent: 1}, {num: 4}, {num: 5, parent: 3}}, true)
	g := "/groups/" + group
	a := func(n int) string { return fmt.Sprintf("%s/articles/%d", g, n) }
	const prevT, nextT, parentT = "Previous article in this thread", "Next article in this thread", "The article this one replies to"
	const olderT, newerT = "Older article in this group", "Newer article in this group"

	for _, path := range []string{a(3), a(3) + "?pane=article"} {
		body := raGetOK(t, path)
		for _, want := range []string{raNav(a(1), prevT), raNav(a(5), nextT), raNav(a(1), parentT), raNav(a(1), olderT), raNav(a(4), newerT),
			`href="` + g + `/thread/1"><i class="bi bi-file-text" aria-hidden="true"></i> Read whole thread`} {
			if !strings.Contains(body, want) {
				t.Errorf("guest %s lacks %s", path, want)
			}
		}
		if strings.Contains(body, a(2)) {
			t.Errorf("guest %s links the hidden article 2", path)
		}
	}
	body := raGetOK(t, a(5))
	if !strings.Contains(body, raNav(a(3), prevT)) || !strings.Contains(body, raNav(a(3), parentT)) || strings.Contains(body, `data-pl-article-nav title="`+nextT) {
		t.Errorf("article 5: want previous/parent 3 and no next in the thread")
	}
	if !strings.Contains(body, raNav(a(4), olderT)) || strings.Contains(body, `data-pl-article-nav title="`+newerT) {
		t.Errorf("article 5: want older 4 and no newer")
	}
	body = raGetOK(t, a(1))
	if !strings.Contains(body, raNav(a(3), nextT)) || strings.Contains(body, `data-pl-article-nav title="`+prevT) ||
		strings.Contains(body, `data-pl-article-nav title="`+parentT) || strings.Contains(body, `data-pl-article-nav title="`+olderT) {
		t.Errorf("article 1: want next 3 (hidden 2 skipped), no previous, parent or older")
	}
	// A list state is kept in every navigation link.
	body = raGetOK(t, a(3)+"?view=flat")
	if !strings.Contains(body, raNav(a(1)+"?view=flat", prevT)) || !strings.Contains(body, raNav(a(4)+"?view=flat", newerT)) {
		t.Errorf("article 3 ?view=flat: the navigation drops the list state")
	}

	_, adminCookie := w0NewUser(t, true)
	body = raGetOK(t, a(3), adminCookie)
	if !strings.Contains(body, raNav(a(2), prevT)) {
		t.Errorf("admin article 3: want previous 2 (the hidden one)")
	}
	body = raGetOK(t, a(2), adminCookie)
	if !strings.Contains(body, `<span class="pl-badge pl-hidden-badge">hidden</span>`) || !strings.Contains(body, raNav(a(1), prevT)) {
		t.Errorf("admin article 2: want the hidden badge and previous 1")
	}
}

// TestReaderArticleExplicitListState: an article page whose URL gives a list state, even the
// default one (?view=threads, ?sort=activity), keeps a state in every article link it
// generates (list rows, thread and group navigation), at least ?view=, so following one (no
// script, a new tab) keeps the group list instead of turning into a deep link; a bare article
// URL's links stay bare (deep links).
func TestReaderArticleExplicitListState(t *testing.T) {
	group := rlGroup(t, "raexplicit", []rlArt{{num: 1}, {num: 2, parent: 1}, {num: 3}}, true)
	g := "/groups/" + group
	a := func(n int) string { return fmt.Sprintf("%s/articles/%d", g, n) }
	row := func(href string) string { return `<a class="pl-subject" href="` + href + `">` }
	const prevT, parentT, olderT, newerT = "Previous article in this thread", "The article this one replies to", "Older article in this group", "Newer article in this group"
	for _, q := range []string{"?view=threads", "?sort=activity", "?page=1"} {
		for _, path := range []string{a(2) + q, a(2) + q + "&pane=list", a(2) + q + "&pane=article"} {
			body := raGetOK(t, path)
			var want []string
			if !strings.Contains(path, "pane=article") {
				want = append(want, row(a(1)+"?view=threads"), row(a(3)+"?view=threads"))
			}
			if !strings.Contains(path, "pane=list") {
				want = append(want, raNav(a(1)+"?view=threads", prevT), raNav(a(1)+"?view=threads", parentT),
					raNav(a(1)+"?view=threads", olderT), raNav(a(3)+"?view=threads", newerT))
			}
			for _, w := range want {
				if !strings.Contains(body, w) {
					t.Errorf("%s lacks %s", path, w)
				}
			}
			for _, bare := range []string{row(a(1)), row(a(3)), `href="` + a(1) + `" data-pl-article-nav`, `href="` + a(3) + `" data-pl-article-nav`} {
				if strings.Contains(body, bare) {
					t.Errorf("%s has the bare link %s", path, bare)
				}
			}
		}
	}

	// The flat default of a group without thread index, given explicitly.
	flat := rlGroup(t, "raexplicitflat", []rlArt{{num: 1}, {num: 2}, {num: 3}}, false)
	gf := "/groups/" + flat
	body := raGetOK(t, gf+"/articles/2?view=flat")
	for _, w := range []string{row(gf + "/articles/1?view=flat"), row(gf + "/articles/3?view=flat"),
		raNav(gf+"/articles/1?view=flat", olderT), raNav(gf+"/articles/3?view=flat", newerT)} {
		if !strings.Contains(body, w) {
			t.Errorf("flat group ?view=flat lacks %s", w)
		}
	}

	// A bare article URL: the deep link's thread rows and the navigation stay bare.
	body = raGetOK(t, a(2))
	for _, w := range []string{row(a(1)), raNav(a(1), prevT), raNav(a(1), olderT), raNav(a(3), newerT)} {
		if !strings.Contains(body, w) {
			t.Errorf("bare article page lacks %s", w)
		}
	}
	if regexp.MustCompile(`href="` + regexp.QuoteMeta(g) + `/articles/\d+\?`).MatchString(body) {
		t.Errorf("bare article page has an article link with a list state")
	}
}

// TestReaderArticleForms: the reply, spam and admin forms keep today's actions, methods and
// field names; guests get none.
func TestReaderArticleForms(t *testing.T) {
	group := rlGroup(t, "raforms", []rlArt{{num: 1}, {num: 2, parent: 1, spam: 1}, {num: 3, hide: 1}}, true)
	g := "/groups/" + group
	mid := strings.NewReplacer("<", "&lt;", ">", "&gt;").Replace(rlMID(group, 2))

	if body := raGetOK(t, g+"/articles/2"); strings.Contains(body, `action="/SitePost"`) || strings.Contains(body, "/articles/2/spam") {
		t.Errorf("guest article page has the reply or spam form")
	}
	_, userCookie := w0NewUser(t, false)
	for _, path := range []string{g + "/articles/2", g + "/articles/2?pane=article", g + "/thread/1"} {
		body := raGetOK(t, path, userCookie)
		for _, want := range []string{
			`<form method="POST" action="/SitePost" class="pl-art-form">`,
			`<input type="hidden" name="newsgroup" value="` + group + `">`,
			`<input type="hidden" name="reply_to" value="2">`,
			`<input type="hidden" name="message_id" value="` + mid + `">`,
			`<form method="POST" action="` + g + `/articles/2/spam" class="pl-art-form">`,
			adfHideSpamCount(1),
		} {
			if !strings.Contains(body, want) {
				t.Errorf("user %s lacks %s", path, want)
			}
		}
		if strings.Contains(body, "/decrement-spam") || strings.Contains(body, "/articles/2/hide") || strings.Contains(body, "/unhide") {
			t.Errorf("user %s has an admin form", path)
		}
	}
	_, adminCookie := w0NewUser(t, true)
	body := raGetOK(t, g+"/articles/2", adminCookie)
	for _, want := range []string{
		`<form method="POST" action="` + g + `/articles/2/decrement-spam" class="pl-art-form">`,
		`<form method="POST" action="` + g + `/articles/2/hide" class="pl-art-form">`,
		adfHideHideCount(0),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("admin article 2 lacks %s", want)
		}
	}
	if strings.Contains(body, "/articles/2/unhide") {
		t.Errorf("admin article 2 (not hidden) has the unhide form")
	}
	body = raGetOK(t, g+"/articles/3", adminCookie)
	if !strings.Contains(body, `<form method="POST" action="`+g+`/articles/3/unhide" class="pl-art-form">`) {
		t.Errorf("admin hidden article 3 lacks the unhide form")
	}
}

// raBars returns the fact-and-action bars (<div class="pl-art-bar">...</div>) of body in page
// order, each up to its matching </div>; an unbalanced bar ends at the end of body.
func raBars(body string) []string {
	const open = `<div class="pl-art-bar">`
	var bars []string
	for rest := body; ; {
		i := strings.Index(rest, open)
		if i < 0 {
			return bars
		}
		rest = rest[i:]
		depth, j := 0, 0
		for j < len(rest) {
			switch {
			case strings.HasPrefix(rest[j:], "<div"):
				depth++
				j += len("<div")
			case strings.HasPrefix(rest[j:], "</div>"):
				depth--
				j += len("</div>")
			default:
				j++
			}
			if depth == 0 {
				break
			}
		}
		bars = append(bars, rest[:j])
		rest = rest[j:]
	}
}

// TestReaderArticleMetaBar: date, size and article number sit in one bar with the actions (the
// article page, its pane fragment and the whole-thread page), each fact labelled for screen
// readers; From stays outside the bar; guests get the bar with the facts and no form.
func TestReaderArticleMetaBar(t *testing.T) {
	group := rlGroup(t, "rabar", []rlArt{{num: 1}, {num: 2, parent: 1, spam: 1}}, true)
	g := "/groups/" + group
	facts := []string{
		`<dl class="pl-art-facts">`,
		`<dt class="visually-hidden">Date</dt><dd>`,
		`<dt class="visually-hidden">Size</dt><dd>3 lines, 100 bytes</dd>`,
		`<dt class="visually-hidden">Article</dt><dd><a href="` + g + `/articles/2">#2</a></dd>`,
	}
	_, userCookie := w0NewUser(t, false)
	_, adminCookie := w0NewUser(t, true)
	for _, path := range []string{g + "/articles/2", g + "/articles/2?pane=article", g + "/thread/1"} {
		for _, who := range []struct {
			name    string
			cookies []*http.Cookie
			forms   []string
		}{
			{"guest", nil, nil},
			{"user", []*http.Cookie{userCookie}, []string{`action="/SitePost"`, `action="` + g + `/articles/2/spam"`, adfHideSpamCount(1)}},
			{"admin", []*http.Cookie{adminCookie}, []string{`action="/SitePost"`, `action="` + g + `/articles/2/spam"`,
				`action="` + g + `/articles/2/decrement-spam"`, `action="` + g + `/articles/2/hide"`, adfHideHideCount(0)}},
		} {
			body := raGetOK(t, path, who.cookies...)
			var bar string
			for _, b := range raBars(body) { // the thread page has one bar per article
				if strings.Contains(b, `href="`+g+`/articles/2">#2</a>`) {
					bar = b
				}
			}
			if bar == "" {
				t.Errorf("%s %s: no bar of article 2: %.3000s", who.name, path, body)
				continue
			}
			if !strings.HasSuffix(bar, "</div>") {
				t.Errorf("%s %s: the bar of article 2 is not closed: %s", who.name, path, bar)
			}
			for _, want := range append(facts, who.forms...) {
				if !strings.Contains(bar, want) {
					t.Errorf("%s %s: the bar lacks %s: %s", who.name, path, want, bar)
				}
			}
			if strings.Contains(bar, "<dt>From</dt>") || strings.Contains(bar, "Poster 2") {
				t.Errorf("%s %s: From is in the bar: %s", who.name, path, bar)
			}
			if who.forms == nil && (strings.Contains(bar, "<form") || strings.Contains(bar, "pl-art-actions")) {
				t.Errorf("%s %s: the guest bar has actions: %s", who.name, path, bar)
			}
			if who.forms != nil && strings.Count(bar, `<div class="pl-art-actions" role="group" aria-label="Article actions">`) != 1 {
				t.Errorf("%s %s: the bar lacks the actions group: %s", who.name, path, bar)
			}
		}
	}
}

// TestReaderArticleActionReturn: after spam, hide, decrement-spam and unhide the browser goes
// back to the page of the Referer with the anchor #article-N, which names an element of that
// page: the article page with its list state (a list row), the whole-thread page with its page
// number (the article), the message-id page as the article page; foreign, cross-group and
// hostile Referers fall back to the group's reader.
func TestReaderArticleActionReturn(t *testing.T) {
	group := rlGroup(t, "rareturn", []rlArt{{num: 1}, {num: 2, parent: 1}, {num: 3, parent: 1}}, true)
	other := rlGroup(t, "rareturnother", []rlArt{{num: 1}}, true)
	g := "/groups/" + group
	post := func(action string, num int, referer string, cookie *http.Cookie) string {
		t.Helper()
		rec := w0Do(t, w0Req{Method: http.MethodPost, Path: fmt.Sprintf("%s/articles/%d/%s", g, num, action),
			Header: map[string]string{"Referer": referer}, Cookies: []*http.Cookie{cookie}})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("POST %s of %d (Referer %q) = %d, want 303", action, num, referer, rec.Code)
		}
		return rec.Header().Get("Location")
	}
	for _, tc := range []struct{ referer, want string }{
		{g + "/articles/3", g + "/articles/3#article-3"},
		{g + "/articles/3?view=flat&pane=article&x=1", g + "/articles/3?view=flat#article-3"},
		{g + "/articles/3?expand=all&open=1", g + "/articles/3?expand=all&open=1#article-3"},
		{"http://example.com" + g + "/articles/3?sort=subject", g + "/articles/3?sort=subject#article-3"},
		{g + "/message/" + url.PathEscape(rlMID(group, 3)) + "?view=flat", g + "/articles/3?view=flat#article-3"},
		{g + "/thread/1", g + "/thread/1#article-3"},
		{g + "/thread/1?page=2&sort=subject", g + "/thread/1?page=2#article-3"},
		{g + "/thread/1?page=1", g + "/thread/1#article-3"},
		{g + "/thread/1?page=-3", g + "/thread/1#article-3"},
		{g + "/thread/x?page=2", g + "#article-3"},
		{g + "/threads/1?open=1", g + "/threads/1?open=1#article-3"},
		{g + "/articles/3%0d%0aSet-Cookie:x", g + "#article-3"},
		{g + "/articles/99999999999999999999", g + "#article-3"},
		{"https://evil.example" + g + "/articles/3", g + "#article-3"},
		{"//evil.example" + g + "/thread/1", g + "#article-3"},
		{"/groups/" + other + "/articles/1?view=flat", g + "#article-3"},
	} {
		_, cookie := w0NewUser(t, false)
		if got := post("spam", 3, tc.referer, cookie); got != tc.want {
			t.Errorf("spam with Referer %q: Location %q, want %q", tc.referer, got, tc.want)
		}
	}
	// A fresh admin per post: a second spam flag by the same user goes back without an anchor.
	for _, action := range []string{"spam", "hide", "unhide", "decrement-spam"} {
		_, ck := w0NewUser(t, true)
		if got := post(action, 3, g+"/thread/1?page=1", ck); got != g+"/thread/1#article-3" {
			t.Errorf("admin %s from the whole-thread page: Location %q", action, got)
		}
		_, ck = w0NewUser(t, true)
		if got := post(action, 3, g+"/articles/3?view=flat", ck); got != g+"/articles/3?view=flat#article-3" {
			t.Errorf("admin %s from the article page: Location %q", action, got)
		}
	}
	_, adminCookie := w0NewUser(t, true)
	// The anchors name elements of the target pages, once each.
	for _, path := range []string{g + "/articles/3?view=flat", g + "/thread/1", g + "/articles/3"} {
		body := raGetOK(t, path, adminCookie)
		if strings.Count(body, `id="article-3"`) != 1 {
			t.Errorf("%s: want exactly one element id=\"article-3\", got %d", path, strings.Count(body, `id="article-3"`))
		}
	}
}

// TestReaderArticleCursorKey: the flat list's cursor key (cdate) is carried by ArticleHref, by
// the rows of an article page with a cursor and by its navigation links; a cursor without a
// valid key is not carried.
func TestReaderArticleCursorKey(t *testing.T) {
	ls := parseListState("g", url.Values{"cursor": {"7"}, "cdate": {"2026-10-02 11:12:13"}}, ListViewThreads)
	if got, want := ls.ArticleHref(5), "/groups/g/articles/5?cdate=2026-10-02+11%3A12%3A13&cursor=7&view=flat"; got != want {
		t.Errorf("ArticleHref = %q, want %q", got, want)
	}
	if got := parseListState("g", url.Values{"cursor": {"7"}, "cdate": {"bogus"}}, ListViewFlat).ArticleHref(5); got != "/groups/g/articles/5" {
		t.Errorf("ArticleHref with an invalid key = %q, want the bare URL", got)
	}

	group := rlGroup(t, "racdate", []rlArt{{num: 1}, {num: 2}, {num: 3}, {num: 4}}, false)
	g := "/groups/" + group
	key := url.QueryEscape(rlDateKey(t, group, 4))
	q := "?cdate=" + key + "&cursor=4"
	body := raGetOK(t, g+"/articles/2"+q)
	// The attribute form html/template writes: '&' as &amp;, '+' (the escaped space) as &#43;.
	esc := strings.NewReplacer("&", "&amp;", "+", "&#43;").Replace(q)
	if rlHas(body, 4) || !rlHas(body, 3) || !raSelected(body, 2) {
		t.Errorf("article 2 with the cursor at 4: want the page after 4 with row 2 selected")
	}
	for _, want := range []string{`href="` + g + `/articles/3` + esc + `"`, raNav(g+"/articles/1"+esc, "Older article in this group")} {
		if !strings.Contains(body, want) {
			t.Errorf("article 2 with a cursor lacks %s; its article links: %q", want,
				regexp.MustCompile(`href="[^"]*/articles/[13][^"]*"`).FindAllString(body, -1))
		}
	}
	body = raGetOK(t, g+"/articles/2?cursor=4&cdate=x")
	if regexp.MustCompile(`href="[^"]*(cursor|cdate)=`).MatchString(body) {
		t.Errorf("an invalid cursor key is carried into a link")
	}
}

// TestReaderArticleSectionRedirects: the section group, article and message-id URLs answer 301
// to the matching /groups/... URL (GET and HEAD) after the section and group checks; no other
// query key is carried; wrong sections and groups stay 404, a bad number 400; hostile
// message-ids stay one escaped path segment of this site.
func TestReaderArticleSectionRedirects(t *testing.T) {
	group := rlGroup(t, "rasection", []rlArt{{num: 1}}, true)
	outside := rlGroup(t, "rasectionout", []rlArt{{num: 1}}, true)
	inactive := w0NewGroup(t, false)
	section := lo2PagesSection(t)
	lo2PagesAssign(t, section.ID, group)
	lo2PagesAssign(t, section.ID, inactive)
	s := "/" + section.Name + "/"
	g := "/groups/" + group
	hostile := `<a"/../..//evil.example?x#y%2F@z>`

	for _, tc := range []struct{ path, want string }{
		{s + group + "/", g},
		{s + group + "/?page=3&cursor=2&view=flat", g},
		{s + group + "/articles/1", g + "/articles/1"},
		{s + group + "/articles/7?view=flat&open=1", g + "/articles/7"},
		{s + group + "/message/" + url.PathEscape(rlMID(group, 1)), g + "/message/" + url.PathEscape(rlMID(group, 1))},
		{s + group + "/message/" + url.PathEscape(hostile) + "?x=1", g + "/message/" + url.PathEscape(hostile)},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := w0Do(t, w0Req{Method: method, Path: tc.path})
			if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != tc.want {
				t.Errorf("%s %s = %d Location %q, want 301 to %q", method, tc.path, rec.Code, rec.Header().Get("Location"), tc.want)
			}
		}
	}
	// The hostile message-id redirect stays on this site and reaches the article route (404).
	rec := w0Do(t, w0Req{Path: s + group + "/message/" + url.PathEscape(hostile)})
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, g+"/message/") || strings.Contains(loc, "//evil") || safeRedirect(loc) != loc {
		t.Errorf("hostile message-id: Location %q leaves the site or the message-id segment", loc)
	} else if code, _, _ := rlGet(t, loc); code != http.StatusNotFound {
		t.Errorf("hostile message-id target %s = %d, want 404", loc, code)
	}
	// The redirect targets serve the reader.
	if body := raGetOK(t, g+"/message/"+url.PathEscape(rlMID(group, 1))); !raSelected(body, 1) {
		t.Errorf("message-id target does not show article 1")
	}

	for _, tc := range []struct {
		path string
		code int
	}{
		// An unknown section keeps the section middleware's answer (303 away from the site).
		{"/rasectionnope" + "/" + group + "/", http.StatusSeeOther},
		{"/rasectionnope" + "/" + group + "/articles/1", http.StatusSeeOther},
		{s + outside + "/", http.StatusNotFound},
		{s + outside + "/articles/1", http.StatusNotFound},
		{s + outside + "/message/" + url.PathEscape(rlMID(outside, 1)), http.StatusNotFound},
		{s + inactive + "/", http.StatusNotFound},
		{s + inactive + "/articles/1", http.StatusNotFound},
		{s + group + "/articles/x", http.StatusBadRequest},
		{s + group + "/articles/1x", http.StatusBadRequest},
	} {
		if rec := w0Do(t, w0Req{Path: tc.path}); rec.Code != tc.code {
			t.Errorf("GET %s = %d, want %d", tc.path, rec.Code, tc.code)
		}
	}
	_, adminCookie := w0NewUser(t, true)
	if rec := w0Do(t, w0Req{Path: s + inactive + "/articles/1", Cookies: []*http.Cookie{adminCookie}}); rec.Code != http.StatusMovedPermanently ||
		rec.Header().Get("Location") != "/groups/"+inactive+"/articles/1" {
		t.Errorf("admin, inactive group: %d %q, want 301", rec.Code, rec.Header().Get("Location"))
	}
	// The section list pages stay.
	if code, _, _ := rlGet(t, "/"+section.Name); code != http.StatusOK {
		t.Errorf("GET /%s = %d, want 200", section.Name, code)
	}
	if code, _, _ := rlGet(t, s); code != http.StatusOK {
		t.Errorf("GET %s = %d, want 200", s, code)
	}
}

// TestReaderArticleThreadPage: the whole-thread page pages its replies (ThreadMessages_perPage,
// the root first on page 1) with the pl-pager; its articles carry id="article-N"; a hidden root
// is 404 for guests and shown with its badge to admins; a root without a thread_cache row is
// shown alone; bad and missing roots answer the error page.
func TestReaderArticleThreadPage(t *testing.T) {
	replies := ThreadMessages_perPage + 3
	arts := []rlArt{{num: 1, subject: "ra whole thread"}}
	for i := 0; i < replies; i++ {
		arts = append(arts, rlArt{num: int64(i + 2), parent: 1})
	}
	group := rlGroup(t, "rathread", arts, true)
	g := "/groups/" + group
	tp := g + "/thread/1"

	body := raGetOK(t, tp)
	if strings.Count(body, `<article class="pl-art`) != ThreadMessages_perPage+1 || !strings.Contains(body, `id="article-1"`) ||
		!strings.Contains(body, fmt.Sprintf(`id="article-%d"`, ThreadMessages_perPage+1)) || strings.Contains(body, fmt.Sprintf(`id="article-%d"`, ThreadMessages_perPage+2)) {
		t.Errorf("page 1: want the root and %d replies", ThreadMessages_perPage)
	}
	if !strings.Contains(body, `<nav class="pl-pager" aria-label="Thread pages">`) || !strings.Contains(body, `href="`+tp+`?page=2" rel="next"`) ||
		!strings.Contains(body, fmt.Sprintf("%d total messages", replies+1)) || !strings.Contains(body, "<h1>ra whole thread") {
		t.Errorf("page 1: pager, total or heading missing: %.2000s", body)
	}
	body = raGetOK(t, tp+"?page=2")
	if strings.Count(body, `<article class="pl-art`) != 3 || strings.Contains(body, `id="article-1"`) || !strings.Contains(body, `href="`+tp+`" rel="prev"`) {
		t.Errorf("page 2: want the last 3 replies and a link back to page 1")
	}

	hidden := rlGroup(t, "rathreadhidden", []rlArt{{num: 1, hide: 1, subject: "ra hidden root"}, {num: 2, parent: 1}}, true)
	gh := "/groups/" + hidden
	if code, body, _ := rlGet(t, gh+"/thread/1"); code != http.StatusNotFound || strings.Contains(body, "ra hidden root") {
		t.Errorf("guest whole thread of a hidden root = %d, want 404 without its data", code)
	}
	_, adminCookie := w0NewUser(t, true)
	body = raGetOK(t, gh+"/thread/1", adminCookie)
	if !strings.Contains(body, "ra hidden root") || !strings.Contains(body, `<span class="pl-badge pl-hidden-badge">hidden</span>`) || !strings.Contains(body, `id="article-2"`) {
		t.Errorf("admin whole thread of a hidden root: want it with the badge and the reply")
	}

	lone := rlGroup(t, "rathreadlone", []rlArt{{num: 1, subject: "ra lone root"}}, false)
	body = raGetOK(t, "/groups/"+lone+"/thread/1")
	if !strings.Contains(body, "ra lone root") || strings.Count(body, `<article class="pl-art`) != 1 {
		t.Errorf("root without thread_cache row: want it alone")
	}
	for path, want := range map[string]int{g + "/thread/x": http.StatusBadRequest, g + "/thread/999": http.StatusNotFound} {
		if code, body, _ := rlGet(t, path); code != want || !strings.Contains(body, "<main") {
			t.Errorf("%s = %d, want %d with the error page", path, code, want)
		}
	}
}

// TestReaderArticleEscaping: hostile subject, From, message-id, headers and body (markup,
// quotes, a long line, control bytes, NUL) are escaped on the article page, in the article pane
// fragment, in the list and on the whole-thread page; quote depths and the signature get their
// classes.
func TestReaderArticleEscaping(t *testing.T) {
	group := rlGroup(t, "raxss", nil, false)
	groupDB, err := w0DB(t).GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	long := strings.Repeat("x", 20000)
	body := "plain line\n> quoted <b>bold</b>\n> > deeper\n>>>>> deepest\n" + long + "\nctl \x01\x1b nul \x00 end\n-- \nsig <script>alert(3)</script>\n"
	mid := `<ra-"><script>alert(2)</script>@test.invalid>`
	_, err = database.RetryableExec(groupDB.DB, `INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string,
			"references", bytes, lines, reply_count, path, headers_json, body_text, downloaded, spam, hide)
		 VALUES (1, ?, ?, ?, ?, 'Thu, 15 Oct 2026 10:00:00 +0000', '', 100, 9, 0, ?, ?, ?, 1, 0, 0)`,
		mid, `ra <script>alert(1)</script> "q" 'a' &amp; `+"\x01", `Evil <img src=x onerror=alert(4)> <evil@test.invalid>`,
		time.Now().Add(-time.Hour).UTC().Format("2006-01-02 15:04:05"), `"><script>alert(5)</script>`,
		"X-Hostile: <script>alert(6)</script>\r\n", body)
	groupDB.Return()
	if err != nil {
		t.Fatalf("insert hostile article: %v", err)
	}
	_, userCookie := w0NewUser(t, false)
	g := "/groups/" + group
	for _, path := range []string{g + "/articles/1", g + "/articles/1?pane=article", g + "/articles/1?pane=list", g + "/thread/1", g + "/message/" + url.PathEscape(mid)} {
		page := raGetOK(t, path, userCookie)
		for _, bad := range []string{"<script>alert", "<img src=x", "<b>bold", `"><script`, "\x00"} {
			if strings.Contains(page, bad) {
				t.Errorf("%s contains %q unescaped", path, bad)
			}
		}
		if path == g+"/articles/1?pane=list" {
			continue
		}
		for _, want := range []string{
			`<span class="pl-line q1">&gt; quoted &lt;b&gt;bold&lt;/b&gt;</span>`,
			`<span class="pl-line q2">&gt; &gt; deeper</span>`,
			`<span class="pl-line q4">&gt;&gt;&gt;&gt;&gt; deepest</span>`,
			`<span class="pl-line pl-sig">-- </span>`,
			`<span class="pl-line pl-sig">sig &lt;script&gt;alert(3)&lt;/script&gt;</span>`,
			long,
			"&lt;script&gt;alert(1)&lt;/script&gt;",
		} {
			if !strings.Contains(page, want) {
				t.Errorf("%s lacks %q", path, want[:min(len(want), 80)])
			}
		}
		if !strings.Contains(page, `name="message_id" value="&lt;ra-&#34;&gt;&lt;script&gt;alert(2)&lt;/script&gt;@test.invalid&gt;"`) {
			t.Errorf("%s: the message-id of the reply form is not escaped as an attribute value", path)
		}
	}
}

// TestReaderArticleNoWrites: the article views, their fragments and the whole-thread page
// write nothing to the group database (no tree cache rows, no counter changes).
func TestReaderArticleNoWrites(t *testing.T) {
	group := rlGroup(t, "ranowrite", []rlArt{{num: 1}, {num: 2, parent: 1, spam: 1}, {num: 3, parent: 2, hide: 1}, {num: 4}}, true)
	g := "/groups/" + group
	state := func() string {
		t.Helper()
		groupDB, err := w0DB(t).GetGroupDB(group)
		if err != nil {
			t.Fatalf("GetGroupDB: %v", err)
		}
		defer groupDB.Return()
		var trees, stats, rows, spam, hide, threads, cache int
		for _, q := range []struct {
			sql  string
			dest *int
		}{
			{"SELECT COUNT(*) FROM cached_trees", &trees}, {"SELECT COUNT(*) FROM tree_stats", &stats},
			{"SELECT COUNT(*) FROM articles", &rows}, {"SELECT COALESCE(SUM(spam), 0) FROM articles", &spam},
			{"SELECT COALESCE(SUM(hide), 0) FROM articles", &hide}, {"SELECT COUNT(*) FROM threads", &threads},
			{"SELECT COUNT(*) FROM thread_cache", &cache},
		} {
			if err := database.RetryableQueryRowScan(groupDB.DB, q.sql, nil, q.dest); err != nil {
				t.Fatalf("%s: %v", q.sql, err)
			}
		}
		return fmt.Sprint(trees, stats, rows, spam, hide, threads, cache)
	}
	before := state()
	_, adminCookie := w0NewUser(t, true)
	_, userCookie := w0NewUser(t, false)
	mid := url.PathEscape(rlMID(group, 2))
	for _, path := range []string{g + "/articles/2", g + "/articles/3", g + "/articles/2?pane=article", g + "/articles/2?pane=list",
		g + "/articles/2?view=flat", g + "/articles/2?expand=all", g + "/message/" + mid, g + "/message/" + mid + "?pane=article",
		g + "/thread/1", g + "/thread/1?page=2", g + "?pane=article"} {
		for _, cookies := range [][]*http.Cookie{nil, {userCookie}, {adminCookie}} {
			if code, _, _ := rlGet(t, path, cookies...); code != http.StatusOK && code != http.StatusNotFound {
				t.Fatalf("%s = %d", path, code)
			}
		}
	}
	if after := state(); after != before {
		t.Fatalf("article GETs wrote to the group database: %s -> %s", before, after)
	}
}
