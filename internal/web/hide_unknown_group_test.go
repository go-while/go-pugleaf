package web

import (
	"net/url"
	"testing"
)

// TestHideUnknownGroup: hide and unhide in an unknown newsgroup report an error and create no
// group database; a bad article number leads back to the escaped group page.
func TestHideUnknownGroup(t *testing.T) {
	_, cookie := w0NewUser(t, true)
	for _, action := range []string{"hide", "unhide"} {
		group := w0Name("nosuchgroup." + action)
		_, success, failure := adfOptPost(t, cookie, "/groups/"+group+"/articles/1/"+action, url.Values{})
		if success != "" || failure == "" {
			t.Errorf("%s: success %q, error %q, want an error", action, success, failure)
		}
		if files := w1AuthGroupDBFiles(t, group); len(files) != 0 {
			t.Errorf("%s created %v", action, files)
		}
	}
	for _, action := range []string{"unhide", "decrement-spam"} {
		resp, _, _ := adfOptPost(t, cookie, "/groups/a%3Fb/articles/x/"+action, url.Values{})
		if loc := resp.Header.Get("Location"); loc != "/groups/a%3Fb" {
			t.Errorf("%s: Location %q, want /groups/a%%3Fb", action, loc)
		}
	}
}
