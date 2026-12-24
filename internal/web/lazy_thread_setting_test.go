package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
)

// TestLazyThreadingAdminSwitch: the admin settings page stores LazyThreading as "true" or
// "false", refuses any other value and shows the switch with the restart note.
func TestLazyThreadingAdminSwitch(t *testing.T) {
	db := w0DB(t)
	old, _ := db.GetConfigValue(config.CFG_KEY_LAZY_THREADING)
	t.Cleanup(func() { _ = db.SetConfigValue(config.CFG_KEY_LAZY_THREADING, old) })
	if err := db.SetConfigValue(config.CFG_KEY_LAZY_THREADING, "false"); err != nil {
		t.Fatal(err)
	}

	_, admin := w0NewUser(t, true)
	field := config.FORM_FIELD_LAZY_THREADING
	post := func(value string) *http.Response {
		t.Helper()
		return w0Do(t, w0Req{Method: http.MethodPost, Path: "/admin/settings", Form: url.Values{"setting": {field}, field: {value}}, Cookies: []*http.Cookie{admin}}).Result()
	}
	page := w0Do(t, w0Req{Path: "/admin?tab=settings", Cookies: []*http.Cookie{admin}}).Body.String()
	if !strings.Contains(page, `name="`+field+`" value="true"`) || !strings.Contains(page, "reads this at start") {
		t.Error("settings page (off) has no lazy threading switch on with the restart note")
	}

	if res := post("true"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST %s=true: status %d", field, res.StatusCode)
	}
	if v, _ := db.GetConfigValue(config.CFG_KEY_LAZY_THREADING); v != "true" {
		t.Fatalf("POST %s=true: stored %q", field, v)
	}
	post("yes")
	if v, _ := db.GetConfigValue(config.CFG_KEY_LAZY_THREADING); v != "true" {
		t.Errorf("invalid value stored: %q", v)
	}
	page = w0Do(t, w0Req{Path: "/admin?tab=settings", Cookies: []*http.Cookie{admin}}).Body.String()
	if !strings.Contains(page, `name="`+field+`" value="false"`) {
		t.Error("settings page (on) has no lazy threading switch off")
	}

	post("false")
	if v, _ := db.GetConfigValue(config.CFG_KEY_LAZY_THREADING); v != "false" {
		t.Errorf("POST %s=false: stored %q", field, v)
	}
}
