package web

// Tests of the restyled admin pages (plan web-redesign, slice admin-reskin): every admin tab and
// the peers pages render inside the shell with the admin sidebar, the old nav-tabs row is gone,
// the forms keep their actions, input names and inline scripts, and non-admins are still sent away.

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// adminPagesTabs are the tabs of /admin?tab= with the id of the section each one renders.
var adminPagesTabs = []struct{ tab, id string }{
	{"settings", "settings"},
	{"providers", "providers"},
	{"newsgroups", "newsgroups"},
	{"sections", "sections"},
	{"sitenews", "sitenews"},
	{"users", "users"},
	{"spam", "spam"},
	{"apitokens", "apitokens"},
	{"nntpusers", "nntpusers"},
	{"aimodels", "aimodels"},
	{"stats", "stats"},
	{"crons", "crons"},
	{"postqueue", "postqueue"},
}

// adminPagesGet renders path as the user of cookie and returns the body; it fails unless 200.
func adminPagesGet(t *testing.T, cookie *http.Cookie, path string) string {
	t.Helper()
	rec := w0Do(t, w0Req{Path: path, Cookies: []*http.Cookie{cookie}})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", path, rec.Code)
	}
	return rec.Body.String()
}

// adminPagesShell checks that body is a whole page of the shell with the admin sidebar and that
// the main part has a page head with a level-one heading.
func adminPagesShell(t *testing.T, path, body string) {
	t.Helper()
	if !strings.Contains(body, "</html>") {
		t.Errorf("%s: page is not complete", path)
	}
	side := shellPart(body, `<aside class="pl-sidebar"`, "</aside>")
	if !strings.Contains(side, `id="pl-side-admin"`) || !strings.Contains(side, `href="/admin/peers/stats"`) {
		t.Errorf("%s: page lacks the admin sidebar: %.400q", path, side)
	}
	if strings.Contains(side, `id="pl-side-favs"`) {
		t.Errorf("%s: admin page shows the reader sidebar", path)
	}
	if strings.Count(side, `aria-current="page"`) != 1 {
		t.Errorf("%s: %d current admin sections in the sidebar, want 1", path, strings.Count(side, `aria-current="page"`))
	}
	if !strings.Contains(body, `/static/css/admin.css?v=`) {
		t.Errorf("%s: page does not load admin.css", path)
	}
	main := shellPart(body, `<main id="main"`, "</main>")
	if !strings.Contains(main, `class="pl-page-head"`) || !strings.Contains(main, "<h1 ") {
		t.Errorf("%s: main part has no page head with a heading", path)
	}
	if strings.Contains(main, "nav-tabs") || strings.Contains(main, `role="tab"`) || strings.Contains(main, `id="adminTab"`) {
		t.Errorf("%s: main part still has the old admin tab row", path)
	}
}

// TestAdminPagesRender: every admin tab and both peers pages are a 200 in the shell, each tab
// section is there exactly once (its id is not repeated by a wrapper) and the sidebar marks it.
func TestAdminPagesRender(t *testing.T) {
	_, cookie := w0NewUser(t, true)
	for _, tc := range adminPagesTabs {
		path := "/admin?tab=" + tc.tab
		body := adminPagesGet(t, cookie, path)
		adminPagesShell(t, path, body)
		if n := strings.Count(body, `id="`+tc.id+`"`); n != 1 {
			t.Errorf("%s: id=%q appears %d times, want 1", path, tc.id, n)
		}
		side := shellPart(body, `<aside class="pl-sidebar"`, "</aside>")
		if !strings.Contains(side, `href="/admin?tab=`+tc.tab+`" class="active" aria-current="page"`) {
			t.Errorf("%s: the sidebar does not mark the %s section", path, tc.tab)
		}
	}
	// /admin without a tab is the settings tab.
	body := adminPagesGet(t, cookie, "/admin")
	adminPagesShell(t, "/admin", body)
	if !strings.Contains(body, `id="settings"`) {
		t.Error("/admin does not show the settings tab")
	}
	for _, path := range []string{"/admin/peers", "/admin/peers/stats"} {
		body := adminPagesGet(t, cookie, path)
		adminPagesShell(t, path, body)
		side := shellPart(body, `<aside class="pl-sidebar"`, "</aside>")
		if !strings.Contains(side, `href="`+path+`" class="active" aria-current="page"`) {
			t.Errorf("%s: the sidebar does not mark the page", path)
		}
	}
}

// TestAdminPagesFormsKept: a sample of the form actions, input names, element ids and inline
// scripts of each page (as in the templates before the restyle) is still on the rendered page.
func TestAdminPagesFormsKept(t *testing.T) {
	admin, cookie := w0NewUser(t, true)

	// Rows for the tabs that only show their per-row forms when there is something to list
	// (an inactive group, so its delete form is shown too).
	group := w0Name("admpages.grp")
	if _, err := database.RetryableExec(w0DB(t).GetMainDB(),
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (?, '', 0, 0, ?, ?)",
		group, false, database.ExtractHierarchyFromGroupName(group)); err != nil {
		t.Fatal(err)
	}
	section := &models.Section{Name: w0Name("admpages"), DisplayName: "Admin pages test", CreatedAt: time.Now()}
	if err := w0DB(t).CreateSection(section); err != nil {
		t.Fatalf("CreateSection: %v", err)
	}
	t.Cleanup(func() {
		if err := w0DB(t).DeleteSection(section.ID); err != nil {
			t.Errorf("DeleteSection(%d): %v", section.ID, err)
		}
	})
	nntpUser := adfNNTPUsersCreate(t, cookie, url.Values{})
	uid := fmt.Sprint(admin.ID)
	nid := fmt.Sprint(nntpUser.ID)

	cases := []struct {
		path  string
		wants []string
	}{
		{"/admin?tab=settings", []string{
			`action="/admin/settings" method="post"`, `name="setting"`, `name="registration_toggle" value="`,
			`action="/admin/hierarchies/update"`, `action="/admin/hierarchies/restore-descriptions"`,
			`action="/admin/maintenance/start"`, `name="job" value="FNA"`, `name="job" value="FTA"`,
		}},
		{"/admin?tab=providers", []string{
			`action="/admin/providers?tab=providers"`, `id="provider_routing" name="routing"`,
			`id="provider_preset"`, `name="posting_enabled"`, `name="proxy_type"`, `name="max_art_size"`,
			`id="global-routing"`, "document.getElementById('provider_preset')",
		}},
		{"/admin?" + url.Values{"tab": {"newsgroups"}, "search": {group}}.Encode(), []string{
			`action="/admin/newsgroups?tab=newsgroups"`, `action="/admin/newsgroups/edit?tab=newsgroups"`,
			`id="editNewsgroupModal"`, `name="original_name"`, `id="edit_newsgroup_status" name="status"`,
			`id="bulkActionsForm"`, `class="form-check-input newsgroup-checkbox"`, `name="newsgroups" value="` + group + `"`,
			`name="action" value="delete"`, `formaction="/admin/newsgroups/bulk-delete?tab=newsgroups"`,
			`action="/admin/newsgroups/toggle"`, `action="/admin/newsgroups/assign-section?tab=newsgroups"`,
			`action="/admin/newsgroups/migrate-activity"`, `action="/admin/newsgroups/fix-thread-activity"`,
			`action="/admin/newsgroups/hide-future-posts"`, `action="/admin/newsgroups/delete?tab=newsgroups"`,
			`data-name="` + group + `"`, "function confirmBulkAction(action) {", "editModal.show();",
		}},
		{"/admin?tab=sections", []string{
			`action="/admin/sections?tab=sections"`, `name="show_in_header"`, `name="enable_local_spool" value="on"`,
			`action="/admin/sections/update?tab=sections"`, `action="/admin/sections/delete?tab=sections"`,
			`action="/admin/sections/assign?tab=sections"`, `name="newsgroup_pattern"`,
			fmt.Sprintf(`id="editSectionModal%d"`, section.ID), fmt.Sprintf(`href="#editSectionModal%d"`, section.ID),
			fmt.Sprintf(`data-bs-dismiss="modal" data-bs-target="#editSectionModal%d"`, section.ID),
		}},
		{"/admin?tab=sitenews", []string{
			`action="/admin/sitenews?tab=sitenews"`, `id="date_published" name="date_published"`,
			`id="is_visible" name="is_visible"`, `name="content"`, "document.getElementById('date_published')",
		}},
		{"/admin?" + url.Values{"tab": {"users"}, "user_search": {admin.Username}}.Encode(), []string{
			`action="/admin/users?tab=users"`, `name="user_search"`, `name="nonce"`, `name="no_posting" value="1"`,
			`action="/admin/users/update?tab=users"`, `action="/admin/users/delete?tab=users"`,
			`name="user_id" value="` + uid + `"`, `id="edit-user-` + uid + `"`,
			`href="#edit-user-` + uid + `"`, `data-bs-target="#edit-user-` + uid + `"`,
		}},
		{"/admin?tab=apitokens", []string{
			`action="/admin/apitokens?tab=apitokens"`, `name="owner_name"`, `name="owner_id"`, `name="expires_at"`,
		}},
		{"/admin?" + url.Values{"tab": {"nntpusers"}, "nntp_user_search": {nntpUser.Username}}.Encode(), []string{
			`name="nntp_user_search"`, `action="/admin/nntpusers/update?tab=nntpusers"`,
			`action="/admin/nntpusers/delete?tab=nntpusers"`, `name="posting" value="off"`, `name="web_user_id"`,
			`id="editNNTPUserModal` + nid + `"`, `data-bs-target="#editNNTPUserModal` + nid + `"`,
			`data-bs-dismiss="modal" data-bs-target="#editNNTPUserModal` + nid + `"`,
		}},
		{"/admin?tab=aimodels", []string{
			`action="/admin/aimodels?tab=aimodels"`, `action="/admin/aimodels/sync?tab=aimodels"`,
			`name="post_key"`, `name="ollama_model_name"`, `name="is_default"`,
		}},
		{"/admin?tab=stats", []string{"Total Users", "Admin Users"}},
		{"/admin?tab=crons", []string{
			`id="editCronModal"`, `action="/admin/crons/update"`, `id="edit_cron_schedule" name="interval_minutes"`,
			"document.querySelectorAll('.edit-cron-btn')",
		}},
		{"/admin?tab=postqueue", []string{
			`name="status_filter"`, `<option value="parked" >Parked</option>`, `name="search"`,
		}},
		{"/admin?tab=spam", []string{"Spam Management"}},
		{"/admin/peers", []string{
			`action="/admin/peers"`, `name="path_token"`, `name="header_check"`, `name="out_enabled" value="off"`,
			`data-preset-for="in_patterns"`, `data-preset-for="out_patterns"`, `href="/admin/peers/stats"`,
			"document.querySelectorAll('select[data-preset-for]')",
		}},
		{"/admin/peers/stats", []string{
			`href="/admin/peers/stats?range=7d"`, "peers enabled", `href="/admin/peers"`,
		}},
	}
	// The pages whose modals have Cancel links, so the dismiss check below is not vacuous there.
	withDismiss := func(path string) bool {
		return strings.Contains(path, "tab=sections") || strings.Contains(path, "tab=nntpusers")
	}
	for _, tc := range cases {
		body := adminPagesGet(t, cookie, tc.path)
		for _, want := range tc.wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", tc.path, want)
			}
		}
		if n := adminPagesDismissLinks(t, tc.path, body); n == 0 && withDismiss(tc.path) {
			t.Errorf("%s has no modal Cancel link to check", tc.path)
		}
	}
}

// adminPagesDismissLink is a link that closes a modal; adminPagesModalStart is the start of a
// modal element with its id.
var (
	adminPagesDismissLink = regexp.MustCompile(`<a\b[^>]*data-bs-dismiss="modal"[^>]*>`)
	adminPagesModalStart  = regexp.MustCompile(`<div class="modal\b[^"]*" id="([^"]+)"`)
)

// adminPagesDismissLinks checks every modal-closing link of body and returns how many it saw.
// Bootstrap's dismiss handler takes its target from data-bs-target, else from the href, before it
// looks for the enclosing modal; the Cancel links keep an href to another element (the no-JS
// :target fallback), so each must name its own modal in data-bs-target or the dialog stays open.
func adminPagesDismissLinks(t *testing.T, path, body string) int {
	t.Helper()
	links := adminPagesDismissLink.FindAllStringIndex(body, -1)
	for _, l := range links {
		tag := body[l[0]:l[1]]
		starts := adminPagesModalStart.FindAllStringSubmatch(body[:l[0]], -1)
		if len(starts) == 0 {
			t.Errorf("%s: modal dismiss link outside a modal: %s", path, tag)
			continue
		}
		id := starts[len(starts)-1][1]
		if !strings.Contains(tag, `data-bs-target="#`+id+`"`) {
			t.Errorf("%s: dismiss link of modal %s does not target it: %s", path, id, tag)
		}
	}
	return len(links)
}

// adminPagesEmoji matches the emoji blocks the old admin templates used (pictographs, dingbats,
// misc symbols, variation selector 16).
var adminPagesEmoji = regexp.MustCompile(`[\x{1F300}-\x{1FAFF}\x{2600}-\x{27BF}\x{2B00}-\x{2BFF}\x{FE0F}]`)

// adminPagesComment matches an HTML comment (html/template drops them from the output).
var adminPagesComment = regexp.MustCompile(`(?s)<!--.*?-->`)

// TestAdminPagesNoEmoji: the admin templates use Bootstrap Icons, no emoji, outside comments.
func TestAdminPagesNoEmoji(t *testing.T) {
	files := append([]string{"admin_peers.html", "admin_peer_stats.html"}, adminTemplateFiles...)
	for _, name := range files {
		if !strings.HasPrefix(name, "admin_") {
			continue
		}
		src, err := readTemplateFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		text := adminPagesComment.ReplaceAllString(string(src), "")
		if m := adminPagesEmoji.FindString(text); m != "" {
			t.Errorf("%s contains the emoji %q", name, m)
		}
	}
}

// adminPagesNoJS is the guard of the no-JS :target rules in admin.css: theme-init.js always sets
// data-pl-theme on <html>, so the guard matches only when no script ran.
const adminPagesNoJS = "html:not([data-pl-theme]) "

// adminPagesCSSComment matches a CSS comment.
var adminPagesCSSComment = regexp.MustCompile(`(?s)/\*.*?\*/`)

// TestAdminPagesTargetRulesNoJSOnly: every admin.css selector with :target (the no-JS fallback
// that shows an edit row or a modal named by the URL fragment) carries the no-JS guard, so with
// JavaScript a fragment never shows a row or modal that Bootstrap did not open. The guard only
// works while theme-init.js sets data-pl-theme, which is checked as well.
func TestAdminPagesTargetRulesNoJSOnly(t *testing.T) {
	css, err := EmbeddedStaticFS.ReadFile("static/css/admin.css")
	if err != nil {
		t.Fatalf("read admin.css: %v", err)
	}
	text := adminPagesCSSComment.ReplaceAllString(string(css), "")
	targets := 0
	for _, block := range strings.Split(text, "}") {
		// The selector is the text before the block's last "{"; inside an @media block it
		// starts after the at-rule's "{".
		i := strings.LastIndex(block, "{")
		if i < 0 {
			continue
		}
		sel := block[:i]
		if j := strings.LastIndex(sel, "{"); j >= 0 {
			sel = sel[j+1:]
		}
		for _, part := range strings.Split(sel, ",") {
			part = strings.TrimSpace(part)
			if !strings.Contains(part, ":target") {
				continue
			}
			targets++
			if !strings.HasPrefix(part, adminPagesNoJS) {
				t.Errorf("admin.css :target selector without the no-JS guard %q: %s", adminPagesNoJS, part)
			}
		}
	}
	if targets == 0 {
		t.Error("admin.css has no :target rules: the no-JS edit rows and modals are gone")
	}
	js, err := EmbeddedStaticFS.ReadFile("static/js/theme-init.js")
	if err != nil {
		t.Fatalf("read theme-init.js: %v", err)
	}
	if !strings.Contains(string(js), "setAttribute('data-pl-theme'") {
		t.Error("theme-init.js no longer sets data-pl-theme: the no-JS guard of admin.css would match with JS too")
	}
}

// TestAdminPagesAccess: a logged-in user without the admin permission is sent to /profile and a
// guest to /login, on every admin page.
func TestAdminPagesAccess(t *testing.T) {
	_, plain := w0NewUser(t, false)
	paths := []string{"/admin", "/admin/peers", "/admin/peers/stats"}
	for _, tc := range adminPagesTabs {
		paths = append(paths, "/admin?tab="+tc.tab)
	}
	for _, path := range paths {
		rec := w0Do(t, w0Req{Path: path, Cookies: []*http.Cookie{plain}})
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/profile" {
			t.Errorf("GET %s as a plain user = %d %q, want 303 /profile", path, rec.Code, rec.Header().Get("Location"))
		}
		if strings.Contains(rec.Body.String(), `id="pl-side-admin"`) {
			t.Errorf("GET %s as a plain user renders the admin sidebar", path)
		}
		rec = w0Do(t, w0Req{Path: path})
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("GET %s anonymously = %d %q, want 303 /login", path, rec.Code, rec.Header().Get("Location"))
		}
	}
}
