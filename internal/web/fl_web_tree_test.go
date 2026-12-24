package web

// Tests for slice fl-web of plan followup-leftovers, thread tree items (the /api/thread-tree
// parts went with the route, Gemini audit H-12):
//   - the reader's thread view (where the old tree page now redirects) shows nothing of a hidden
//     root to non-admins (404, like a missing root), and everything to admins;
//   - a node whose overview does not load is filled from the article's flags: a hidden one
//     stays hidden for non-admins, a visible one links to its article page and can be hidden
//     by an admin from there (the hide endpoint works by number).
// Identifiers use the flWeb/TestFlWeb prefixes.

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
)

// flWebArt is one article row of a flWebSeed group.
type flWebArt struct {
	num     int64
	mid     string
	subject string
	from    string
	refs    string
	body    string
	headers string
	hide    int
}

// flWebSeed creates an active group holding arts as one thread rooted at arts[0] (every other
// article a direct reply of the root) and returns its name. A reply without refs references
// the root: BuildThreadTree attaches an orphan only when it met the root first in its map
// iteration, so orphans would make the fixture flaky.
func flWebSeed(t *testing.T, prefix string, arts []flWebArt) string {
	t.Helper()
	db := w0DB(t)
	group := w0Name(prefix)
	n := len(arts)
	if _, err := database.RetryableExec(db.GetMainDB(),
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (?, '', ?, ?, 1, ?)",
		group, n, n, database.ExtractHierarchyFromGroupName(group)); err != nil {
		t.Fatalf("insert newsgroup: %v", err)
	}
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()
	base := time.Now().Add(-time.Hour).UTC()
	const ins = `INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string,
			"references", bytes, lines, reply_count, path, headers_json, body_text, downloaded, spam, hide)
		 VALUES (?, ?, ?, ?, ?, 'Thu, 15 Oct 2026 10:00:00 +0000', ?, 60, 1, 0, '.POSTED!not-for-mail', ?, ?, ?, 0, ?)`
	var children []string
	for i, a := range arts {
		date := base.Add(time.Duration(i) * time.Minute).Format("2006-01-02 15:04:05")
		if i > 0 && a.refs == "" {
			a.refs = arts[0].mid
		}
		if _, err := database.RetryableExec(groupDB.DB, ins, a.num, a.mid, a.subject, a.from, date, a.refs,
			a.headers, a.body, 1, a.hide); err != nil {
			t.Fatalf("insert article %d: %v", a.num, err)
		}
		if i == 0 {
			if _, err := database.RetryableExec(groupDB.DB,
				"INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (?, NULL, ?, 0, 0)",
				a.num, a.num); err != nil {
				t.Fatalf("insert thread root: %v", err)
			}
			continue
		}
		children = append(children, fmt.Sprint(a.num))
		if _, err := database.RetryableExec(groupDB.DB,
			"INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (?, ?, ?, 1, ?)",
			arts[0].num, arts[0].num, a.num, i); err != nil {
			t.Fatalf("insert thread child %d: %v", a.num, err)
		}
	}
	last := base.Add(time.Duration(n) * time.Minute).Format("2006-01-02 15:04:05")
	if _, err := database.RetryableExec(groupDB.DB,
		"INSERT INTO thread_cache (thread_root, root_date, message_count, child_articles, last_child_number, last_activity) VALUES (?, ?, ?, ?, ?, ?)",
		arts[0].num, base.Format("2006-01-02 15:04:05"), n, strings.Join(children, ","), arts[n-1].num, last); err != nil {
		t.Fatalf("insert thread_cache: %v", err)
	}
	return group
}

// flWebMID returns a unique message-id.
func flWebMID(tag string) string {
	return fmt.Sprintf("<fl-web-%s-%d@test.invalid>", tag, w0Seq.Add(1))
}

// flWebRowTag returns the opening <tr> tag of article n in a reader page, or "".
func flWebRowTag(body string, n int) string {
	start := strings.Index(body, fmt.Sprintf(`<tr id="article-%d"`, n))
	if start < 0 {
		return ""
	}
	end := strings.Index(body[start:], ">")
	if end < 0 {
		return ""
	}
	return body[start : start+end+1]
}

// TestFlWebTreeHiddenRootPlaceholder: the old tree pages redirect to the reader's thread view,
// which shows a hidden root to non-admins neither as a placeholder card nor otherwise: 404 like
// a missing root, without subject, author, date or article link. Admins get the root row with
// its subject, author, date and article link, marked hidden.
func TestFlWebTreeHiddenRootPlaceholder(t *testing.T) {
	f := adfHideSeed(t)
	thread := "/groups/" + f.group + "/threads/1"
	articleLink := `href="/groups/` + f.group + `/articles/1"`
	for _, path := range []string{"/groups/" + f.group + "/tree/1", "/" + f.section + "/" + f.group + "/tree/1"} {
		rec := w0Do(t, w0Req{Path: path})
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != thread {
			t.Fatalf("anonymous %s = %d Location %q, want 301 to %s", path, rec.Code, rec.Header().Get("Location"), thread)
		}
	}
	rec := w0Do(t, w0Req{Path: thread})
	body := rec.Body.String()
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anonymous %s = %d, want 404: %.500s", thread, rec.Code, body)
	}
	for _, bad := range []string{articleLink, `id="article-1"`, "Secret", adfHideSecretSubject, f.hiddenMID[1 : len(f.hiddenMID)-1]} {
		if strings.Contains(body, bad) {
			t.Errorf("anonymous %s shows %q of the hidden root", thread, bad)
		}
	}

	_, adminCookie := w0NewUser(t, true)
	rec = w0Do(t, w0Req{Path: thread, Cookies: []*http.Cookie{adminCookie}})
	body = rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("admin thread view = %d", rec.Code)
	}
	for _, want := range []string{adfHideSecretSubject, articleLink, `<td role="gridcell" class="pl-col-from" title="Secret">Secret</td>`, "<time datetime=", "pl-hidden-badge"} {
		if !strings.Contains(body, want) {
			t.Errorf("admin thread view lacks %q for the hidden root", want)
		}
	}
	if tag := flWebRowTag(body, 1); !strings.Contains(tag, "pl-row-hidden") {
		t.Errorf("admin thread view: root row %q is not marked hidden", tag)
	}

	// A visible root is shown to everybody, linked.
	group := flWebSeed(t, "flwebroot", []flWebArt{{num: 1, mid: flWebMID("root"), subject: "fl web visible root", from: "root <r@test.invalid>", body: "x"}})
	rec = w0Do(t, w0Req{Path: "/groups/" + group + "/threads/1"})
	body = rec.Body.String()
	for _, want := range []string{"fl web visible root", `href="/groups/` + group + `/articles/1"`, `id="article-1"`} {
		if !strings.Contains(body, want) {
			t.Errorf("anonymous thread view of a visible root lacks %q", want)
		}
	}
}

// TestFlWebTreeOverviewUnavailable: the overview rows of 2 (hidden) and 3 (visible) of the
// thread 1-3 stop loading (a "downloaded" value that does not scan; the article row and its
// flags stay readable). The reader's
// batched overview read then fails as a whole and falls back to one read per article: the
// hidden one stays hidden for non-admins, the visible one shows a linked placeholder, and
// marking it hidden takes effect. (Before the fix the tree rendered "Unknown Subject" with an
// article link for everybody, so the hidden one was not hidden.)
func TestFlWebTreeOverviewUnavailable(t *testing.T) {
	group := flWebSeed(t, "flwebunavail", []flWebArt{
		{num: 1, mid: flWebMID("root"), subject: "fl web unavail root", from: "root <r@test.invalid>", body: "root"},
		{num: 2, mid: flWebMID("hidden"), subject: "fl web unavail hidden secret", from: "h <h@test.invalid>", body: "h", hide: 1},
		{num: 3, mid: flWebMID("visible"), subject: "fl web unavail visible", from: "v <v@test.invalid>", body: "v"},
	})
	treePath := "/groups/" + group + "/threads/1"
	if rec := w0Do(t, w0Req{Path: treePath}); rec.Code != http.StatusOK || flWebRowTag(rec.Body.String(), 3) == "" ||
		!strings.Contains(rec.Body.String(), "fl web unavail visible") {
		t.Fatalf("warm-up thread view = %d, want 200 with the three rows", rec.Code)
	}
	groupDB, err := w0DB(t).GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	if _, err := database.RetryableExec(groupDB.DB, "UPDATE articles SET downloaded = 'broken' WHERE article_num IN (2, 3)"); err != nil {
		groupDB.Return()
		t.Fatalf("break overviews: %v", err)
	}
	_, ovErr := w0DB(t).GetOverviewByArticleNum(groupDB, 2)
	_, batchErr := w0DB(t).GetOverviewsByArticleNums(groupDB, []int64{2, 3})
	groupDB.Return()
	if ovErr == nil || batchErr == nil {
		t.Fatalf("fixture: the overviews of article 2 load (%v / %v), the test would not cover the failure path", ovErr, batchErr)
	}

	link := func(n int) string { return fmt.Sprintf(`href="/groups/%s/articles/%d"`, group, n) }
	hiddenRow := func(body string, n int) bool { return strings.Contains(flWebRowTag(body, n), "pl-row-hidden") }

	rec := w0Do(t, w0Req{Path: treePath})
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("anonymous thread view = %d", rec.Code)
	}
	if !hiddenRow(body, 2) || strings.Contains(body, link(2)) {
		t.Errorf("anonymous: hidden article 2 without overview is not rendered hidden (or still linked)")
	}
	if strings.Contains(body, "fl web unavail hidden secret") || strings.Contains(body, "Unknown Subject") {
		t.Errorf("anonymous thread view shows the hidden subject or an Unknown Subject node")
	}
	if !strings.Contains(body, treeOverviewUnavailable) || !strings.Contains(body, link(3)) || hiddenRow(body, 3) {
		t.Errorf("anonymous: visible article 3 without overview lacks the placeholder or its link")
	}

	// Admins see both placeholders with links; the visible one's article page works, so it
	// can be hidden there.
	_, adminCookie := w0NewUser(t, true)
	admin := []*http.Cookie{adminCookie}
	rec = w0Do(t, w0Req{Path: treePath, Cookies: admin})
	body = rec.Body.String()
	if strings.Contains(body, "[hidden article]") || !strings.Contains(body, link(2)) || !strings.Contains(body, link(3)) {
		t.Errorf("admin thread view: want both nodes as linked placeholders: %.3000s", body)
	}
	if rec := w0Do(t, w0Req{Path: "/groups/" + group + "/articles/3", Cookies: admin}); rec.Code != http.StatusOK {
		t.Fatalf("admin article page of node 3 = %d, want 200", rec.Code)
	}
	// IncrementArticleHide only hides an article flagged as spam: flag it first, as an admin
	// does on the article page.
	for _, action := range []string{"spam", "hide"} {
		rec = w0Do(t, w0Req{Method: http.MethodPost, Path: "/groups/" + group + "/articles/3/" + action, Cookies: admin})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("admin %s of article 3 = %d, want 303", action, rec.Code)
		}
	}
	body = w0Do(t, w0Req{Path: treePath}).Body.String()
	if !hiddenRow(body, 3) || strings.Contains(body, link(3)) {
		t.Errorf("anonymous: article 3 hidden by the admin is still shown as visible")
	}
}
