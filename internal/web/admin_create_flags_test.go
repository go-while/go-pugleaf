package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestAdminCreateCheckedFlags(t *testing.T) {
	_, admin := w0NewUser(t, true)
	name := w0Name("verifyuser")
	page := w0Do(t, w0Req{Path: "/admin?tab=users", Cookies: []*http.Cookie{admin}})
	for _, f := range []string{"verified", "disabled", "no_posting"} {
		if page.Code != 200 || !strings.Contains(page.Body.String(), `name="`+f+`" value="1"`) {
			t.Fatalf("flag %q missing from form (response %d)", f, page.Code)
		}
	}
	form := url.Values{"username": {name}, "email": {name + "@test.invalid"}, "displayName": {"Verification User"}, "password": {"test-Pass-123!"}, "verified": {"1"}, "disabled": {"1"}, "no_posting": {"1"}}
	r := w0Do(t, w0Req{Method: "POST", Path: "/admin/users", Form: form, Cookies: []*http.Cookie{admin}})
	user, err := w0DB(t).GetUserByUsername(name)
	if r.Code != 303 || err != nil {
		_, x := GetAndClearFlash(admin.Value, "error")
		t.Fatalf("HTTP %d, error %v flash=%q", r.Code, err, x)
	}
	if user.Disabled != 1 || user.NoPosting != 1 || user.Verified != 1 {
		t.Fatalf("flags = %d %d %d", user.Disabled, user.NoPosting, user.Verified)
	}
}
