package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// from_search_test.go: /search?from=<address> of plan archive-author-and-text-search on two
// converted groups, the access switch and its admin setting.

// fromSearchGroup creates an active group with the given (message-id, From, minutes) articles,
// runs the prep statements on its database, converts it and adds its filter to b.
func fromSearchGroup(t *testing.T, b *database.AuthorBloom, arts [][3]string, mins []int, hide string, prep ...string) string {
	t.Helper()
	db := w0DB(t)
	group := w0NewGroup(t, true)
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(1999, 1, 2, 3, 4, 0, 0, time.UTC)
	for i, a := range arts {
		if _, err := db.InsertOverview(gdb, &models.Overview{Subject: a[2], FromHeader: a[1], MessageID: a[0],
			DateSent: base.Add(time.Duration(mins[i]) * time.Minute), DateString: "x", Downloaded: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if hide != "" {
		if _, err := database.RetryableExec(gdb.DB, `UPDATE articles SET hide = 1 WHERE message_id = ?`, hide); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range prep {
		if _, err := database.RetryableExec(gdb.DB, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.ForceCloseGroupDB(gdb); err != nil {
		t.Fatal(err)
	}
	res, err := db.ConvertGroupForAuthorSearch(context.Background(), group, false)
	if err != nil {
		t.Fatal(err)
	}
	b.SetGroup(group, res.HighWater, res.Keys, database.DefaultAuthorBloomBitsPerKey)
	return group
}

func TestFromSearch(t *testing.T) {
	db := w0DB(t)
	b := database.NewAuthorBloom()
	g1 := fromSearchGroup(t, b, [][3]string{
		{"<fs1@x>", "Alice <Alice@Example.org>", "fs-older-post"},
		{"<fs2@x>", "bob@example.org (Bob)", "fs-bob-post"},
		{"<fs3@x>", "alice@example.org", "fs-hidden-post"},
	}, []int{1, 2, 3}, "<fs3@x>")
	g2 := fromSearchGroup(t, b, [][3]string{{"<fs4@x>", "A <ALICE@example.org>", "fs-newer-post"}}, []int{5}, "")
	w0Srv.authorBloom.Store(b)
	t.Cleanup(func() { w0Srv.authorBloom.Store(nil) })
	old, _ := db.GetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC)
	t.Cleanup(func() { _ = db.SetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC, old) })
	if err := db.SetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC, "false"); err != nil {
		t.Fatal(err)
	}

	search := url.Values{"from": {"alice@EXAMPLE.org"}}
	rec := w0Do(t, w0Req{Path: "/search", Form: search})
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "fs-older-post") {
		t.Fatalf("logged out, login-only: status %d, want 403 without results", rec.Code)
	}

	_, cookie := w0NewUser(t, false)
	rec = w0Do(t, w0Req{Path: "/search", Form: search, Cookies: []*http.Cookie{cookie}})
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("logged in: status %d", rec.Code)
	}
	newer, older := strings.Index(body, "fs-newer-post"), strings.Index(body, "fs-older-post")
	if newer < 0 || older < 0 || newer > older {
		t.Errorf("want both of alice's posts, newest first (newer at %d, older at %d)", newer, older)
	}
	for _, not := range []string{"fs-bob-post", "fs-hidden-post", "Alice &lt;"} {
		if strings.Contains(body, not) {
			t.Errorf("result page shows %q", not)
		}
	}
	for _, link := range []string{"/groups/" + g1 + "/message/%3cfs1@x%3e", "/groups/" + g2 + "/message/%3cfs4@x%3e"} {
		if !strings.Contains(strings.ToLower(body), strings.ToLower(link)) {
			t.Errorf("no Message-ID link %s", link)
		}
	}
	if !strings.Contains(body, "not verified") {
		t.Error("no line saying From lines are not verified")
	}

	rec = w0Do(t, w0Req{Path: "/search", Form: url.Values{"from": {"nobody@example.org"}}, Cookies: []*http.Cookie{cookie}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "No posts found") {
		t.Errorf("absent address: status %d, want 200 with no posts", rec.Code)
	}

	// the admin switch makes it public
	_, admin := w0NewUser(t, true)
	field := config.FORM_FIELD_FROMSEARCH_PUBLIC
	res := w0Do(t, w0Req{Method: http.MethodPost, Path: "/admin/settings", Form: url.Values{"setting": {field}, field: {"true"}}, Cookies: []*http.Cookie{admin}}).Result()
	if v, _ := db.GetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC); res.StatusCode != http.StatusSeeOther || v != "true" {
		t.Fatalf("POST %s=true: status %d, stored %q", field, res.StatusCode, v)
	}
	if rec := w0Do(t, w0Req{Path: "/search", Form: search}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "fs-newer-post") {
		t.Errorf("logged out, public: status %d, want 200 with results", rec.Code)
	}
	w0Do(t, w0Req{Method: http.MethodPost, Path: "/admin/settings", Form: url.Values{"setting": {field}, field: {"yes"}}, Cookies: []*http.Cookie{admin}})
	if v, _ := db.GetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC); v != "true" {
		t.Errorf("invalid value stored: %q", v)
	}
	page := w0Do(t, w0Req{Path: "/admin?tab=settings", Cookies: []*http.Cookie{admin}}).Body.String()
	if !strings.Contains(page, `name="`+field+`" value="false"`) {
		t.Error("settings page has no From search switch")
	}

	// without the bloom file /search keeps redirecting to the group search
	w0Srv.authorBloom.Store(nil)
	if rec := w0Do(t, w0Req{Path: "/search", Form: search}); rec.Code != http.StatusMovedPermanently {
		t.Errorf("From search off: status %d, want 301", rec.Code)
	}
}

// TestFromSearchPagingEqualDates: 52 posts of one address with the same date over two pages:
// every post shows exactly once (the SQL limit and the merge order agree on ties). The posts go
// in once with Message-IDs rising with the article number and once falling, so the test does
// not depend on the order SQLite returns equal index keys in.
func TestFromSearchPagingEqualDates(t *testing.T) {
	db := w0DB(t)
	b := database.NewAuthorBloom()
	old, _ := db.GetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC)
	t.Cleanup(func() { _ = db.SetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC, old) })
	if err := db.SetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC, "true"); err != nil {
		t.Fatal(err)
	}
	for _, rising := range []bool{true, false} {
		from := fmt.Sprintf("tie-%v@example.org", rising)
		var arts [][3]string
		var mins []int
		for i := 1; i <= 52; i++ {
			n := i
			if !rising {
				n = 53 - i
			}
			arts = append(arts, [3]string{fmt.Sprintf("<pg%02d-%v@x>", n, rising), from, "tie"})
			mins = append(mins, 0)
		}
		fromSearchGroup(t, b, arts, mins, "")
		w0Srv.authorBloom.Store(b)
		t.Cleanup(func() { w0Srv.authorBloom.Store(nil) })
		seen := map[int]int{}
		for _, page := range []string{"1", "2"} {
			body := strings.ToLower(w0Do(t, w0Req{Path: "/search", Form: url.Values{"from": {from}, "page": {page}}}).Body.String())
			for i := 1; i <= 52; i++ {
				seen[i] += strings.Count(body, fmt.Sprintf("/message/%%3cpg%02d-%v@x%%3e", i, rising))
			}
		}
		for i := 1; i <= 52; i++ {
			if seen[i] != 1 {
				t.Errorf("rising %v: <pg%02d@x> shown %d times over pages 1 and 2, want once", rising, i, seen[i])
			}
		}
	}
}

// TestFromSearchPagingMixedDateFormats: one instant stored with and without an offset (both
// formats exist in the archive) over two pages: every post shows exactly once.
func TestFromSearchPagingMixedDateFormats(t *testing.T) {
	db := w0DB(t)
	b := database.NewAuthorBloom()
	old, _ := db.GetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC)
	t.Cleanup(func() { _ = db.SetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC, old) })
	if err := db.SetConfigValue(config.CFG_KEY_FROMSEARCH_PUBLIC, "true"); err != nil {
		t.Fatal(err)
	}
	ids := []string{"<mix-a@x>"}
	for i := 1; i <= 51; i++ {
		ids = append(ids, fmt.Sprintf("<mix-z%02d@x>", i))
	}
	var arts [][3]string
	var mins []int
	for _, id := range ids {
		arts = append(arts, [3]string{id, "mixed@example.org", "mix"})
		mins = append(mins, 0)
	}
	fromSearchGroup(t, b, arts, mins, "", `UPDATE articles SET date_sent = date_sent || '+00:00' WHERE message_id != '<mix-a@x>'`)
	w0Srv.authorBloom.Store(b)
	t.Cleanup(func() { w0Srv.authorBloom.Store(nil) })
	seen := map[string]int{}
	for _, page := range []string{"1", "2"} {
		body := strings.ToLower(w0Do(t, w0Req{Path: "/search", Form: url.Values{"from": {"mixed@example.org"}, "page": {page}}}).Body.String())
		for _, id := range ids {
			seen[id] += strings.Count(body, "/message/%3c"+strings.Trim(id, "<>")+"%3e")
		}
	}
	for _, id := range ids {
		if seen[id] != 1 {
			t.Errorf("%s shown %d times over pages 1 and 2, want once", id, seen[id])
		}
	}
}
