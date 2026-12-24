package web

// Test of plan group-search-cache: the admin newsgroup handlers clear the group search (result
// cache and snapshot), so /groups?q= shows an admin change at once. It uses only names that
// existed before the plan, so it also runs on the base commit (where it fails: the snapshot
// answered for groupSearchTTL after an admin change).

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// gscListed reports whether /groups?q=term lists group.
func gscListed(t *testing.T, term, group string) bool {
	t.Helper()
	rec := w0Do(t, w0Req{Path: "/groups?" + url.Values{"q": {term}}.Encode()})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /groups?q=%s: status %d", term, rec.Code)
	}
	return strings.Contains(rec.Body.String(), `href="/groups/`+group+`/threads"`)
}

func TestGroupSearchAdminChangesShowAtOnce(t *testing.T) {
	_, cookie := w0NewUser(t, true)
	seq := w0Seq.Add(1)
	term := fmt.Sprintf("gscadm%d", seq)
	toggled, created := term+".toggled", term+".created"
	gsGroup(t, toggled, false)

	post := func(path string, form url.Values) {
		t.Helper()
		_, success, failure := adfOptPost(t, cookie, path, form)
		if failure != "" || success == "" {
			t.Fatalf("POST %s %v: success=%q error=%q", path, form, success, failure)
		}
	}
	step := func(what, group string, want bool) {
		t.Helper()
		// Twice: the first answer may come from a scan, the second from the cache.
		for i := range 2 {
			if got := gscListed(t, term, group); got != want {
				t.Fatalf("%s: /groups?q=%s lists %s = %v on search %d, want %v", what, term, group, got, i+1, want)
			}
		}
	}

	step("inactive group", toggled, false)
	post("/admin/newsgroups/toggle", url.Values{"name": {toggled}})
	step("after the admin toggle (activate)", toggled, true)
	post("/admin/newsgroups", url.Values{"name": {created}, "active": {"on"}})
	step("after the admin create", created, true)
	post("/admin/newsgroups/bulk-disable", url.Values{"newsgroups": {toggled, created}})
	step("after the admin bulk disable", created, false)
	step("after the admin bulk disable", toggled, false)
	post("/admin/newsgroups/bulk-enable", url.Values{"newsgroups": {created}})
	step("after the admin bulk enable", created, true)
	post("/admin/newsgroups/update", url.Values{"name": {created}})
	step("after the admin update (no active box)", created, false)
	post("/admin/newsgroups/update", url.Values{"name": {created}, "description": {term + " fresh description"}, "active": {"on"}})
	step("after the admin update (active)", created, true)
	if body := w0Do(t, w0Req{Path: "/groups?q=" + term}).Body.String(); !strings.Contains(body, term+" fresh description") {
		t.Errorf("after the admin update: /groups?q=%s lacks the new description", term)
	}
	post("/admin/newsgroups/toggle", url.Values{"name": {created}})
	step("after the admin toggle (deactivate)", created, false)
}
