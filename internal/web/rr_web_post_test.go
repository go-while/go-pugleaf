package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// TestRRWebPostGroupStatus: a web post is refused by every group whose status refuses a posted
// article on NNTP too ('j', an alias "=other.group", an empty status), not only by 'n' and 'x'.
func TestRRWebPostGroupStatus(t *testing.T) {
	flWebPostSetup(t)
	for _, status := range []string{"j", "=rr.other.group", "", "n", "x"} {
		group := w0NewGroup(t, true)
		if _, err := database.RetryableExec(w0DB(t).GetMainDB(), "UPDATE newsgroups SET status = ? WHERE name = ?", status, group); err != nil {
			t.Fatal(err)
		}
		body := flWebSubmit(t, false, url.Values{"subject": {"rr status"}, "body": {"b"}, "newsgroups": {group}})
		if !strings.Contains(body, "does not allow posting") {
			t.Errorf("status %q: no refusal: %q", status, lo1HandShorten(body))
		}
		lo1HandDrainPostQueue()
	}
}

// TestRRWebPostGroupSizeLimit: the group's max_art_size counts the headers too, as on NNTP. The
// refused post does not start the user's back-off: the next one is queued.
func TestRRWebPostGroupSizeLimit(t *testing.T) {
	flWebPostSetup(t)
	text := strings.Repeat("rr size line\n", 100) + "end"
	_, cookie := w0NewUser(t, false)
	for _, tc := range []struct {
		limit int
		want  string
	}{
		{len(text) + 50, "takes messages of at most"},
		{len(text) + 5000, "queued for posting"},
	} {
		group := w0NewGroup(t, true)
		if _, err := database.RetryableExec(w0DB(t).GetMainDB(), "UPDATE newsgroups SET max_art_size = ? WHERE name = ?", tc.limit, group); err != nil {
			t.Fatal(err)
		}
		rec := w0Do(t, w0Req{Method: http.MethodPost, Path: "/SitePostSubmit", Cookies: []*http.Cookie{cookie},
			Form: url.Values{"subject": {"rr size"}, "body": {text}, "newsgroups": {group}}})
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("body of %d bytes, limit %d: answer lacks %q: %q", len(text), tc.limit, tc.want, lo1HandShorten(rec.Body.String()))
		}
	}
}
