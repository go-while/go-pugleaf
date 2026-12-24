package web

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestAdminCreateNewsgroupStatus (plan newsgroup-empty-status): the "Add Newsgroup" form
// offers a Status select (y selected), the create handler stores "y" when no status is
// posted and the posted one otherwise, and refuses an invalid status without creating a
// row. Until this plan the handler stored an empty status, and NNTP intake (which keeps
// only active groups with status y, m or n) dropped every article for the new group.
func TestAdminCreateNewsgroupStatus(t *testing.T) {
	db := w0DB(t)
	_, cookie := w0NewUser(t, true)

	page := w0Do(t, w0Req{Path: "/admin?tab=newsgroups", Cookies: []*http.Cookie{cookie}})
	body := page.Body.String()
	for _, want := range []string{
		`id="newsgroup_status" name="status"`,
		`<option value="y" selected>`,
	} {
		if page.Code != http.StatusOK || !strings.Contains(body, want) {
			t.Fatalf("create form: %q missing (response %d)", want, page.Code)
		}
	}

	for _, tc := range []struct {
		label string
		form  url.Values
		want  string
	}{
		{"no status field", url.Values{"active": {"on"}}, "y"},
		{"blank status", url.Values{"active": {"on"}, "status": {" "}}, "y"},
		{"y", url.Values{"active": {"on"}, "status": {"y"}}, "y"},
		{"m", url.Values{"active": {"on"}, "status": {"m"}}, "m"},
		{"n", url.Values{"active": {"on"}, "status": {"n"}}, "n"},
	} {
		name := w0Name("ngcreatestatus")
		tc.form.Set("name", name)
		_, success, failure := adfOptPost(t, cookie, "/admin/newsgroups", tc.form)
		if failure != "" || !strings.Contains(success, "created successfully") {
			t.Fatalf("%s: create %s: success=%q error=%q", tc.label, name, success, failure)
		}
		g, err := db.GetIntakeGroup(name)
		if err != nil {
			t.Fatalf("%s: GetIntakeGroup %s: %v", tc.label, name, err)
		}
		if g.Status != tc.want {
			t.Errorf("%s: stored status %q, want %q", tc.label, g.Status, tc.want)
		}
		// The intake view of the row: an active group with status y, m or n is kept by
		// intakeGroupDecision (internal/processor/intake.go).
		if !g.Active || (g.Status != "y" && g.Status != "m" && g.Status != "n") {
			t.Errorf("%s: intake row active=%v status=%q would drop every article", tc.label, g.Active, g.Status)
		}
	}

	for _, bad := range []string{"q", "yy", "Y"} {
		name := w0Name("ngcreatebad")
		_, success, failure := adfOptPost(t, cookie, "/admin/newsgroups",
			url.Values{"name": {name}, "active": {"on"}, "status": {bad}})
		if success != "" || !strings.Contains(failure, "Invalid status value") {
			t.Errorf("status %q: success=%q error=%q, want an 'Invalid status value' error", bad, success, failure)
		}
		if _, err := db.MainDBGetNewsgroup(name); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("status %q left a row for %s (lookup err %v)", bad, name, err)
		}
	}

	// A non-admin cannot create a group, with or without a status.
	_, user := w0NewUser(t, false)
	name := w0Name("ngcreatenonadmin")
	w0Do(t, w0Req{Method: http.MethodPost, Path: "/admin/newsgroups",
		Form: url.Values{"name": {name}, "status": {"y"}}, Cookies: []*http.Cookie{user}})
	if _, err := db.MainDBGetNewsgroup(name); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("non-admin create left a row for %s (lookup err %v)", name, err)
	}
}
