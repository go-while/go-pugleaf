package web

// Tests for slice web of the Gemini audit fixes (2026-12-11): user ID 1 is not admin by its ID
// (H-02) and migration 0041 keeps an existing user 1 admin; the email length cap (M-05); a new
// session after a password change (M-09); web posts refuse reserved groups, honour the group's
// max_art_size and refuse control characters in the Subject (M-06); escaped hierarchy links
// (L-02). Identifiers use the gafWeb/TestGafWeb prefixes.

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

const gafWebMigration0041 = "0041_main_admin_user1_permission.sql"

// TestGafWebUserOneNotAdmin: w0root holds ID 1 without the admin permission and is no admin.
func TestGafWebUserOneNotAdmin(t *testing.T) {
	u, err := w0DB(t).GetUserByID(1)
	if err != nil {
		t.Fatalf("GetUserByID(1): %v", err)
	}
	if u.Username != "w0root" {
		t.Fatalf("user 1 is %q, want w0root", u.Username)
	}
	if w0Srv.isAdmin(u) {
		t.Fatalf("user ID 1 without the admin permission is admin")
	}
}

// TestGafWebMigration0041: the migration ran on the test DB (before any user existed, so it
// granted nothing), and on a DB with user 1 it grants admin once, also when run twice. It runs
// in a transaction that is rolled back, so w0root stays a plain user.
func TestGafWebMigration0041(t *testing.T) {
	mainDB := w0DB(t).GetMainDB()
	var applied int
	if err := mainDB.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE filename = ?`, gafWebMigration0041).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 1 {
		t.Fatalf("%s applied %d times, want once", gafWebMigration0041, applied)
	}
	sqlText, err := database.EmbeddedMigrationsFS.ReadFile("migrations/" + gafWebMigration0041)
	if err != nil {
		t.Fatalf("read %s: %v", gafWebMigration0041, err)
	}
	tx, err := mainDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	count := func() int {
		t.Helper()
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM user_permissions WHERE user_id = 1 AND permission = 'admin'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(); n != 0 {
		t.Fatalf("user 1 has %d admin rows before the migration, want 0", n)
	}
	for i := 0; i < 2; i++ {
		if _, err := tx.Exec(string(sqlText)); err != nil {
			t.Fatalf("run %s: %v", gafWebMigration0041, err)
		}
		if n := count(); n != 1 {
			t.Fatalf("run %d: user 1 has %d admin rows, want 1", i+1, n)
		}
	}
}

// TestGafWebProfileEmailCap: an email of 255 bytes is refused by /profile, 254 bytes are taken.
func TestGafWebProfileEmailCap(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	email := func(n int) string {
		return user.Username + strings.Repeat("a", n-len(user.Username)-len("@test.invalid")) + "@test.invalid"
	}
	for _, tc := range []struct {
		n    int
		want bool
	}{{255, false}, {254, true}} {
		e := email(tc.n)
		rec := w0Do(t, w0Req{Method: http.MethodPost, Path: "/profile", Cookies: []*http.Cookie{cookie}, Form: url.Values{
			"email": {e}, "display_name": {user.DisplayName}, "current_password": {w0Password},
		}})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("POST /profile = %d, want 303", rec.Code)
		}
		after, err := w0DB(t).GetUserByID(user.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got := after.Email == e; got != tc.want {
			t.Errorf("email of %d bytes stored = %v, want %v", tc.n, got, tc.want)
		}
	}
}

// TestGafWebPasswordChangeNewSession: a password change replaces the session: the old cookie is
// logged out, the new one from the response works and shows the success message.
func TestGafWebPasswordChangeNewSession(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	const newPassword = "gafweb-newpassword-1"
	rec := w0Do(t, w0Req{Method: http.MethodPost, Path: "/profile", Cookies: []*http.Cookie{cookie}, Form: url.Values{
		"email": {user.Email}, "display_name": {user.DisplayName}, "current_password": {w0Password},
		"new_password": {newPassword}, "confirm_password": {newPassword},
	}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/profile" {
		t.Fatalf("POST /profile = %d to %q, want 303 to /profile", rec.Code, rec.Header().Get("Location"))
	}
	var fresh *http.Cookie
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == "session_id" && ck.Value != "" {
			fresh = ck
		}
	}
	if fresh == nil || fresh.Value == cookie.Value {
		t.Fatalf("no new session cookie after the password change: %v", rec.Result().Cookies())
	}
	if code := w1AuthProfileCode(t, cookie); code != http.StatusSeeOther {
		t.Errorf("GET /profile with the old session = %d, want 303 (logged out)", code)
	}
	page := w0Do(t, w0Req{Path: "/profile", Cookies: []*http.Cookie{{Name: "session_id", Value: fresh.Value}}})
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Profile updated successfully") {
		t.Errorf("GET /profile with the new session = %d, want 200 with the success message", page.Code)
	}
}

// TestGafWebPostGroupRules: reserved group names, the group's max_art_size and control
// characters in the Subject are refused before anything is queued.
func TestGafWebPostGroupRules(t *testing.T) {
	flWebPostSetup(t)
	mainDB := w0DB(t).GetMainDB()

	reserved := w0Name("control.gafweb")
	if _, err := database.RetryableExec(mainDB,
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (?, '', 0, 0, 1, ?)",
		reserved, database.ExtractHierarchyFromGroupName(reserved)); err != nil {
		t.Fatal(err)
	}
	body := flWebSubmit(t, false, url.Values{"subject": {"gafweb reserved"}, "body": {"b"}, "newsgroups": {reserved}})
	if !strings.Contains(body, "does not allow posting") {
		t.Errorf("post to %s: no refusal: %q", reserved, lo1HandShorten(body))
	}
	flWebQueueEmpty(t, "reserved group")

	small := w0NewGroup(t, true)
	if _, err := database.RetryableExec(mainDB, "UPDATE newsgroups SET max_art_size = 10 WHERE name = ?", small); err != nil {
		t.Fatal(err)
	}
	body = flWebSubmit(t, false, url.Values{"subject": {"gafweb size"}, "body": {strings.Repeat("x", 11)}, "newsgroups": {small}})
	if !strings.Contains(body, "takes messages of at most 10 bytes") {
		t.Errorf("11-byte body to a 10-byte group: no refusal: %q", lo1HandShorten(body))
	}
	flWebQueueEmpty(t, "body over max_art_size")

	body = flWebSubmit(t, false, url.Values{"subject": {"gafweb\ttab"}, "body": {"b"}, "newsgroups": {w0NewGroup(t, true)}})
	if !strings.Contains(body, "Subject contains invalid characters") {
		t.Errorf("Subject with a TAB: no refusal: %q", lo1HandShorten(body))
	}
	flWebQueueEmpty(t, "control character in Subject")
}

// TestGafWebHierarchyURL: breadcrumb and "Up" links escape each segment.
func TestGafWebHierarchyURL(t *testing.T) {
	if got := hierarchyURL("comp"); got != "/hierarchy/comp" {
		t.Errorf("hierarchyURL(comp) = %q", got)
	}
	if got := hierarchyURL("a/b", "c?d", "e#f"); got != "/hierarchy/a%2Fb/c%3Fd/e%23f" {
		t.Errorf("hierarchyURL = %q, want every segment escaped", got)
	}
}
