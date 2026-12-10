package web

// Tests of the page shell (plan web-redesign, wave 0): header, footer, sidebar modes, favorites
// in the sidebar, the logo and the helpers of web_shell.go.
//
// Identifiers use the shell / TestShell prefix.

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

// shellPart returns the text between the first open and the following close of body, or "".
func shellPart(body, open, close string) string {
	i := strings.Index(body, open)
	if i < 0 {
		return ""
	}
	j := strings.Index(body[i:], close)
	if j < 0 {
		return ""
	}
	return body[i : i+j]
}

// shellGroupID returns the newsgroups.id of name.
func shellGroupID(t *testing.T, name string) int64 {
	t.Helper()
	g, err := w0DB(t).MainDBGetNewsgroup(name)
	if err != nil || g == nil {
		t.Fatalf("MainDBGetNewsgroup %s: %v %v", name, g, err)
	}
	return int64(g.ID)
}

// TestShellHeaderFooter: the header carries the pug logo and no RockSolid tagline or rocket,
// the title ends in "· go-pugleaf", the footer links /SiteMemory quietly and the shell's static
// files carry ?v=.
func TestShellHeaderFooter(t *testing.T) {
	rec := w0Do(t, w0Req{Path: "/"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: status %d", rec.Code)
	}
	body := rec.Body.String()
	header := shellPart(body, "<header", "</header>")
	title := shellPart(body, "<title>", "</title>")
	footer := shellPart(body, "<footer", "</footer>")
	if header == "" || title == "" || footer == "" {
		t.Fatalf("page lacks header, title or footer: %.400q", body)
	}
	if !strings.Contains(header, `src="/static/logos/pug.svg"`) {
		t.Error("header lacks the pug logo")
	}
	for _, gone := range []string{"RockSolid", "Retro Guy", "🚀", "RetroBBS"} {
		if strings.Contains(header, gone) || strings.Contains(title, gone) {
			t.Errorf("header or title still contains %q", gone)
		}
	}
	if !strings.HasSuffix(title, "· go-pugleaf") {
		t.Errorf("title %q does not end in '· go-pugleaf'", title)
	}
	if !strings.Contains(footer, `href="/SiteMemory"`) {
		t.Error("footer lacks the /SiteMemory link")
	}
	for _, gone := range []string{"Built with", "icons.html", "RockSolid"} {
		if strings.Contains(footer, gone) {
			t.Errorf("footer still contains %q", gone)
		}
	}
	for _, want := range []string{`/static/css/pugleaf.css?v=test`, `/static/js/theme-init.js?v=test`, `/static/js/pugleaf.js?v=test`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	for _, gone := range []string{"document.write", "theme-rocksolid", "theme-bootstrap.css"} {
		if strings.Contains(body, gone) {
			t.Errorf("page still contains %q", gone)
		}
	}
	if !strings.Contains(header, `href="/login?redirect=%2f"`) {
		t.Errorf("guest header lacks the login link back to this page: %.600q", header)
	}
	rec = w0Do(t, w0Req{Path: "/login?redirect=%2Fgroups"})
	if header = shellPart(rec.Body.String(), "<header", "</header>"); !strings.Contains(header, `href="/login"`) || strings.Contains(header, "redirect=") {
		t.Errorf("login page header carries a return link: %.600q", header)
	}
}

// TestShellAdminNav: the admin sidebar shows on admin pages only, with the current section marked.
func TestShellAdminNav(t *testing.T) {
	_, admin := w0NewUser(t, true)
	rec := w0Do(t, w0Req{Path: "/admin?tab=users", Cookies: []*http.Cookie{admin}})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin?tab=users: status %d", rec.Code)
	}
	side := shellPart(rec.Body.String(), `<aside class="pl-sidebar"`, "</aside>")
	if !strings.Contains(side, `id="pl-side-admin"`) || !strings.Contains(side, `href="/admin/peers"`) {
		t.Fatalf("admin page lacks the admin sidebar: %.600q", side)
	}
	if !strings.Contains(side, `href="/admin?tab=users" class="active" aria-current="page"`) {
		t.Error("users section is not marked current")
	}
	if strings.Count(side, `aria-current="page"`) != 1 {
		t.Errorf("%d current admin sections, want 1", strings.Count(side, `aria-current="page"`))
	}
	if strings.Contains(side, `id="pl-side-favs"`) {
		t.Error("admin page shows the reader favorites")
	}

	rec = w0Do(t, w0Req{Path: "/", Cookies: []*http.Cookie{admin}})
	side = shellPart(rec.Body.String(), `<aside class="pl-sidebar"`, "</aside>")
	if strings.Contains(side, `id="pl-side-admin"`) {
		t.Error("reader page shows the admin sidebar")
	}
	if !strings.Contains(side, `id="pl-side-favs"`) || !strings.Contains(side, `id="pl-side-tree"`) {
		t.Errorf("reader page lacks favorites or the newsgroups tree: %.600q", side)
	}
}

// TestShellFavorites: a user's favorites are listed in their order, an inactive favorite only
// for admins; guests get the empty list favorites.js fills.
func TestShellFavorites(t *testing.T) {
	db := w0DB(t)
	user, cookie := w0NewUser(t, false)
	first, second, gone := w0NewGroup(t, true), w0NewGroup(t, true), w0NewGroup(t, false)
	for _, g := range []string{second, first, gone} {
		if err := db.AddFavoriteGroup(user.ID, shellGroupID(t, g)); err != nil {
			t.Fatalf("AddFavoriteGroup %s: %v", g, err)
		}
	}
	rec := w0Do(t, w0Req{Path: "/", Cookies: []*http.Cookie{cookie}})
	favs := shellPart(rec.Body.String(), `id="pl-user-favs"`, "</ul>")
	i, j := strings.Index(favs, `href="/groups/`+second+`"`), strings.Index(favs, `href="/groups/`+first+`"`)
	if i < 0 || j < 0 || i > j {
		t.Errorf("favorites not listed in their order (%d, %d): %.600q", i, j, favs)
	}
	if strings.Contains(favs, gone) {
		t.Error("inactive favorite shown to a non-admin")
	}
	if strings.Contains(rec.Body.String(), `id="pl-guest-favs"`) {
		t.Error("logged-in page has the guest favorites list")
	}

	admin, adminCookie := w0NewUser(t, true)
	if err := db.AddFavoriteGroup(admin.ID, shellGroupID(t, gone)); err != nil {
		t.Fatal(err)
	}
	rec = w0Do(t, w0Req{Path: "/", Cookies: []*http.Cookie{adminCookie}})
	if !strings.Contains(shellPart(rec.Body.String(), `id="pl-user-favs"`, "</ul>"), gone) {
		t.Error("inactive favorite not shown to an admin")
	}

	rec = w0Do(t, w0Req{Path: "/"})
	if !strings.Contains(rec.Body.String(), `id="pl-guest-favs" hidden`) {
		t.Error("guest page lacks the hidden guest favorites list")
	}
}

// TestShellLogo: the logo is served as an SVG image.
func TestShellLogo(t *testing.T) {
	rec := w0Do(t, w0Req{Path: "/static/logos/pug.svg"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET pug.svg: status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
		t.Errorf("pug.svg Content-Type %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "<svg") {
		t.Error("pug.svg is not an SVG")
	}
}

// TestShellHelpers: group names from the URL, their hierarchy ancestors and the admin nav marks.
func TestShellHelpers(t *testing.T) {
	for path, want := range map[string]string{
		"/groups/comp.lang.go":        "comp.lang.go",
		"/groups/comp.lang.go/":       "comp.lang.go",
		"/groups/alt.c++/articles/12": "alt.c++",
		"/groups/a\"b<c/threads":      "",
		"/groups/":                    "",
		"/groupsx/a":                  "",
		"/hierarchy/comp":             "",
		"/groups/" + strings.Repeat("a", maxShellGroupName+1): "",
	} {
		if got := shellGroupFromPath(path); got != want {
			t.Errorf("shellGroupFromPath(%q) = %q, want %q", path, got, want)
		}
	}

	var hrefs []string
	for _, it := range groupAncestors("a.b.c.d.e.f") {
		hrefs = append(hrefs, it.Href)
	}
	want := []string{"/hierarchy/a", "/hierarchy/a/b", "/hierarchy/a/b/c", "/hierarchy/a/b/c/d"}
	if !reflect.DeepEqual(hrefs, want) {
		t.Errorf("groupAncestors = %v, want %v", hrefs, want)
	}
	if got := groupAncestors("misc"); len(got) != 0 {
		t.Errorf("groupAncestors(misc) = %v, want none", got)
	}

	active := func(items []ShellNavItem) []string {
		var a []string
		for _, it := range items {
			if it.Active {
				a = append(a, it.Href)
			}
		}
		return a
	}
	for _, tc := range []struct {
		path, tab string
		want      []string
	}{
		{"/admin", "", []string{"/admin?tab=settings"}},
		{"/admin", "crons", []string{"/admin?tab=crons"}},
		{"/admin/peers", "", []string{"/admin/peers"}},
		{"/admin/peers/stats", "users", []string{"/admin/peers/stats"}},
		{"/admin/cronjobs/viewlog/1", "", nil},
	} {
		if got := active(adminNav(tc.path, tc.tab)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("adminNav(%q, %q) active = %v, want %v", tc.path, tc.tab, got, tc.want)
		}
	}
}

// TestShellShadowedSectionNotLinked: a section created before its name became a built-in path
// ("nav", "favorites") is not linked from the navigation, where it could only 404.
func TestShellShadowedSectionNotLinked(t *testing.T) {
	db := w0DB(t)
	if err := db.InsertSection(&models.Section{Name: "nav", DisplayName: "Shadowed nav", ShowInHeader: true}); err != nil {
		t.Fatalf("InsertSection nav: %v", err)
	}
	t.Cleanup(func() {
		if sec, err := db.GetSectionByName("nav"); err == nil && sec != nil {
			if err := db.DeleteSection(sec.ID); err != nil {
				t.Errorf("DeleteSection nav: %v", err)
			}
		}
	})
	// an old nested URL of the shadowed section is not served either (its breadcrumb would
	// link the dead /nav root)
	navSec, err := db.GetSectionByName("nav")
	if err != nil || navSec == nil {
		t.Fatalf("GetSectionByName nav: %v %v", navSec, err)
	}
	group := w0NewGroup(t, true)
	if err := db.CreateSectionGroup(&models.SectionGroup{SectionID: navSec.ID, NewsgroupName: group}); err != nil {
		t.Fatalf("CreateSectionGroup: %v", err)
	}
	for _, path := range []string{"/nav/" + group + "/", "/nav/" + group + "/articles/1", "/nav/" + group + "/tree/1"} {
		// the section's own 404, not a later one (no group DB exists for the group)
		rec := w0Do(t, w0Req{Path: path})
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Section not found") {
			t.Errorf("GET %s: status %d, 'Section not found' shown: %t", path, rec.Code, strings.Contains(rec.Body.String(), "Section not found"))
		}
	}

	plain := strings.ReplaceAll(w0Name("shellsec"), ".", "")
	if err := db.InsertSection(&models.Section{Name: plain, DisplayName: "Plain section", ShowInHeader: true}); err != nil {
		t.Fatalf("InsertSection %s: %v", plain, err)
	}
	t.Cleanup(func() {
		if sec, err := db.GetSectionByName(plain); err == nil && sec != nil {
			if err := db.DeleteSection(sec.ID); err != nil {
				t.Errorf("DeleteSection %s: %v", plain, err)
			}
		}
		w0Srv.refreshSectionsCache()
	})
	w0Srv.refreshSectionsCache()
	// the home page, a section page (which used to pass its own section list) and the
	// sections directory (which lists every section)
	for _, path := range []string{"/", "/" + plain, "/sections"} {
		rec := w0Do(t, w0Req{Path: path})
		body := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d", path, rec.Code)
		}
		if strings.Contains(body, `href="/nav"`) || strings.Contains(body, "Shadowed nav") {
			t.Errorf("GET %s: navigation links the shadowed section nav", path)
		}
		if !strings.Contains(body, `href="/`+plain+`"`) {
			t.Errorf("GET %s: navigation lacks the plain section %s", path, plain)
		}
	}
}
