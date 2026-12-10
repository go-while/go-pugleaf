package web

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// adfPageHrefRe matches a link that carries a page number.
var adfPageHrefRe = regexp.MustCompile(`href="[^"]*[?&;]page=`)

// adfPageGet serves path and fails the test unless it answers 200; it returns the body.
func adfPageGet(t *testing.T, path string) string {
	t.Helper()
	rec := w0Do(t, w0Req{Path: path})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", path, rec.Code)
	}
	return rec.Body.String()
}

// adfPageSectionRedirect serves a section group URL and fails unless it answers 301 to the
// group's reader URL without any query (decision 1: the section group page is gone).
func adfPageSectionRedirect(t *testing.T, path, group string) {
	t.Helper()
	rec := w0Do(t, w0Req{Path: path})
	if want := "/groups/" + group; rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != want {
		t.Errorf("GET %s = %d Location %q, want 301 to %s", path, rec.Code, rec.Header().Get("Location"), want)
	}
}

// TestAdfPageGroupPastEnd: a page past the real end must not label page 1's rows as that page
// (FU:E17) and must not fail. The section group page redirects to the reader (no page number
// is carried over). The reader's flat view (a group without thread index) has no page numbers:
// ?page=50 is ignored, the newest page is served and no page link is offered. The reader's
// threads view answers an empty page past the end with a note and links back (first and
// previous page), and no next page.
func TestAdfPageGroupPastEnd(t *testing.T) {
	// A 3-page group by count, holding a single real article: OFFSET 49*128-1 has no row.
	group := fuPaginationBigGroup(t, 3*LIMIT_groupPage)
	section := lo2PagesSection(t)
	lo2PagesAssign(t, section.ID, group)

	adfPageSectionRedirect(t, "/"+section.Name+"/"+group+"/?page=50", group)

	flatPath := "/groups/" + group + "?page=50"
	body := adfPageGet(t, flatPath)
	if !strings.Contains(body, "fuPagination article") || !strings.Contains(body, `id="article-1"`) {
		t.Errorf("%s: the newest page was not served: %.2000s", flatPath, body)
	}
	if adfPageHrefRe.MatchString(body) || strings.Contains(body, "Page 50") {
		t.Errorf("%s: the flat view links or labels a page number: %.2000s", flatPath, body)
	}

	threaded := rlGroup(t, "adfpagethreads", []rlArt{{num: 1}, {num: 2}, {num: 3}}, true)
	base := "/groups/" + threaded
	body = adfPageGet(t, base+"?page=50")
	if !strings.Contains(body, "There are no threads on page 50.") {
		t.Errorf("threads view past the end lacks the empty note: %.2000s", body)
	}
	for _, id := range []string{`id="article-1"`, `id="article-2"`, `id="article-3"`} {
		if strings.Contains(body, id) {
			t.Errorf("threads view past the end shows page 1's row %s", id)
		}
	}
	if !strings.Contains(body, `href="`+base+`" data-pl-list-nav>`) || !strings.Contains(body, `href="`+base+`?page=49" rel="prev"`) {
		t.Errorf("threads view past the end lacks its first/previous links: %.3000s", body)
	}
	if strings.Contains(body, `rel="next"`) || strings.Contains(body, "page=51") {
		t.Errorf("threads view past the end links a next page")
	}
	// Page 1 of the same group holds every thread and links no next page.
	body = adfPageGet(t, base)
	if !strings.Contains(body, `id="article-3"`) || strings.Contains(body, `rel="next"`) {
		t.Errorf("threads view page 1: want all three threads and no next link: %.2000s", body)
	}
}

// TestAdfPageCursorNoNeighbourLinks: a cursor view has no page number, so it must not link
// pages as ?page=0 or ?page=1 (both serve page 1) - D15 suppresses them (FU:E12). The section
// group page redirects to the reader without the cursor; the reader's flat view links no page
// numbers at all and, for a cursor without its date key (an old link), starts at the newest
// page without echoing it.
func TestAdfPageCursorNoNeighbourLinks(t *testing.T) {
	group := fuPaginationBigGroup(t, 3*LIMIT_groupPage)
	section := lo2PagesSection(t)
	lo2PagesAssign(t, section.ID, group)

	adfPageSectionRedirect(t, "/"+section.Name+"/"+group+"/?cursor=2", group)

	flatPath := "/groups/" + group + "?cursor=2"
	body := adfPageGet(t, flatPath)
	if !strings.Contains(body, "fuPagination article") {
		t.Errorf("%s: the article was not served: %.2000s", flatPath, body)
	}
	if adfPageHrefRe.MatchString(body) || regexp.MustCompile(`href="[^"]*cursor=2`).MatchString(body) {
		t.Errorf("%s: the flat view links a page number or echoes the unknown cursor: %.2000s", flatPath, body)
	}
}

// TestAdfPageThreadClamp: an out-of-range ?page= of a two-page thread is clamped to page 2 and
// that page is fetched again, so it carries its replies and its navigation (FU:E14).
func TestAdfPageThreadClamp(t *testing.T) {
	const replies = 60 // page 1: root + 50 replies, page 2: 10 replies (article_num 52..61)
	group := fuPaginationThread(t, replies)
	body := adfPageGet(t, "/groups/"+group+"/thread/1?page=9")

	if !strings.Contains(body, "Page 2 of 2") {
		t.Errorf("?page=9 is not rendered as page 2 of 2: %.2000s", body)
	}
	// Every rendered message is one <article id="article-<num>">.
	if got := strings.Count(body, `<article class="pl-art`); got != 10 {
		t.Errorf("?page=9 rendered %d messages, want the 10 replies of page 2", got)
	}
	for num := ThreadMessages_perPage + 2; num <= replies+1; num++ {
		if !strings.Contains(body, fmt.Sprintf(`id="article-%d"`, num)) {
			t.Errorf("?page=9 does not hold reply #%d of page 2", num)
		}
	}
	if strings.Contains(body, `id="article-2"`) {
		t.Errorf("?page=9 holds reply #2, which belongs to page 1")
	}
	// The navigation is present and leads back to page 1 (and its previous page, page 1).
	if first := `href="/groups/` + group + `/thread/1"`; !strings.Contains(body, first) {
		t.Errorf("?page=9 has no navigation back to page 1 (%s): %.2000s", first, body)
	}
}
