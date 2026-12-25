package web

// Tests of the admin forms: what a form sends is stored or refused, never silently dropped, and
// a page loaded before somebody else's change does not undo that change.

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
)

func rr9Page(t *testing.T, cookie *http.Cookie, form url.Values) string {
	t.Helper()
	rec := w0Do(t, w0Req{Path: "/admin", Form: form, Cookies: []*http.Cookie{cookie}})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin %v = %d, want 200", form, rec.Code)
	}
	return rec.Body.String()
}

// TestRRAdminUserPassword: the user form sets password and display name; an empty password field
// keeps the password; a short password is refused.
func TestRRAdminUserPassword(t *testing.T) {
	w1AuthNoDelay(t)
	_, admin := w0NewUser(t, true)
	u, _ := w0NewUser(t, false)
	const newPass = "rr9-new-password-1"
	post := func(password string) (string, string) {
		_, success, failure := adfOptPost(t, admin, "/admin/users/update?tab=users", url.Values{
			"user_id": {strconv.FormatInt(u.ID, 10)}, "email": {u.Email}, "displayName": {"Changed Name"}, "password": {password},
		})
		return success, failure
	}
	if success, failure := post("short"); success != "" || failure == "" {
		t.Errorf("short password: success=%q error=%q, want it refused", success, failure)
	}
	for _, password := range []string{newPass, ""} {
		if success, failure := post(password); success == "" || failure != "" {
			t.Fatalf("password %q: success=%q error=%q", password, success, failure)
		}
		if w1AuthSessionCookie(w1AuthLogin(t, u.Username, newPass, nil)) == nil {
			t.Errorf("after password field %q: the new password does not log in", password)
		}
	}
	if w1AuthSessionCookie(w1AuthLogin(t, u.Username, w0Password, nil)) != nil {
		t.Error("the old password still logs in")
	}
	if got, err := w0DB(t).GetUserByID(u.ID); err != nil || got.DisplayName != "Changed Name" {
		t.Errorf("stored user %+v (%v), want display name %q", got, err, "Changed Name")
	}
}

// TestRRAdminUserPasswordEndsSession: the new password alone ends the open session, without a
// login that would replace it.
func TestRRAdminUserPasswordEndsSession(t *testing.T) {
	_, admin := w0NewUser(t, true)
	u, session := w0NewUser(t, false)
	adfOptPost(t, admin, "/admin/users/update?tab=users", url.Values{
		"user_id": {strconv.FormatInt(u.ID, 10)}, "email": {u.Email}, "displayName": {u.DisplayName}, "password": {"rr9-new-password-2"},
	})
	if _, err := w0DB(t).ValidateUserSession(session.Value); err == nil {
		t.Error("the open session outlives the password change")
	}
}

// TestRRAdminDisableSelf: an admin cannot disable the own account.
func TestRRAdminDisableSelf(t *testing.T) {
	u, admin := w0NewUser(t, true)
	_, success, failure := adfOptPost(t, admin, "/admin/users/update?tab=users", url.Values{
		"user_id": {strconv.FormatInt(u.ID, 10)}, "email": {u.Email}, "displayName": {u.DisplayName}, "disabled": {"1"},
	})
	if success != "" || failure == "" {
		t.Errorf("disable the own account: success=%q error=%q, want it refused", success, failure)
	}
	if _, err := w0DB(t).ValidateUserSession(admin.Value); err != nil {
		t.Errorf("the admin session is gone: %v", err)
	}
}

// TestRRAdminUserNNTPPassword: the user form refuses an NNTP password the NNTP user page
// refuses too, before it writes anything.
func TestRRAdminUserNNTPPassword(t *testing.T) {
	db := w0DB(t)
	_, admin := w0NewUser(t, true)
	u, _ := w0NewUser(t, false)
	if err := db.CreateNNTPUserForWebUser(u.ID); err != nil {
		t.Fatal(err)
	}
	nu, err := db.GetNNTPUserByWebUserID(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, success, failure := adfOptPost(t, admin, "/admin/users/update?tab=users", url.Values{
		"user_id": {strconv.FormatInt(u.ID, 10)}, "email": {"new-" + u.Email}, "displayName": {u.DisplayName},
		"nntp_id": {strconv.Itoa(nu.ID)}, "nntp_password": {"abc"},
	})
	if success != "" || failure == "" {
		t.Errorf("NNTP password abc: success=%q error=%q, want it refused", success, failure)
	}
	if _, err := db.AuthenticateNNTPUser(nu.Username, "abc"); err == nil {
		t.Error("the NNTP login with abc works")
	}
	if got, err := db.GetUserByID(u.ID); err != nil || got.Email != u.Email {
		t.Errorf("stored user %+v (%v), want the old email %q", got, err, u.Email)
	}
}

// TestRRAdminAPITokenForm: the expiry of the form's datetime-local field and a date alone are
// taken, a token with the Enabled box off is stored disabled, and no button leads nowhere.
func TestRRAdminAPITokenForm(t *testing.T) {
	db := w0DB(t)
	_, admin := w0NewUser(t, true)
	for _, tc := range []struct {
		expires, enabled string
		want             time.Time
	}{
		{"2040-01-31T12:30", "on", time.Date(2040, 1, 31, 12, 30, 0, 0, time.UTC)},
		{"2040-01-31", "", time.Date(2040, 1, 31, 0, 0, 0, 0, time.UTC)},
	} {
		owner := w0Name("rr9token")
		form := url.Values{"owner_name": {owner}, "expires_at": {tc.expires}}
		if tc.enabled != "" {
			form.Set("enabled", tc.enabled)
		}
		if _, success, failure := adfOptPost(t, admin, "/admin/apitokens?tab=apitokens", form); success == "" || failure != "" {
			t.Errorf("expires_at %q: success=%q error=%q", tc.expires, success, failure)
		}
		tokens, err := db.ListAPITokens()
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, tok := range tokens {
			if tok.OwnerName != owner {
				continue
			}
			found = true
			if err := db.DeleteAPIToken(int(tok.ID)); err != nil {
				t.Error(err)
			}
			if tok.ExpiresAt == nil || !tok.ExpiresAt.Equal(tc.want) || tok.IsEnabled != (tc.enabled == "on") {
				t.Errorf("expires_at %q enabled %q: stored expiry %v enabled %v", tc.expires, tc.enabled, tok.ExpiresAt, tok.IsEnabled)
			}
		}
		if !found {
			t.Errorf("expires_at %q: no token stored", tc.expires)
		}
	}
	if strings.Contains(rr9Page(t, admin, url.Values{"tab": {"apitokens"}}), "/admin/apitokens/cleanup") {
		t.Error("the page has a form for /admin/apitokens/cleanup, which has no route")
	}
}

// TestRRAdminDeletePrimaryPeer: after a peer is deleted, the peer that stood by for it stands by
// for nobody and can still be switched off.
func TestRRAdminDeletePrimaryPeer(t *testing.T) {
	_, admin := w0NewUser(t, true)
	primary := adfPeersCreate(t, admin, adfPeersForm(w0Name("rr9primary")))
	form := adfPeersForm(w0Name("rr9standby"))
	form.Set("standby_for", strconv.FormatInt(primary.ID, 10))
	standby := adfPeersCreate(t, admin, form)
	t.Cleanup(func() { _ = w0DB(t).DeletePeer(standby.ID) })
	for _, step := range []struct {
		path string
		id   int64
	}{
		{"/admin/peers/toggle", primary.ID},
		{"/admin/peers/delete", primary.ID},
		{"/admin/peers/toggle", standby.ID},
	} {
		if _, failure := adfPeersPost(t, admin, step.path, url.Values{"id": {strconv.FormatInt(step.id, 10)}}); failure != "" {
			t.Errorf("%s id %d: %q", step.path, step.id, failure)
		}
	}
	if got := adfPeersGet(t, standby.ID); got.Enabled || got.StandbyFor != 0 {
		t.Errorf("standby peer: enabled=%v standby_for=%d, want disabled and 0", got.Enabled, got.StandbyFor)
	}
}

// TestRRStaleToggles: two admins press "Disable" on pages that both show the switch on; it is
// off afterwards, not on again.
func TestRRStaleToggles(t *testing.T) {
	db := w0DB(t)
	_, admin := w0NewUser(t, true)
	old, err := db.GetConfigValue(config.CFG_KEY_REGISTRATION)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.SetConfigValue(config.CFG_KEY_REGISTRATION, old) })
	if err := db.SetConfigValue(config.CFG_KEY_REGISTRATION, "true"); err != nil {
		t.Fatal(err)
	}
	group := absGroup(t) // active
	if page := rr9Page(t, admin, url.Values{"tab": {"settings"}}); !strings.Contains(page, `name="`+config.FORM_FIELD_REGISTRATION+`" value="false"`) {
		t.Error("the registration form does not send the wanted state")
	}
	if page := rr9Page(t, admin, url.Values{"tab": {"newsgroups"}, "search": {group}}); !strings.Contains(page, `name="active" value="false"`) {
		t.Error("the newsgroup toggle form does not send the wanted state")
	}
	for i := range 2 {
		adfOptPost(t, admin, "/admin/settings", url.Values{"setting": {config.FORM_FIELD_REGISTRATION}, config.FORM_FIELD_REGISTRATION: {"false"}})
		if v, err := db.GetConfigValue(config.CFG_KEY_REGISTRATION); err != nil || v != "false" {
			t.Errorf("registration after Disable %d = %q (%v), want false", i+1, v, err)
		}
		adfOptPost(t, admin, "/admin/newsgroups/toggle", url.Values{"name": {group}, "active": {"false"}})
		if absRead(t, group).Active {
			t.Errorf("group active after Disable %d", i+1)
		}
	}

	// the same for a peer, an NNTP user and a cron job
	adfCronSetEdit(t, true)
	peer := adfPeersCreate(t, admin, adfPeersForm(w0Name("rr9toggle")))
	t.Cleanup(func() { _ = db.DeletePeer(peer.ID) })
	u, _ := w0NewUser(t, false)
	if err := db.CreateNNTPUserForWebUser(u.ID); err != nil {
		t.Fatal(err)
	}
	nu, err := db.GetNNTPUserByWebUserID(u.ID)
	if err != nil {
		t.Fatal(err)
	}
	job := adfCronInsert(t, true, 1440)
	if page := rr9Page(t, admin, url.Values{"tab": {"crons"}}); !strings.Contains(page, `name="active" value="false"`) {
		t.Error("the cron toggle form does not send the wanted state")
	}
	for i := range 2 {
		adfPeersPost(t, admin, "/admin/peers/toggle", url.Values{"id": {strconv.FormatInt(peer.ID, 10)}, "active": {"false"}})
		if adfPeersGet(t, peer.ID).Enabled {
			t.Errorf("peer enabled after Disable %d", i+1)
		}
		adfOptPost(t, admin, "/admin/nntpusers/toggle?tab=nntpusers", url.Values{"id": {strconv.Itoa(nu.ID)}, "active": {"false"}})
		if got, err := db.GetNNTPUserByID(nu.ID); err != nil || got.IsActive {
			t.Errorf("NNTP user active after Deactivate %d (%v)", i+1, err)
		}
		adfOptPost(t, admin, "/admin/crons/toggle", url.Values{"cron_id": {strconv.FormatInt(job.ID, 10)}, "active": {"false"}})
		if adfCronEnabled(t, job.ID) {
			t.Errorf("cron job enabled after Disable %d", i+1)
		}
	}
}

// TestRRStaleGroupEdit: the edit form writes the fields the admin changed and leaves a value
// alone that somebody else changed after the page was loaded.
func TestRRStaleGroupEdit(t *testing.T) {
	_, admin := w0NewUser(t, true)
	group := absGroup(t) // expiry 7, max articles 100, max size 5000, status y, active
	if err := w0DB(t).UpdateNewsgroupExpiry(group, 30); err != nil {
		t.Fatal(err)
	}
	_, success, failure := adfOptPost(t, admin, "/admin/newsgroups/edit", url.Values{
		"name":             {group},
		"orig_description": {""}, "description": {"typo fixed"},
		"orig_expiry_days": {"7"}, "expiry_days": {"7"},
		"orig_max_articles": {"100"}, "max_articles": {"200"},
		"orig_max_art_size": {"5000"}, "max_art_size": {"5000"},
		"orig_active": {"true"}, // the box is off now
		"orig_status": {"y"}, "status": {"m"},
	})
	if success == "" || failure != "" {
		t.Fatalf("edit: success=%q error=%q", success, failure)
	}
	absExpect(t, "stale edit", absSettings{ExpiryDays: 30, MaxArticles: 200, MaxArtSize: 5000, Status: "m", Active: false}, group)
	if ng, err := w0DB(t).MainDBGetNewsgroup(group); err != nil || ng.Description != "typo fixed" {
		t.Errorf("group after the edit: %+v (%v), want the new description", ng, err)
	}
}

// TestRRDescriptionSearchPager: the pager of a description search keeps the box ticked.
func TestRRDescriptionSearchPager(t *testing.T) {
	db := w0DB(t)
	_, admin := w0NewUser(t, true)
	word := fmt.Sprintf("rr9word%d", w0Seq.Add(1))
	if _, err := database.RetryableExec(db.GetMainDB(), `INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy)
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 51)
		SELECT ? || i, ?, 0, 0, 1, 'rr9pager' FROM n`, w0Name("rr9pager")+".n", word); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = database.RetryableExec(db.GetMainDB(), "DELETE FROM newsgroups WHERE description = ?", word)
	})
	page := rr9Page(t, admin, url.Values{"tab": {"newsgroups"}, "search": {word}, "search_description": {"on"}})
	if want := "ng_page=2&search=" + word + "&search_description=on&tab=newsgroups"; !strings.Contains(page, want) {
		t.Errorf("the page has no Next link with %q", want)
	}
}

// TestRRPostQueueMessageIDLink: a Message-ID with URL characters stays one path element.
func TestRRPostQueueMessageIDLink(t *testing.T) {
	_, admin := w0NewUser(t, true)
	_, id := flPqRow(t, 0, "", false, false)
	mark := fmt.Sprintf("rr9q%d", id)
	msgID := "<" + mark + "/a?b#c%d@test.invalid>"
	if _, err := database.RetryableExec(w0DB(t).GetMainDB(), "UPDATE post_queue SET message_id = ? WHERE id = ?", msgID, id); err != nil {
		t.Fatal(err)
	}
	page := rr9Page(t, admin, url.Values{"tab": {"postqueue"}, "search": {mark}})
	if want := "/message/" + url.QueryEscape(msgID) + `"`; !strings.Contains(page, want) {
		t.Errorf("the page has no link with %q", want)
	}
}
