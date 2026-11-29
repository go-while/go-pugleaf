package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestSearchDefaultFindsGroup(t *testing.T) {
	group := w0NewGroup(t, true)
	if _, err := w0DB(t).GetMainDB().Exec("UPDATE newsgroups SET last_article = NULL, message_count = NULL WHERE name = ?", group); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"groups", ""} {
		form := url.Values{"q": {group}}
		if mode != "" {
			form.Set("searchType", mode)
		}
		rec := w0Do(t, w0Req{Path: "/search", Form: form})
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "href=\"/groups/"+group+"\"") {
			t.Errorf("search type %q: status %d, missing group %s", mode, rec.Code, group)
		}
	}
}
