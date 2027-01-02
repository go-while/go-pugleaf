package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
)

// countReader counts the bytes read from a request body.
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// TestSitePostBodyNeedsLogin: without a valid session a site post goes to /login and its body is
// not read; with one it is.
func TestSitePostBodyNeedsLogin(t *testing.T) {
	_, cookie := w0NewUser(t, false)
	for _, tc := range []struct {
		name   string
		cookie *http.Cookie
		read   bool
	}{{"no cookie", nil, false}, {"unknown session", &http.Cookie{Name: "session_id", Value: "nosuchsession"}, false}, {"login", cookie, true}} {
		body := &countReader{r: strings.NewReader("body=" + strings.Repeat("a", 64<<10))}
		req := httptest.NewRequest(http.MethodPost, routeSitePostSubmit, body)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if tc.cookie != nil {
			req.AddCookie(tc.cookie)
		}
		rec := httptest.NewRecorder()
		w0Srv.Router.ServeHTTP(rec, req)
		if tc.read {
			if rec.Code != http.StatusOK || body.n == 0 {
				t.Errorf("%s: status %d, %d body bytes read, want 200 and the body", tc.name, rec.Code, body.n)
			}
			continue
		}
		if loc := rec.Header().Get("Location"); rec.Code != http.StatusFound || loc != "/login" || body.n != 0 {
			t.Errorf("%s: status %d, Location %q, %d body bytes read, want 302 /login and 0", tc.name, rec.Code, loc, body.n)
		}
	}
}

// TestWebPostSizeSetting: 32 KiB in a new database; the admin page stores 1 KiB..1 MiB.
func TestWebPostSizeSetting(t *testing.T) {
	db := w0DB(t)
	old, err := db.GetConfigValue(config.CFG_KEY_WEBPOSTSIZE)
	if err != nil || old != "32768" {
		t.Fatalf("new database: %s = %q, %v, want 32768", config.CFG_KEY_WEBPOSTSIZE, old, err)
	}
	_, cookie := w0NewUser(t, true)
	set := func(v string) string {
		_, _, failure := adfOptPost(t, cookie, "/admin/settings", url.Values{"setting": {config.FORM_FIELD_WEBPOSTSIZE}, config.FORM_FIELD_WEBPOSTSIZE: {v}})
		return failure
	}
	t.Cleanup(func() { set(old) }) // the form also moves the body cap back
	for _, tc := range []struct {
		v  string
		ok bool
	}{{"1024", true}, {"1048576", true}, {"1048577", false}, {"16777216", false}, {"1023", false}} {
		failure := set(tc.v)
		stored, err := db.GetConfigValue(config.CFG_KEY_WEBPOSTSIZE)
		if err != nil || (failure == "") != tc.ok || (stored == tc.v) != tc.ok {
			t.Errorf("saving %s: error %q, stored %q (%v), want accepted=%t", tc.v, failure, stored, err, tc.ok)
		}
	}
}
