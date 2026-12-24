package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// TestCopyXrefSettingRefusedWithGroups (docs/copy-xref-mode.md): while a newsgroup holds
// articles (here: an inactive test group with last_article 1) the settings tab shows
// copy/xref mode off with a disabled control, and the enable handler refuses (the bit stays
// off). The shared test DB is never switched on: the mode is permanent. The handler is
// called directly, so the test does not depend on its route.
func TestCopyXrefSettingRefusedWithGroups(t *testing.T) {
	db := w0DB(t)
	_, cookie := w0NewUser(t, true)
	group := w0NewGroup(t, false)
	if _, err := database.RetryableExec(db.GetMainDB(), "UPDATE newsgroups SET last_article = 1 WHERE name = ?", group); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := database.RetryableExec(db.GetMainDB(), "UPDATE newsgroups SET last_article = 0 WHERE name = ?", group); err != nil {
			t.Errorf("reset %s: %v", group, err)
		}
	})

	page := w0Do(t, w0Req{Path: "/admin?tab=settings", Cookies: []*http.Cookie{cookie}}).Body.String()
	if !strings.Contains(page, `action="/admin/settings/copy-xref-mode"`) || !strings.Contains(page, "only while no newsgroup holds articles") {
		t.Errorf("settings page has no disabled copy/xref mode control")
	}

	for _, confirm := range []string{"", "on"} {
		form := url.Values{}
		if confirm != "" {
			form.Set("confirm", confirm)
		}
		req := httptest.NewRequest(http.MethodPost, "/admin/settings/copy-xref-mode", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		w0Srv.adminEnableCopyXrefMode(NewTestContext(rec, req))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin?tab=settings" {
			t.Errorf("confirm=%q: status %d Location %q, want 303 to the settings tab", confirm, rec.Code, rec.Header().Get("Location"))
		}
		if on, err := db.IsCopyXrefMode(); err != nil || on {
			t.Fatalf("confirm=%q: IsCopyXrefMode = %v, %v after a refused enable; want off", confirm, on, err)
		}
	}
	page = w0Do(t, w0Req{Path: "/admin?tab=settings", Cookies: []*http.Cookie{cookie}}).Body.String()
	if !strings.Contains(page, "Copy/xref mode not enabled: copy/xref mode can only be enabled while no newsgroup holds articles") {
		t.Errorf("settings page shows no refusal message after enabling with a newsgroup")
	}
}
