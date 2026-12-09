package web

// Tests for slice adf-web-hide (A-web-1, A-web-11, A-web-15; decisions D2, D3): hidden
// articles are 404 for non-admins on every article route, the tree page and /api/thread-tree
// redact them, /api/thread-tree follows the API setting and is privately cacheable, and the
// article page shows the counters from the group DB. Identifiers use the adfHide/TestAdfHide
// prefixes.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

const (
	adfHideSecretSubject = "adf hide secret subject"
	adfHideSecretBody    = "adf hide secret body"
	adfHideSecretFrom    = "secret-poster@test.invalid"
	adfHideVisibleSubj   = "Re: adf hide visible reply"
	adfHideVisibleBody   = "adf hide visible body"
)

// adfHideFixture is one active group in its own section: article 1 is hidden (spam 1,
// hide 1) and is the root of a thread whose reply, article 2, is visible.
type adfHideFixture struct {
	group, section string
	hiddenMID      string
	visibleMID     string
}

func adfHideSeed(t *testing.T) adfHideFixture {
	t.Helper()
	db := w0DB(t)
	f := adfHideFixture{
		group:      w0Name("adfhide"),
		section:    fmt.Sprintf("adfhidesec%d", w0Seq.Add(1)),
		hiddenMID:  fmt.Sprintf("<adf-web-hide-%d@test.invalid>", w0Seq.Add(1)),
		visibleMID: fmt.Sprintf("<adf-web-hide-%d@test.invalid>", w0Seq.Add(1)),
	}
	if _, err := database.RetryableExec(db.GetMainDB(),
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (?, '', 2, 2, 1, ?)",
		f.group, database.ExtractHierarchyFromGroupName(f.group)); err != nil {
		t.Fatalf("insert newsgroup: %v", err)
	}
	section := &models.Section{Name: f.section, DisplayName: "ADF hide", CreatedAt: time.Now()}
	if err := db.CreateSection(section); err != nil {
		t.Fatalf("CreateSection: %v", err)
	}
	if err := db.CreateSectionGroup(&models.SectionGroup{SectionID: section.ID, NewsgroupName: f.group, CreatedAt: time.Now()}); err != nil {
		t.Fatalf("CreateSectionGroup: %v", err)
	}
	w0Srv.loadSectionsCache()

	groupDB, err := db.GetGroupDB(f.group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()
	now := time.Now().Add(-time.Hour).UTC()
	d1, d2 := now.Format("2006-01-02 15:04:05"), now.Add(time.Minute).Format("2006-01-02 15:04:05")
	const insArticle = `INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string,
			"references", bytes, lines, reply_count, path, headers_json, body_text, downloaded, spam, hide)
		 VALUES (?, ?, ?, ?, ?, 'Thu, 15 Oct 2026 10:00:00 +0000', ?, 60, 1, 0, '.POSTED!not-for-mail', '', ?, 1, ?, ?)`
	stmts := []struct {
		q    string
		args []any
	}{
		{insArticle, []any{1, f.hiddenMID, adfHideSecretSubject, "Secret <" + adfHideSecretFrom + ">", d1, "", adfHideSecretBody, 1, 1}},
		{insArticle, []any{2, f.visibleMID, adfHideVisibleSubj, "visible <visible@test.invalid>", d2, f.hiddenMID, adfHideVisibleBody, 0, 0}},
		{"INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (1, NULL, 1, 0, 0)", nil},
		{"INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (1, 1, 2, 1, 1)", nil},
		{"INSERT INTO thread_cache (thread_root, root_date, message_count, child_articles, last_child_number, last_activity) VALUES (1, ?, 2, '2', 2, ?)",
			[]any{d1, d2}},
	}
	for _, st := range stmts {
		if _, err := database.RetryableExec(groupDB.DB, st.q, st.args...); err != nil {
			t.Fatalf("%s: %v", st.q, err)
		}
	}
	return f
}

// adfHideNoSecret fails when the response body carries data of the hidden article.
func adfHideNoSecret(t *testing.T, what string, body string) {
	t.Helper()
	for _, s := range []string{adfHideSecretSubject, adfHideSecretBody, adfHideSecretFrom} {
		if strings.Contains(body, s) {
			t.Fatalf("%s: body contains %q: %.800s", what, s, body)
		}
	}
}

func (f adfHideFixture) articlePaths() map[string]string {
	mid := url.PathEscape(f.hiddenMID)
	return map[string]string{
		"by number":             "/groups/" + f.group + "/articles/1",
		"by message-id":         "/groups/" + f.group + "/message/" + mid,
		"article pane":          "/groups/" + f.group + "/articles/1?pane=article",
		"list pane":             "/groups/" + f.group + "/articles/1?pane=list",
		"message-id pane":       "/groups/" + f.group + "/message/" + mid + "?pane=article",
		"preview":               "/groups/" + f.group + "/articles/1/preview",
		"whole thread (root 1)": "/groups/" + f.group + "/thread/1",
	}
}

// sectionArticlePaths are the section article routes of the hidden article and the reader
// URLs they redirect to (decision 1: 301 after the section and group checks; the article view
// decides about the article).
func (f adfHideFixture) sectionArticlePaths() map[string][2]string {
	mid := url.PathEscape(f.hiddenMID)
	return map[string][2]string{
		"section by number":     {"/" + f.section + "/" + f.group + "/articles/1", "/groups/" + f.group + "/articles/1"},
		"section by message-id": {"/" + f.section + "/" + f.group + "/message/" + mid, "/groups/" + f.group + "/message/" + mid},
	}
}

func TestAdfHideArticleRoutesAnonymousAndUser(t *testing.T) {
	f := adfHideSeed(t)
	_, userCookie := w0NewUser(t, false)
	for _, who := range []struct {
		label   string
		cookies []*http.Cookie
	}{{"anonymous", nil}, {"user", []*http.Cookie{userCookie}}} {
		for name, path := range f.articlePaths() {
			rec := w0Do(t, w0Req{Path: path, Cookies: who.cookies})
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s (%s) = %d, want 404", who.label, name, path, rec.Code)
			}
			adfHideNoSecret(t, who.label+" "+name, rec.Body.String())
		}
		for name, p := range f.sectionArticlePaths() {
			rec := adfHideFollow(t, p[0], p[1], who.cookies)
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s (%s -> %s) = %d, want 404", who.label, name, p[0], p[1], rec.Code)
			}
			adfHideNoSecret(t, who.label+" "+name, rec.Body.String())
		}
	}
	// A missing article answers exactly the same page as the hidden one.
	hidden := w0Do(t, w0Req{Path: "/groups/" + f.group + "/articles/1"}).Body.String()
	missing := w0Do(t, w0Req{Path: "/groups/" + f.group + "/articles/999"})
	if missing.Code != http.StatusNotFound || adfHideMain(missing.Body.String()) != adfHideMain(hidden) {
		t.Errorf("missing article = %d, want the 404 page of the hidden one", missing.Code)
	}
	// The API variant of the preview (API enabled) answers the same 404.
	lo1CoreSetAPIEnabled(t, "true")
	rec := w0Do(t, w0Req{Path: "/api/v1/groups/" + f.group + "/articles/1/preview"})
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Article not found") {
		t.Fatalf("API preview of hidden article = %d %s, want 404 Article not found", rec.Code, rec.Body.String())
	}
	// The visible reply stays readable.
	if rec := w0Do(t, w0Req{Path: "/groups/" + f.group + "/articles/2"}); rec.Code != http.StatusOK {
		t.Fatalf("visible article = %d, want 200", rec.Code)
	}
}

// adfHideMain returns the <main> element of a page (the part that differs between pages; the
// footer carries the time).
func adfHideMain(body string) string {
	i, j := strings.Index(body, "<main"), strings.Index(body, "</main>")
	if i < 0 || j < i {
		return body
	}
	return body[i:j]
}

// Counter markup of the article actions (pane_article.html).
func adfHideSpamCount(n int) string {
	return fmt.Sprintf(`Spam <span class="pl-art-count">%d</span>`, n)
}
func adfHideHideCount(n int) string {
	return fmt.Sprintf(`Hide <span class="pl-art-count">%d</span>`, n)
}

func TestAdfHideArticleRoutesAdmin(t *testing.T) {
	f := adfHideSeed(t)
	_, adminCookie := w0NewUser(t, true)
	admin := []*http.Cookie{adminCookie}
	for name, path := range f.articlePaths() {
		rec := w0Do(t, w0Req{Path: path, Cookies: admin})
		if rec.Code != http.StatusOK {
			t.Errorf("admin %s (%s) = %d, want 200", name, path, rec.Code)
		}
	}
	for name, p := range f.sectionArticlePaths() {
		if rec := adfHideFollow(t, p[0], p[1], admin); rec.Code != http.StatusOK {
			t.Errorf("admin %s (%s -> %s) = %d, want 200", name, p[0], p[1], rec.Code)
		}
	}
	const badge = `<span class="pl-badge pl-hidden-badge">hidden</span>`
	for _, path := range []string{"/groups/" + f.group + "/articles/1", "/groups/" + f.group + "/articles/1?pane=article"} {
		body := w0Do(t, w0Req{Path: path, Cookies: admin}).Body.String()
		if !strings.Contains(body, adfHideHideCount(1)) || !strings.Contains(body, adfHideSpamCount(1)) || !strings.Contains(body, badge) {
			t.Fatalf("admin %s lacks the counters Spam 1 / Hide 1 or the hidden badge: %.3000s", path, body)
		}
		if !strings.Contains(body, adfHideSecretSubject) || !strings.Contains(body, adfHideSecretBody) {
			t.Errorf("admin %s lacks the hidden article's subject or body", path)
		}
	}
	rec := w0Do(t, w0Req{Path: "/groups/" + f.group + "/message/" + url.PathEscape(f.hiddenMID), Cookies: admin})
	if !strings.Contains(rec.Body.String(), adfHideHideCount(1)) {
		t.Fatal("admin article-by-message-id page lacks the hide counter Hide 1")
	}
}

// adfHideFollow serves path, expects a 301 to want and serves the target with the same cookies.
func adfHideFollow(t *testing.T, path, want string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	rec := w0Do(t, w0Req{Path: path, Cookies: cookies})
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != want {
		t.Fatalf("%s = %d Location %q, want 301 to %q", path, rec.Code, rec.Header().Get("Location"), want)
	}
	adfHideNoSecret(t, "redirect "+path, rec.Body.String())
	return w0Do(t, w0Req{Path: want, Cookies: cookies})
}

// TestAdfHideTreePage: the legacy tree pages redirect to the reader's thread view, which (like
// every reader fragment) answers a hidden root with the same 404 as a missing one for
// non-admins, so neither its data nor its existence leaks; the visible reply stays readable in
// the flat list. Admins get the thread with the hidden subject.
func TestAdfHideTreePage(t *testing.T) {
	f := adfHideSeed(t)
	thread := "/groups/" + f.group + "/threads/1"
	_, userCookie := w0NewUser(t, false)
	for _, who := range []struct {
		label   string
		cookies []*http.Cookie
	}{{"anonymous", nil}, {"user", []*http.Cookie{userCookie}}} {
		for _, path := range []string{"/groups/" + f.group + "/tree/1", "/" + f.section + "/" + f.group + "/tree/1"} {
			rec := adfHideFollow(t, path, thread, who.cookies)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s %s -> %s = %d, want 404: %.500s", who.label, path, thread, rec.Code, rec.Body.String())
			}
			adfHideNoSecret(t, who.label+" "+thread, rec.Body.String())
		}
		rec := w0Do(t, w0Req{Path: thread + "?pane=list", Cookies: who.cookies})
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s?pane=list = %d, want 404", who.label, thread, rec.Code)
		}
		if rec.Header().Get("X-Robots-Tag") != "noindex" {
			t.Errorf("%s %s?pane=list: X-Robots-Tag %q, want noindex", who.label, thread, rec.Header().Get("X-Robots-Tag"))
		}
		adfHideNoSecret(t, who.label+" "+thread+"?pane=list", rec.Body.String())
		// The group's lists (pages and list fragments, also asked to open the hidden root): the
		// hidden root is not listed, the visible reply is.
		for _, path := range []string{"/groups/" + f.group, "/groups/" + f.group + "?view=flat", "/groups/" + f.group + "?expand=all",
			"/groups/" + f.group + "?open=1", "/groups/" + f.group + "?pane=list&open=1"} {
			rec := w0Do(t, w0Req{Path: path, Cookies: who.cookies})
			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s = %d, want 200", who.label, path, rec.Code)
			}
			adfHideNoSecret(t, who.label+" "+path, rec.Body.String())
			if strings.Contains(rec.Body.String(), `id="article-1"`) {
				t.Errorf("%s %s lists the hidden root", who.label, path)
			}
		}
		if body := w0Do(t, w0Req{Path: "/groups/" + f.group + "?view=flat", Cookies: who.cookies}).Body.String(); !strings.Contains(body, "adf hide visible reply") {
			t.Errorf("%s flat list lacks the visible reply", who.label)
		}
	}

	_, adminCookie := w0NewUser(t, true)
	admin := []*http.Cookie{adminCookie}
	rec := adfHideFollow(t, "/groups/"+f.group+"/tree/1", thread, admin)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, adfHideSecretSubject) || strings.Contains(body, "[hidden article]") {
		t.Fatalf("admin thread view = %d, want 200 with the hidden subject and no [hidden article]", rec.Code)
	}
	if !strings.Contains(body, "adf hide visible reply") || !strings.Contains(body, `id="article-2"`) {
		t.Fatalf("admin thread view lacks the visible reply: %.3000s", body)
	}
	if rec := w0Do(t, w0Req{Path: thread + "?pane=list", Cookies: admin}); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `<tbody id="thread-1"`) || !strings.Contains(rec.Body.String(), adfHideSecretSubject) {
		t.Fatalf("admin list fragment of the hidden thread = %d, want 200 with its tbody", rec.Code)
	}
}

// adfHideTreeJSON is the part of the /api/thread-tree response the tests read.
type adfHideTreeJSON struct {
	Tree struct {
		RootNode struct {
			ArticleNum int64           `json:"article_num"`
			Overview   json.RawMessage `json:"overview"`
			Children   []struct {
				ArticleNum int64           `json:"article_num"`
				Overview   json.RawMessage `json:"overview"`
			} `json:"children"`
		} `json:"root_node"`
	} `json:"tree"`
}

func TestAdfHideThreadTreeAPI(t *testing.T) {
	f := adfHideSeed(t)
	path := "/api/thread-tree?group=" + url.QueryEscape(f.group) + "&thread_root=1"

	lo1CoreSetAPIEnabled(t, "false")
	if rec := w0Do(t, w0Req{Path: path}); rec.Code == http.StatusOK {
		t.Fatalf("API disabled: /api/thread-tree = 200, want refused")
	}

	lo1CoreSetAPIEnabled(t, "true")
	rec := w0Do(t, w0Req{Path: path})
	if rec.Code != http.StatusOK {
		t.Fatalf("API enabled: /api/thread-tree = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.HasPrefix(cc, "private") {
		t.Fatalf("Cache-Control = %q, want private", cc)
	}
	adfHideNoSecret(t, "anonymous /api/thread-tree", rec.Body.String())
	var anon adfHideTreeJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &anon); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	root := anon.Tree.RootNode
	if root.ArticleNum != 1 || len(root.Overview) != 0 {
		t.Fatalf("anonymous: root node %d has overview %s, want none", root.ArticleNum, root.Overview)
	}
	if len(root.Children) != 1 || root.Children[0].ArticleNum != 2 || len(root.Children[0].Overview) == 0 {
		t.Fatalf("anonymous: visible reply missing or without overview: %s", rec.Body.String())
	}

	_, adminCookie := w0NewUser(t, true)
	rec = w0Do(t, w0Req{Path: path, Cookies: []*http.Cookie{adminCookie}})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin /api/thread-tree = %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.HasPrefix(cc, "private") {
		t.Fatalf("admin Cache-Control = %q, want private", cc)
	}
	var admin adfHideTreeJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &admin); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	if len(admin.Tree.RootNode.Overview) == 0 {
		t.Fatalf("admin: hidden root lost its overview: %s", rec.Body.String())
	}
}

func TestAdfHideTokenAPI(t *testing.T) {
	f := adfHideSeed(t)
	lo1CoreSetAPIEnabled(t, "true")
	_, token, err := w0DB(t).CreateAPIToken("adfhide-token", 0, nil)
	if err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	hdr := map[string]string{APIAuthHeader: token}
	for _, path := range []string{
		"/api/v1/groups/" + f.group + "/articles/1",
		"/api/v1/groups/" + f.group + "/message/" + url.PathEscape(f.hiddenMID),
	} {
		rec := w0Do(t, w0Req{Path: path, Header: hdr})
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Article not found") {
			t.Errorf("token %s = %d %s, want 404 Article not found", path, rec.Code, rec.Body.String())
		}
		adfHideNoSecret(t, "token "+path, rec.Body.String())
	}
	if rec := w0Do(t, w0Req{Path: "/api/v1/groups/" + f.group + "/articles/2", Header: hdr}); rec.Code != http.StatusOK {
		t.Fatalf("token visible article = %d, want 200", rec.Code)
	}
}

func TestAdfHideReplyPrefill(t *testing.T) {
	f := adfHideSeed(t)
	_, cookie := w0NewUser(t, false)
	rec := w0Do(t, w0Req{
		Method:  http.MethodPost,
		Path:    "/SitePost",
		Form:    url.Values{"newsgroup": {f.group}, "reply_to": {"1"}, "message_id": {f.hiddenMID}},
		Cookies: []*http.Cookie{cookie},
	})
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("SitePost reply to hidden = %d, want 200", rec.Code)
	}
	adfHideNoSecret(t, "reply prefill", body)
	if !strings.Contains(body, "Article not found") {
		t.Fatalf("reply prefill to a hidden article lacks the error: %.2000s", body)
	}

	// A visible article is still quoted.
	rec = w0Do(t, w0Req{
		Method:  http.MethodPost,
		Path:    "/SitePost",
		Form:    url.Values{"newsgroup": {f.group}, "reply_to": {"2"}, "message_id": {f.visibleMID}},
		Cookies: []*http.Cookie{cookie},
	})
	if !strings.Contains(rec.Body.String(), "&gt; "+adfHideVisibleBody) {
		t.Fatalf("reply prefill to a visible article lacks the quote: %.2000s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "Article not found") {
		t.Fatal("reply prefill to a visible article shows Article not found")
	}
}

func TestAdfHideVisibleSpamCounter(t *testing.T) {
	f := adfHideSeed(t)
	path := "/groups/" + f.group + "/articles/2"
	// The counter buttons are shown to logged-in users only.
	_, cookie := w0NewUser(t, false)
	ck := []*http.Cookie{cookie}
	rec := w0Do(t, w0Req{Path: path, Cookies: ck})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), adfHideSpamCount(0)) {
		t.Fatalf("visible article before the flag = %d, want 200 with Spam 0", rec.Code)
	}
	if err := w0DB(t).IncrementArticleSpam(f.group, 2); err != nil {
		t.Fatalf("IncrementArticleSpam: %v", err)
	}
	// The article itself is cached by now; the counter must still come from the DB.
	rec = w0Do(t, w0Req{Path: path, Cookies: ck})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), adfHideSpamCount(1)) {
		t.Fatalf("visible article after IncrementArticleSpam = %d, want 200 with Spam 1", rec.Code)
	}
	rec = w0Do(t, w0Req{Path: "/groups/" + f.group + "/message/" + url.PathEscape(f.visibleMID), Cookies: ck})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), adfHideSpamCount(1)) {
		t.Fatalf("visible article by message-id = %d, want 200 with Spam 1", rec.Code)
	}
	rec = w0Do(t, w0Req{Path: path + "?pane=article", Cookies: ck})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), adfHideSpamCount(1)) {
		t.Fatalf("article pane of the visible article = %d, want 200 with Spam 1", rec.Code)
	}
}

// TestAdfHideThreadTreeAPIGroupChecks: behind requireAPIEnabled the group checks of
// /api/thread-tree still hold (unknown and inactive groups are 404, no group DB file is created).
func TestAdfHideThreadTreeAPIGroupChecks(t *testing.T) {
	lo1CoreSetAPIEnabled(t, "true")
	unknown := w0Name("adfhide.unknown")
	if rec := w0Do(t, w0Req{Path: "/api/thread-tree?group=" + url.QueryEscape(unknown) + "&thread_root=1"}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown group: status %d, want 404", rec.Code)
	}
	w1APINoGroupFile(t, unknown)
	inactive := w0NewGroup(t, false)
	if rec := w0Do(t, w0Req{Path: "/api/thread-tree?group=" + url.QueryEscape(inactive) + "&thread_root=1"}); rec.Code != http.StatusNotFound {
		t.Fatalf("inactive group: status %d, want 404", rec.Code)
	}
	w1APINoGroupFile(t, inactive)
}

// TestAdfTreePageMissingRoot: a thread root that does not exist (expired, deleted, or an old
// number a crawler remembers) answers 404 on the thread view the group and the section tree
// pages redirect to, not 500; so do a zero and a negative root.
func TestAdfTreePageMissingRoot(t *testing.T) {
	f := adfHideSeed(t)
	missing := "/groups/" + f.group + "/threads/999999"
	for _, path := range []string{"/groups/" + f.group + "/tree/999999", "/" + f.section + "/" + f.group + "/tree/999999"} {
		rec := adfHideFollow(t, path, missing, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s -> %s = %d, want 404: %.300s", path, missing, rec.Code, rec.Body.String())
		}
	}
	for _, path := range []string{"/groups/" + f.group + "/threads/0", "/groups/" + f.group + "/threads/-5"} {
		if rec := w0Do(t, w0Req{Path: path}); rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, rec.Code)
		}
	}
	// The existing thread still renders (its root is hidden: for an admin), and so does the
	// visible reply on its own for everybody.
	_, adminCookie := w0NewUser(t, true)
	if rec := adfHideFollow(t, "/groups/"+f.group+"/tree/1", "/groups/"+f.group+"/threads/1", []*http.Cookie{adminCookie}); rec.Code != http.StatusOK {
		t.Errorf("existing thread (admin) = %d, want 200", rec.Code)
	}
	rec := w0Do(t, w0Req{Path: "/groups/" + f.group + "/threads/2"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "adf hide visible reply") {
		t.Errorf("visible reply of a hidden root = %d, want 200 with the reply", rec.Code)
	}
	adfHideNoSecret(t, "anonymous thread view of the reply", rec.Body.String())
}
