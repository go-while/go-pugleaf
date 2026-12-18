package web

import (
	"net/url"
	"strings"
	"testing"
)

// TestWebformsGroupEditKeepsBulkLimits (issues.md #26): the single-group edit form and
// handler take the limits of the bulk change (0..MaxInt32), so a description-only edit of a
// group with bulk values of 730 days and 50,000 articles works and keeps them.
func TestWebformsGroupEditKeepsBulkLimits(t *testing.T) {
	_, admin := w0NewUser(t, true)
	g := absGroup(t)
	bulk := absSettings{ExpiryDays: 730, MaxArticles: 50000, MaxArtSize: 50000000, Status: "y", Active: true}
	fields := map[string]string{"expiry_days": "730", "max_articles": "50000", "max_art_size": "50000000"}
	if _, _, failure := absPost(t, admin, absForm([]string{g}, fields)); failure != "" {
		t.Fatalf("bulk change of %s: %s", g, failure)
	}

	body := adminPagesGet(t, admin, "/admin?"+url.Values{"tab": {"newsgroups"}, "search": {g}}.Encode())
	for _, id := range []string{"edit_expiry_days", "edit_max_articles", "edit_max_art_size"} {
		if tag := shellPart(body, `id="`+id+`"`, ">"); !strings.Contains(tag, `max="2147483647"`) {
			t.Errorf("input %s = %q, want max=\"2147483647\" like the bulk form", id, tag)
		}
	}

	edit := url.Values{"name": {g}, "description": {"webforms desc"}, "status": {"y"}, "active": {"on"}}
	for k, v := range fields {
		edit.Set(k, v)
	}
	if _, _, failure := adfOptPost(t, admin, "/admin/newsgroups/update", edit); failure != "" {
		t.Fatalf("description-only edit of %s: %s", g, failure)
	}
	absExpect(t, "after a description-only edit", bulk, g)

	// Over MaxInt32 is refused like in the bulk change.
	edit.Set("expiry_days", "2147483648")
	if _, _, failure := adfOptPost(t, admin, "/admin/newsgroups/update", edit); failure != "Invalid expiry days" {
		t.Errorf("expiry_days 2147483648: error %q, want 'Invalid expiry days'", failure)
	}
	absExpect(t, "after expiry_days 2147483648", bulk, g)
}
