package web

// Tests of the restyled site pages (plan web-redesign, wave 1 slice site-pages): every page
// renders inside the shell, /stats lost its static "System Features" block, the pagers keep
// their hrefs, and hostile group, hierarchy, section and search text stays escaped.
//
// Identifiers use the sitePages / TestSitePages prefix.

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

var sitePagesHrefRe = regexp.MustCompile(`href="(\?[^"]*)"`)

// sitePagesHrefs returns the hrefs of body that start with prefix, in document order.
func sitePagesHrefs(body, prefix string) []string {
	var out []string
	for _, m := range sitePagesHrefRe.FindAllStringSubmatch(body, -1) {
		if strings.HasPrefix(m[1], prefix) {
			out = append(out, m[1])
		}
	}
	return out
}

// sitePagesCheckShell fails unless body is a complete page inside the shell without emoji.
func sitePagesCheckShell(t *testing.T, path, body string) {
	t.Helper()
	for _, want := range []string{`<header class="pl-header"`, `<main id="main"`, `<footer class="pl-footer"`, "</html>"} {
		if !strings.Contains(body, want) {
			t.Errorf("GET %s: page lacks %s", path, want)
		}
	}
	for _, gone := range []string{"🚀", "❤", "javascript:"} {
		if strings.Contains(body, gone) {
			t.Errorf("GET %s: page contains %q", path, gone)
		}
	}
}

// sitePagesSection creates a section with the given display name and refreshes the router's
// sections cache.
func sitePagesSection(t *testing.T, display, description string) *models.Section {
	t.Helper()
	section := &models.Section{
		Name:        fmt.Sprintf("sitepagessec%d", w0Seq.Add(1)),
		DisplayName: display,
		Description: description,
		CreatedAt:   time.Now(),
	}
	if err := w0DB(t).CreateSection(section); err != nil {
		t.Fatalf("CreateSection: %v", err)
	}
	w0Srv.loadSectionsCache()
	return section
}

// sitePagesExec renders base.html with the page files and data, like renderPage.
func sitePagesExec(t *testing.T, data any, files ...string) string {
	t.Helper()
	tmpl, err := loadTemplates("site-pages-"+files[0], nil, append([]string{"base.html"}, files...)...)
	if err != nil {
		t.Fatalf("loadTemplates %v: %v", files, err)
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "base.html", data); err != nil {
		t.Fatalf("ExecuteTemplate %v: %v", files, err)
	}
	return buf.String()
}

// TestSitePagesRenderInShell: each page of the slice answers 200 inside the shell.
func TestSitePagesRenderInShell(t *testing.T) {
	group := w0NewGroup(t, true)
	section := sitePagesSection(t, "Site pages", "Groups of the site pages test")
	lo2PagesAssign(t, section.ID, group)
	hier := database.ExtractHierarchyFromGroupName(group)

	for _, path := range []string{
		"/",
		"/groups",
		"/hierarchies",
		"/hierarchies?sort=name",
		"/hierarchy-groups/" + hier,
		"/hierarchy-groups/" + hier + "?sort=name",
		"/hierarchy/" + hier,
		"/sections",
		"/" + section.Name,
		"/" + section.Name + "?sort=name",
		"/groups?q=" + url.QueryEscape(group),
		"/groups?q=sitepagesnothingmatches",
		"/SiteHelp",
		"/SiteNews",
		"/SiteMemory",
		"/stats",
	} {
		rec := w0Do(t, w0Req{Path: path})
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", path, rec.Code)
			continue
		}
		sitePagesCheckShell(t, path, rec.Body.String())
	}

	body := w0Do(t, w0Req{Path: "/" + section.Name}).Body.String()
	if !strings.Contains(body, `href="/groups/`+group+`/threads"`) {
		t.Errorf("section page does not list its group %s", group)
	}

	// The error page renders inside the shell as well.
	rec := w0Do(t, w0Req{Path: "/static"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /static: status %d, want 404", rec.Code)
	}
	sitePagesCheckShell(t, "/static", rec.Body.String())
	if !strings.Contains(rec.Body.String(), "Section not found") {
		t.Errorf("GET /static: error page lacks its message: %.600q", rec.Body.String())
	}
}

// TestSitePagesStatsWithoutFeatureBlock: /stats keeps its figures and lost the static
// "System Features" / "System Management" text.
func TestSitePagesStatsWithoutFeatureBlock(t *testing.T) {
	rec := w0Do(t, w0Req{Path: "/stats"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /stats: status %d", rec.Code)
	}
	body := rec.Body.String()
	for _, gone := range []string{"System Features", "System Management", "All systems operational", "System is ready for article import"} {
		if strings.Contains(body, gone) {
			t.Errorf("/stats still contains %q", gone)
		}
	}
	for _, want := range []string{"Most active groups", "Articles", "Web API"} {
		if !strings.Contains(body, want) {
			t.Errorf("/stats lacks %q", want)
		}
	}
}

// TestSitePagesPaginationHrefs: the shared pager emits exactly the ?page= links the old one
// did (First, Previous, Next, Last; disabled ones are not links).
func TestSitePagesPaginationHrefs(t *testing.T) {
	bound := maxOffsetArticles/128 + 1
	for _, tt := range []struct {
		p    *models.PaginationInfo
		want []string
	}{
		{models.NewPaginationInfo(3, 25, 250), []string{"?page=1", "?page=2", "?page=4", "?page=10"}},
		{models.NewPaginationInfo(1, 25, 250), []string{"?page=2", "?page=10"}},
		{models.NewPaginationInfo(10, 25, 250), []string{"?page=1", "?page=9"}},
		{models.NewPaginationInfo(1, 25, 10), nil},
		{models.NewPaginationInfo(1, 128, 5000*128, maxOffsetArticles), []string{"?page=2", fmt.Sprintf("?page=%d", bound)}},
	} {
		body := fuPaginationRender(t, tt.p)
		if got := sitePagesHrefs(body, "?"); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("page %d of %d: hrefs %q, want %q", tt.p.CurrentPage, tt.p.TotalPages, got, tt.want)
		}
		if tt.p.HasPrev != strings.Contains(body, `aria-label="Previous"`) || tt.p.HasNext != strings.Contains(body, `aria-label="Next"`) {
			t.Errorf("page %d of %d: Previous/Next labels do not follow HasPrev/HasNext: %s", tt.p.CurrentPage, tt.p.TotalPages, body)
		}
	}
}

// TestSitePagesOwnPagerHrefs: the hierarchy tree and the group search results keep the hrefs
// of their own pagers (sort and query carried along).
func TestSitePagesOwnPagerHrefs(t *testing.T) {
	tree := HierarchyTreePageData{
		TemplateData:   TemplateData{Title: "Hierarchy: comp"},
		HierarchyName:  "comp",
		CurrentPath:    "comp",
		ParentPath:     "/hierarchies",
		Breadcrumbs:    []HierarchyBreadcrumb{{Name: "comp", Path: "/hierarchy/comp", IsLast: true}},
		SubHierarchies: []HierarchyNode{{Name: "lang", FullPath: "comp.lang", GroupCount: 3}},
		TotalSubItems:  1000,
		SortBy:         "name",
		Pagination:     models.NewPaginationInfo(2, 384, 1000),
	}
	body := sitePagesExec(t, tree, "hierarchy_tree.html", "pagination.html")
	want := []string{"?page=1&sort=name", "?page=1&sort=name", "?page=3&sort=name", "?page=3&sort=name"}
	if got := sitePagesHrefs(body, "?page="); !reflect.DeepEqual(got, want) {
		t.Errorf("hierarchy tree pager hrefs %q, want %q", got, want)
	}
	if !strings.Contains(body, `href="/hierarchy/comp/lang"`) {
		t.Error("hierarchy tree lacks the sub-hierarchy link /hierarchy/comp/lang")
	}
	tree.SortBy = "activity"
	body = sitePagesExec(t, tree, "hierarchy_tree.html", "pagination.html")
	want = []string{"?page=1", "?page=1", "?page=3", "?page=3"}
	if got := sitePagesHrefs(body, "?page="); !reflect.DeepEqual(got, want) {
		t.Errorf("hierarchy tree pager hrefs (default sort) %q, want %q", got, want)
	}

	search := GroupsPageData{
		TemplateData: TemplateData{Title: "Groups matching a b&c"},
		Query:        `a b&c"<x>`,
		Groups:       []*models.Newsgroup{{Name: "comp.lang.go", MessageCount: 7}},
		GroupCount:   150,
		Pagination:   models.NewPaginationInfo(2, 50, 150),
	}
	body = sitePagesExec(t, search, "groups.html", "pagination.html")
	first, last := "?q=a%20b%26c%22%3cx%3e&page=1", "?q=a%20b%26c%22%3cx%3e&page=3"
	want = []string{first, first, last, last, first, first, last, last} // above and below the list
	if got := sitePagesHrefs(body, "?q="); !reflect.DeepEqual(got, want) {
		t.Errorf("group search pager hrefs %q, want %q", got, want)
	}
	if got := sitePagesHrefs(body, "?page="); len(got) != 0 {
		t.Errorf("group search pager has links without q: %q", got)
	}
	if !strings.Contains(body, `href="/groups/comp.lang.go/threads"`) {
		t.Error("search results lack the group link /groups/comp.lang.go/threads")
	}
}

// TestSitePagesEscaping: a hostile group name, hierarchy name, section name and search query
// are shown escaped, never as markup.
func TestSitePagesEscaping(t *testing.T) {
	const evil = `"<b>x`
	const evilEsc = `&#34;&lt;b&gt;x`

	// A group whose name and description carry markup, found by the group search.
	group := w0Name("w0grp") + evil
	if _, err := database.RetryableExec(w0DB(t).GetMainDB(),
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (?, ?, 0, 0, 1, ?)",
		group, "desc <i>d", database.ExtractHierarchyFromGroupName(group)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := database.RetryableExec(w0TestDB.GetMainDB(), "DELETE FROM newsgroups WHERE name = ?", group); err != nil {
			t.Errorf("cleanup: delete %q: %v", group, err)
		}
	})
	w0Srv.groupSearch.invalidate()
	path := "/groups?" + url.Values{"q": {group}}.Encode()
	rec := w0Do(t, w0Req{Path: path})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status %d", path, rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "desc &lt;i&gt;d") {
		t.Errorf("search did not list the hostile group (escaped description missing): %.1500q", body)
	}
	for _, raw := range []string{evil, "<b>x", "<i>d"} {
		if strings.Contains(body, raw) {
			t.Errorf("search page contains raw %q", raw)
		}
	}
	if !strings.Contains(body, evilEsc) {
		t.Errorf("search page lacks the escaped name %q", evilEsc)
	}

	// Hierarchy names come from the URL.
	for _, p := range []string{"/hierarchy-groups/", "/hierarchy/"} {
		path := p + url.PathEscape(evil)
		rec := w0Do(t, w0Req{Path: path})
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", path, rec.Code)
			continue
		}
		body := rec.Body.String()
		if strings.Contains(body, "<b>x") {
			t.Errorf("GET %s: page contains raw markup of the hierarchy name", path)
		}
		if !strings.Contains(body, evilEsc) {
			t.Errorf("GET %s: page lacks the escaped hierarchy name %q", path, evilEsc)
		}
	}

	// A section display name and description with markup.
	section := sitePagesSection(t, "Sec "+evil, "about <i>d")
	for _, path := range []string{"/" + section.Name, "/sections"} {
		rec := w0Do(t, w0Req{Path: path})
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: status %d, want 200", path, rec.Code)
			continue
		}
		body := rec.Body.String()
		for _, raw := range []string{"<b>x", "<i>d"} {
			if strings.Contains(body, raw) {
				t.Errorf("GET %s: page contains raw %q", path, raw)
			}
		}
		if !strings.Contains(body, "Sec "+evilEsc) {
			t.Errorf("GET %s: page lacks the escaped section name", path)
		}
	}
}
