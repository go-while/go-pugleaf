package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestSearchDefaultFindsGroup: the group name search of /groups finds a group without article
// counters (NULL last_article and message_count), by its full name and by a part of it.
func TestSearchDefaultFindsGroup(t *testing.T) {
	group := w0NewGroup(t, true)
	if _, err := w0DB(t).GetMainDB().Exec("UPDATE newsgroups SET last_article = NULL, message_count = NULL WHERE name = ?", group); err != nil {
		t.Fatal(err)
	}
	w0Srv.groupSearch.invalidate()
	for _, q := range []string{group, strings.TrimPrefix(group, "w0")} {
		rec := w0Do(t, w0Req{Path: "/groups", Form: url.Values{"q": {q}}})
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "href=\"/groups/"+group+"/threads\"") {
			t.Errorf("q %q: status %d, missing group %s", q, rec.Code, group)
		}
	}
}
