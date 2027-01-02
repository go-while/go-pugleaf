package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/inpaths"
)

// TestInpathsSetting: the admin switch "Record inpaths" stores RecordInpaths, and the
// start-up check of nntp-server and nntp-fetcher (inpaths.Enabled) reads it.
func TestInpathsSetting(t *testing.T) {
	db := w0DB(t)
	old, _ := db.GetConfigValue(config.CFG_KEY_INPATHS)
	t.Cleanup(func() { _ = db.SetConfigValue(config.CFG_KEY_INPATHS, old) })
	if err := db.SetConfigValue(config.CFG_KEY_INPATHS, ""); err != nil {
		t.Fatal(err)
	}
	if inpaths.Enabled(false, db.GetConfigValue) {
		t.Fatal("setting unset and no flag: recorder on")
	}
	_, admin := w0NewUser(t, true)
	field := config.FORM_FIELD_INPATHS
	page := w0Do(t, w0Req{Path: "/admin?tab=settings", Cookies: []*http.Cookie{admin}}).Body.String()
	if !strings.Contains(page, `name="`+field+`" value="true"`) {
		t.Error("settings page has no inpaths switch to turn it on")
	}
	res := w0Do(t, w0Req{Method: http.MethodPost, Path: "/admin/settings", Form: url.Values{"setting": {field}, field: {"true"}}, Cookies: []*http.Cookie{admin}}).Result()
	if v, _ := db.GetConfigValue(config.CFG_KEY_INPATHS); res.StatusCode != http.StatusSeeOther || v != "true" {
		t.Fatalf("POST %s=true: status %d, stored %q", field, res.StatusCode, v)
	}
	if !inpaths.Enabled(false, db.GetConfigValue) {
		t.Error("setting on, no flag: recorder off")
	}
	w0Do(t, w0Req{Method: http.MethodPost, Path: "/admin/settings", Form: url.Values{"setting": {field}, field: {"yes"}}, Cookies: []*http.Cookie{admin}})
	if v, _ := db.GetConfigValue(config.CFG_KEY_INPATHS); v != "true" {
		t.Errorf("invalid value stored: %q", v)
	}
	page = w0Do(t, w0Req{Path: "/admin?tab=settings", Cookies: []*http.Cookie{admin}}).Body.String()
	if !strings.Contains(page, `name="`+field+`" value="false"`) {
		t.Error("settings page has no inpaths switch to turn it off")
	}
}
