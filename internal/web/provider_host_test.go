package web

import (
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// TestProviderHostCheck: creating and updating a provider takes only an IP address or a host name
// as host, and as proxy host when the proxy is on.
func TestProviderHostCheck(t *testing.T) {
	db := w0DB(t)
	_, cookie := w0NewUser(t, true)
	name := w0Name("provhost")
	form := func(host, proxyHost string) url.Values {
		f := url.Values{"name": {name}, "host": {host}, "port": {"119"}}
		if proxyHost != "" {
			f.Set("proxy_enabled", "on")
			f.Set("proxy_type", "socks5")
			f.Set("proxy_host", proxyHost)
			f.Set("proxy_port", "9050")
		}
		return f
	}
	bad := []url.Values{form("../outside", ""), form("nntp://news.test.invalid", ""), form("news.test.invalid:119", ""), form("news.test.invalid", "127.0.0.1/8")}
	for _, f := range bad {
		if _, success, failure := adfOptPost(t, cookie, "/admin/providers", f); success != "" || !strings.Contains(failure, "Invalid host") {
			t.Errorf("create %v: success %q, error %q", f, success, failure)
		}
		if p, err := db.GetProviderByName(name); err != nil || p != nil {
			t.Fatalf("create %v: stored %v, %v", f, p, err)
		}
	}
	if _, success, failure := adfOptPost(t, cookie, "/admin/providers", form("abc.onion", "127.0.0.1")); success == "" {
		t.Fatalf("create: error %q", failure)
	}
	p, err := db.GetProviderByName(name)
	if err != nil || p == nil {
		t.Fatalf("GetProviderByName = %v, %v", p, err)
	}
	t.Cleanup(func() { _ = db.DeleteProvider(int(p.ID)) })
	for _, f := range bad {
		f.Set("id", strconv.FormatInt(p.ID, 10))
		if _, success, failure := adfOptPost(t, cookie, "/admin/providers/update", f); success != "" || !strings.Contains(failure, "Invalid host") {
			t.Errorf("update %v: success %q, error %q", f, success, failure)
		}
	}
	if p, err = db.GetProviderByID(p.ID); err != nil || p.Host != "abc.onion" || p.ProxyHost != "127.0.0.1" {
		t.Errorf("after the refused updates: %+v, %v", p, err)
	}
}
