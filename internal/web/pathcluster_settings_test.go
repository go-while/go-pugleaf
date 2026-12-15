package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
)

// TestPathClusterSetting (plan peer-fallback-feed, cluster): the settings form stores
// PathCluster, an empty value turns it off, a value that is not one Path identity is refused
// with the stored value unchanged, and the settings page shows the form.
func TestPathClusterSetting(t *testing.T) {
	db := w0DB(t)
	_, cookie := w0NewUser(t, true)
	old, err := db.GetConfigValue(config.CFG_KEY_PATHCLUSTER)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.SetConfigValue(config.CFG_KEY_PATHCLUSTER, old); err != nil {
			t.Errorf("restoring %s: %v", config.CFG_KEY_PATHCLUSTER, err)
		}
	})
	field := config.FORM_FIELD_PATHCLUSTER
	post := func(value string) {
		t.Helper()
		res := w0Do(t, w0Req{
			Method:  http.MethodPost,
			Path:    "/admin/settings",
			Form:    url.Values{"setting": {field}, field: {value}},
			Cookies: []*http.Cookie{cookie},
		}).Result()
		if res.StatusCode != http.StatusSeeOther {
			t.Fatalf("POST %s %q: status %d, want 303", field, value, res.StatusCode)
		}
	}
	post("cl.pathcluster.invalid")
	if got := db.PathCluster(); got != "cl.pathcluster.invalid" {
		t.Fatalf("PathCluster after saving = %q", got)
	}
	page := w0Do(t, w0Req{Path: "/admin?tab=settings", Cookies: []*http.Cookie{cookie}}).Body.String()
	if !strings.Contains(page, `name="`+field+`"`) || !strings.Contains(page, `value="cl.pathcluster.invalid"`) {
		t.Errorf("settings page has no %s form with the stored value", field)
	}
	for _, bad := range []string{"a!b", "a b", "a,b"} {
		post(bad)
		if v, err := db.GetConfigValue(config.CFG_KEY_PATHCLUSTER); err != nil || v != "cl.pathcluster.invalid" {
			t.Errorf("after the refused value %q: %q, %v; want the old value kept", bad, v, err)
		}
	}
	post("")
	if got := db.PathCluster(); got != "" {
		t.Errorf("PathCluster after clearing = %q, want off", got)
	}
}
