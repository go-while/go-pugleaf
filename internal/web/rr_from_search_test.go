package web

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
)

// TestRRFromSearchMoreGroupsWithoutResults: a search that read only the first groups and found
// nothing says so.
func TestRRFromSearchMoreGroupsWithoutResults(t *testing.T) {
	rec := httptest.NewRecorder()
	c := NewTestContext(rec, httptest.NewRequest(http.MethodGet, "/search?from=a@example.org", nil))
	c.Request.RemoteAddr = "192.0.2.10:1234"
	w0Srv.renderPage(c, http.StatusOK, FromSearchPageData{
		TemplateData: w0Srv.getBaseTemplateData(c, "From search"),
		From:         "a@example.org", Allowed: true, Searched: true, MoreGroups: true, Page: 1,
	}, "search_from.html")
	body := rec.Body.String()
	if !strings.Contains(body, "No posts found") || !strings.Contains(body, "only the first ones (by name) were searched") {
		t.Errorf("status %d; want a page with no posts and the line about the first groups", rec.Code)
	}
}

var rr2ResultLink = regexp.MustCompile(`<a href="(/groups/[^"]+/message/[^"]*)">(rr2-[a-z]+)</a>`)

// TestRRFromSearchLinks: the result links open their article whatever is in the Message-ID.
func TestRRFromSearchLinks(t *testing.T) {
	db := w0DB(t)
	old, _ := db.GetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC)
	t.Cleanup(func() { _ = db.SetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC, old) })
	if err := db.SetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC, "true"); err != nil {
		t.Fatal(err)
	}
	const from = "rr2-links@example.org"
	arts := [][3]string{
		{"<rr2plain@x>", from, "rr2-plain"}, {"<rr2a/b@x>", from, "rr2-slash"}, {"<rr2q?y@x>", from, "rr2-question"},
		{"<rr2h#z@x>", from, "rr2-hash"}, {"<rr2p%41b@x>", from, "rr2-percent"}, {"<rr2c+d@x>", from, "rr2-plus"},
	}
	b := database.NewAuthorBloom()
	fromSearchGroup(t, b, arts, []int{1, 2, 3, 4, 5, 6}, "", `UPDATE articles SET path = 'p', headers_json = '', body_text = 'rr2 body'`)
	w0Srv.authorBloom.Store(b)
	t.Cleanup(func() { w0Srv.authorBloom.Store(nil) })
	page := w0Do(t, w0Req{Path: "/search", Form: url.Values{"from": {from}}}).Body.String()
	links := rr2ResultLink.FindAllStringSubmatch(page, -1)
	if len(links) != len(arts) {
		t.Fatalf("%d result links, want %d", len(links), len(arts))
	}
	for _, m := range links {
		target, _, _ := strings.Cut(html.UnescapeString(m[1]), "#") // a browser never sends the fragment
		if rec := w0Do(t, w0Req{Path: target}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), m[2]) {
			t.Errorf("%s: link %s answers %d without the article", m[2], target, rec.Code)
		}
	}
}
