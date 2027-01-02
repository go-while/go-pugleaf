package web

// Tests of the bulk settings of /admin?tab=newsgroups (plan admin-bulk-group-settings): one POST
// to /admin/newsgroups/bulk-settings sets expiry days, max articles, posting status and max
// article size of the selected newsgroups. Blank fields stay unchanged, only the selected rows
// and the given columns change, and bad input changes nothing.

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// absSettings are the columns of one newsgroups row the bulk settings may touch, plus active,
// which they must not.
type absSettings struct {
	ExpiryDays  int
	MaxArticles int
	MaxArtSize  int
	Status      string
	Active      bool
}

// absBaseline is what absGroup writes into every new row, so a change shows against it.
var absBaseline = absSettings{ExpiryDays: 7, MaxArticles: 100, MaxArtSize: 5000, Status: "y", Active: true}

// absGroup inserts an active newsgroup with the absBaseline settings and returns its name.
func absGroup(t *testing.T) string {
	t.Helper()
	name := w0Name("absgrp")
	if _, err := database.RetryableExec(w0DB(t).GetMainDB(),
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, expiry_days, max_articles, max_art_size, status, hierarchy) VALUES (?, '', 0, 0, ?, ?, ?, ?, ?, ?)",
		name, absBaseline.Active, absBaseline.ExpiryDays, absBaseline.MaxArticles, absBaseline.MaxArtSize, absBaseline.Status,
		database.ExtractHierarchyFromGroupName(name)); err != nil {
		t.Fatalf("insert newsgroup %s: %v", name, err)
	}
	return name
}

// absRead returns the settings of name from the main database.
func absRead(t *testing.T, name string) absSettings {
	t.Helper()
	var s absSettings
	if err := database.RetryableQueryRowScan(w0DB(t).GetMainDB(),
		"SELECT expiry_days, max_articles, max_art_size, status, active FROM newsgroups WHERE name = ?",
		[]interface{}{name}, &s.ExpiryDays, &s.MaxArticles, &s.MaxArtSize, &s.Status, &s.Active); err != nil {
		t.Fatalf("read settings of %s: %v", name, err)
	}
	return s
}

// absExpect fails unless every named group has exactly want.
func absExpect(t *testing.T, what string, want absSettings, names ...string) {
	t.Helper()
	for _, name := range names {
		if got := absRead(t, name); got != want {
			t.Errorf("%s: %s has %+v, want %+v", what, name, got, want)
		}
	}
}

// absPost posts form to the bulk settings route as cookie (nil: anonymous) and returns the
// response plus the success and error flash the handler left for that session.
func absPost(t *testing.T, cookie *http.Cookie, form url.Values) (rec *absResponse, success, failure string) {
	t.Helper()
	req := w0Req{Method: http.MethodPost, Path: "/admin/newsgroups/bulk-settings?tab=newsgroups", Form: form}
	if cookie != nil {
		req.Cookies = []*http.Cookie{cookie}
	}
	r := w0Do(t, req)
	rec = &absResponse{Code: r.Code, Location: r.Header().Get("Location")}
	if cookie != nil {
		success, _ = GetAndClearFlash(cookie.Value, "success")
		_, failure = GetAndClearFlash(cookie.Value, "error")
	}
	return rec, success, failure
}

// absResponse is the part of a recorded response the bulk settings tests look at.
type absResponse struct {
	Code     int
	Location string
}

// absForm builds a bulk settings form selecting names, with the given fields.
func absForm(names []string, fields map[string]string) url.Values {
	form := url.Values{"newsgroups": names}
	for k, v := range fields {
		form.Set(k, v)
	}
	return form
}

// TestAdminBulkSettingsAccess: an anonymous and a non-admin POST are sent away and change nothing.
func TestAdminBulkSettingsAccess(t *testing.T) {
	g := absGroup(t)
	form := absForm([]string{g}, map[string]string{"expiry_days": "30", "status": "n"})

	rec, _, _ := absPost(t, nil, form)
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Location, "/login") {
		t.Errorf("anonymous POST = %d to %q, want 303 to /login", rec.Code, rec.Location)
	}
	absExpect(t, "after an anonymous POST", absBaseline, g)

	_, user := w0NewUser(t, false)
	rec, success, failure := absPost(t, user, form)
	if rec.Code != http.StatusSeeOther || rec.Location != "/profile" {
		t.Errorf("non-admin POST = %d to %q, want 303 to /profile", rec.Code, rec.Location)
	}
	if success != "" || failure != "Access denied" {
		t.Errorf("non-admin POST: flash success %q error %q, want only 'Access denied'", success, failure)
	}
	absExpect(t, "after a non-admin POST", absBaseline, g)
}

// TestAdminBulkSettingsEachField: each field alone changes only its column, and only for the
// selected groups; a group that is not selected keeps everything.
func TestAdminBulkSettingsEachField(t *testing.T) {
	_, admin := w0NewUser(t, true)
	cases := []struct {
		field, value string
		apply        func(*absSettings)
		label        string
	}{
		{"expiry_days", "30", func(s *absSettings) { s.ExpiryDays = 30 }, "expiry days = 30"},
		{"expiry_days", "0", func(s *absSettings) { s.ExpiryDays = 0 }, "expiry days = 0"},
		{"max_articles", "2500", func(s *absSettings) { s.MaxArticles = 2500 }, "max articles = 2500"},
		{"status", "m", func(s *absSettings) { s.Status = "m" }, "posting status = m"},
		{"status", "n", func(s *absSettings) { s.Status = "n" }, "posting status = n"},
		{"max_art_size", "2147483647", func(s *absSettings) { s.MaxArtSize = 2147483647 }, "max article size = 2147483647"},
	}
	for _, tc := range cases {
		t.Run(tc.field+"="+tc.value, func(t *testing.T) {
			a, b, other := absGroup(t), absGroup(t), absGroup(t)
			rec, success, failure := absPost(t, admin, absForm([]string{a, b}, map[string]string{tc.field: tc.value}))
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("POST = %d, want 303", rec.Code)
			}
			if failure != "" {
				t.Fatalf("unexpected error flash %q", failure)
			}
			if want := "Set " + tc.label + " for 2 newsgroups"; success != want {
				t.Errorf("success flash %q, want %q", success, want)
			}
			want := absBaseline
			tc.apply(&want)
			absExpect(t, "selected", want, a, b)
			absExpect(t, "not selected", absBaseline, other)
		})
	}
}

// TestAdminBulkSettingsCombined: all four fields in one POST, with surrounding blanks trimmed.
func TestAdminBulkSettingsCombined(t *testing.T) {
	_, admin := w0NewUser(t, true)
	a, b, other := absGroup(t), absGroup(t), absGroup(t)
	rec, success, failure := absPost(t, admin, absForm([]string{a, b}, map[string]string{
		"expiry_days": " 14 ", "max_articles": "0", "status": "m", "max_art_size": "65536",
	}))
	if rec.Code != http.StatusSeeOther || failure != "" {
		t.Fatalf("POST = %d, error flash %q; want 303 without an error", rec.Code, failure)
	}
	want := "Set expiry days = 14, max articles = 0, posting status = m, max article size = 65536 for 2 newsgroups"
	if success != want {
		t.Errorf("success flash %q, want %q", success, want)
	}
	absExpect(t, "selected", absSettings{ExpiryDays: 14, MaxArticles: 0, MaxArtSize: 65536, Status: "m", Active: true}, a, b)
	absExpect(t, "not selected", absBaseline, other)
}

// TestAdminBulkSettingsRejected: bad values, an empty selection, nothing to change and too many
// names are refused with an error flash, and no row changes, not even for the valid fields of
// the same POST.
func TestAdminBulkSettingsRejected(t *testing.T) {
	_, admin := w0NewUser(t, true)
	g := absGroup(t)

	many := make([]string, 0, adminBulkSettingsMaxNames+1)
	many = append(many, g)
	for i := 1; i <= adminBulkSettingsMaxNames; i++ {
		many = append(many, fmt.Sprintf("absmany.t%d", i))
	}

	cases := []struct {
		name   string
		names  []string
		fields map[string]string
		want   string // part of the error flash
	}{
		{"status x", []string{g}, map[string]string{"expiry_days": "30", "status": "x"}, "Invalid posting status"},
		{"status j", []string{g}, map[string]string{"status": "j"}, "Invalid posting status"},
		{"status redirect", []string{g}, map[string]string{"status": "=alt.test"}, "Invalid posting status"},
		{"status upper", []string{g}, map[string]string{"status": "Y"}, "Invalid posting status"},
		{"negative expiry", []string{g}, map[string]string{"expiry_days": "-1"}, "Invalid expiry days"},
		{"text max articles", []string{g}, map[string]string{"max_articles": "ten", "status": "n"}, "Invalid max articles"},
		{"fraction size", []string{g}, map[string]string{"max_art_size": "1.5"}, "Invalid max article size"},
		{"size above int32", []string{g}, map[string]string{"max_art_size": "2147483648"}, "Invalid max article size"},
		{"huge expiry", []string{g}, map[string]string{"expiry_days": "99999999999999999999999"}, "Invalid expiry days"},
		{"sql in value", []string{g}, map[string]string{"expiry_days": "1; DROP TABLE newsgroups"}, "Invalid expiry days"},
		{"no selection", nil, map[string]string{"expiry_days": "30"}, "No newsgroups selected"},
		{"blank selection", []string{"", "  "}, map[string]string{"expiry_days": "30"}, "No newsgroups selected"},
		{"nothing to change", []string{g}, map[string]string{"expiry_days": " ", "status": ""}, "Nothing to change"},
		{"one name over the cap", many, map[string]string{"expiry_days": "30"}, fmt.Sprintf("Too many newsgroups selected: %d", adminBulkSettingsMaxNames+1)},
		{"only unknown names", []string{"absunknown.t1", "absunknown.t2"}, map[string]string{"expiry_days": "30"}, "none of the selected newsgroups exist"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, success, failure := absPost(t, admin, absForm(tc.names, tc.fields))
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("POST = %d, want 303", rec.Code)
			}
			if success != "" {
				t.Errorf("unexpected success flash %q", success)
			}
			if !strings.Contains(failure, tc.want) {
				t.Errorf("error flash %q, want it to contain %q", failure, tc.want)
			}
			absExpect(t, "after a rejected POST", absBaseline, g)
		})
	}
}

// TestAdminBulkSettingsNames: duplicate and padded names count once, unknown names are not
// counted, and a hostile name is only ever a bound value: no other row changes.
func TestAdminBulkSettingsNames(t *testing.T) {
	_, admin := w0NewUser(t, true)
	a, other := absGroup(t), absGroup(t)
	hostile := "x') OR 1=1; UPDATE newsgroups SET status = 'x'; --"
	names := []string{a, " " + a + " ", a, "absunknown.t3", hostile, "' OR name LIKE '%"}
	rec, success, failure := absPost(t, admin, absForm(names, map[string]string{"status": "n", "max_articles": "7"}))
	if rec.Code != http.StatusSeeOther || failure != "" {
		t.Fatalf("POST = %d, error flash %q; want 303 without an error", rec.Code, failure)
	}
	want := "Set max articles = 7, posting status = n for 1 newsgroups (3 of the selected newsgroups do not exist)"
	if success != want {
		t.Errorf("success flash %q, want %q", success, want)
	}
	changed := absBaseline
	changed.Status = "n"
	changed.MaxArticles = 7
	absExpect(t, "selected", changed, a)
	absExpect(t, "not selected", absBaseline, other)
}

// TestAdminBulkSettingsRedirect: the redirect keeps the search, the description flag and the
// page of the form, query-encoded, on success and on error alike.
func TestAdminBulkSettingsRedirect(t *testing.T) {
	_, admin := w0NewUser(t, true)
	g := absGroup(t)
	keep := map[string]string{"search": "abs & grp#1", "search_description": "on", "ng_page": "3"}
	wantLoc := "/admin?tab=newsgroups&" + url.Values{
		"search": {"abs & grp#1"}, "search_description": {"on"}, "ng_page": {"3"},
	}.Encode()

	ok := map[string]string{"expiry_days": "9"}
	bad := map[string]string{"expiry_days": "-9"}
	for k, v := range keep {
		ok[k] = v
		bad[k] = v
	}
	for name, fields := range map[string]map[string]string{"success": ok, "error": bad} {
		rec, _, _ := absPost(t, admin, absForm([]string{g}, fields))
		if rec.Code != http.StatusSeeOther || rec.Location != wantLoc {
			t.Errorf("%s: POST = %d to %q, want 303 to %q", name, rec.Code, rec.Location, wantLoc)
		}
	}
	want := absBaseline
	want.ExpiryDays = 9
	absExpect(t, "after the valid POST", want, g)
}

// TestAdminBulkSettingsTemplate: the newsgroups tab has the settings block inside the bulk
// form, with the four fields and a button posting to the bulk settings route.
func TestAdminBulkSettingsTemplate(t *testing.T) {
	_, admin := w0NewUser(t, true)
	g := absGroup(t)
	body := adminPagesGet(t, admin, "/admin?"+url.Values{"tab": {"newsgroups"}, "search": {g}}.Encode())
	form := shellPart(body, `<form method="POST" id="bulkActionsForm">`, "</form>")
	if form == "" {
		t.Fatal("the page has no bulk actions form")
	}
	block := shellPart(form, `<fieldset id="bulkSettings"`, "</fieldset>")
	if block == "" {
		t.Fatal("the bulk form has no settings block")
	}
	for _, want := range []string{
		"Settings for selected",
		`id="bulk_expiry_days" name="expiry_days"`,
		`id="bulk_max_articles" name="max_articles"`,
		`id="bulk_status" name="status"`,
		`id="bulk_max_art_size" name="max_art_size"`,
		`<option value="" selected>(unchanged)</option>`,
		`<option value="y">`, `<option value="m">`, `<option value="n">`,
		`formaction="/admin/newsgroups/bulk-settings?tab=newsgroups"`,
		`onclick="return confirmBulkAction('settings')"`,
	} {
		if !strings.Contains(block, want) {
			t.Errorf("settings block lacks %q", want)
		}
	}
	for _, unwanted := range []string{`<option value="j">`, `<option value="x">`, `<option value="=`} {
		if strings.Contains(block, unwanted) {
			t.Errorf("settings block offers %q, which the bulk route rejects", unwanted)
		}
	}
	if !strings.Contains(body, "document.getElementById('bulkSettings')") || !strings.Contains(body, "settings.hidden =") {
		t.Error("the script does not hide the settings block while nothing is selected")
	}

	// Enter in a settings field submits the form through its default button, the first submit
	// button in tree order: that must be the settings action, not Enable Selected.
	i := strings.Index(form, `type="submit"`)
	if i < 0 {
		t.Fatal("the bulk form has no submit button")
	}
	start := strings.LastIndex(form[:i], "<button")
	end := strings.Index(form[i:], ">")
	if start < 0 || end < 0 {
		t.Fatalf("cannot isolate the first submit button: %.200q", form[i:])
	}
	first := form[start : i+end]
	if !strings.Contains(first, `formaction="/admin/newsgroups/bulk-settings?tab=newsgroups"`) ||
		!strings.Contains(first, `value="settings"`) {
		t.Errorf("the default (first) submit button of the bulk form is not the settings action: %q", first)
	}
	// It must stay rendered (some browsers skip a non-rendered default button): visually
	// hidden, never the hidden attribute or display:none.
	rest := strings.NewReplacer(`class="visually-hidden"`, "", `aria-hidden="true"`, "").Replace(first)
	if !strings.Contains(first, `class="visually-hidden"`) || strings.Contains(rest, "hidden") || strings.Contains(rest, "display") {
		t.Errorf("the default button must be visually hidden but rendered: %q", first)
	}
}
