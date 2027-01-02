package web

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
)

// TestRRSpamFlagHiddenArticle: for a user a hidden article (1) is as missing as one that does
// not exist (999); an admin can flag it.
func TestRRSpamFlagHiddenArticle(t *testing.T) {
	f := adfHideSeed(t)
	groupDB, err := w0DB(t).GetGroupDB(f.group)
	if err != nil {
		t.Fatal(err)
	}
	defer groupDB.Return()
	_, user := w0NewUser(t, false)
	_, admin := w0NewUser(t, true)
	const missing = "Article not found"
	for _, tc := range []struct {
		who     string
		cookie  *http.Cookie
		num     int64
		failure string
		spam    int // counter of the article afterwards
	}{
		{"user", user, 999, missing, 0},
		{"user", user, 1, missing, 1},
		{"user", user, 2, "", 1},
		{"admin", admin, 1, "", 2},
	} {
		_, _, failure := adfOptPost(t, tc.cookie, fmt.Sprintf("/groups/%s/articles/%d/spam", f.group, tc.num), url.Values{})
		if failure != tc.failure {
			t.Errorf("%s flags %d: error %q, want %q", tc.who, tc.num, failure, tc.failure)
		}
		if spam, _, err := w0DB(t).GetArticleFlags(groupDB, tc.num); tc.num != 999 && (err != nil || spam != tc.spam) {
			t.Errorf("%s flags %d: spam counter %d, %v; want %d", tc.who, tc.num, spam, err, tc.spam)
		}
	}
}
