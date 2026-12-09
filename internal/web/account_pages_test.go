package web

// Tests of the account and posting pages in the page shell (plan web-redesign, wave 1 slice
// account-pages): login, register, profile, sitepost and the AI chat render inside base.html,
// keep their form actions, methods, input names and script ids, and escape hostile user data.
//
// Identifiers use the account / TestAccount prefix.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// accountShell fails unless body is a full shell page: header with the pug logo and the sidebar.
func accountShell(t *testing.T, label, body string) {
	t.Helper()
	header := shellPart(body, "<header", "</header>")
	if !strings.Contains(header, `src="/static/logos/pug.svg"`) {
		t.Errorf("%s: header lacks the pug logo (page not in the shell)", label)
	}
	if !strings.Contains(body, `<aside class="pl-sidebar"`) {
		t.Errorf("%s: page lacks the shell sidebar", label)
	}
	if !strings.Contains(body, `<main id="main"`) {
		t.Errorf("%s: page lacks the shell's main landmark", label)
	}
}

// accountForm returns the <form>...</form> whose action attribute is action, or fails.
func accountForm(t *testing.T, label, body, action string) string {
	t.Helper()
	i := strings.Index(body, `action="`+action+`"`)
	if i < 0 {
		t.Fatalf("%s: no form with action=%q", label, action)
	}
	start := strings.LastIndex(body[:i], "<form")
	end := strings.Index(body[i:], "</form>")
	if start < 0 || end < 0 {
		t.Fatalf("%s: form with action=%q is not a complete <form> element", label, action)
	}
	return body[start : i+end]
}

// accountWant fails for every want that is not in s.
func accountWant(t *testing.T, label, s string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(s, w) {
			t.Errorf("%s: lacks %s", label, w)
		}
	}
}

// accountGet serves GET path (with cookie when non-nil) and fails unless it answers 200.
func accountGet(t *testing.T, path string, cookie *http.Cookie) string {
	t.Helper()
	req := w0Req{Path: path}
	if cookie != nil {
		req.Cookies = []*http.Cookie{cookie}
	}
	rec := w0Do(t, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200; body: %.300s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// accountRegistration turns registration on for one test and restores the old value.
func accountRegistration(t *testing.T) {
	t.Helper()
	db := w0DB(t)
	old, err := db.GetConfigValue("registration_enabled")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetConfigValue("registration_enabled", "true"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.SetConfigValue("registration_enabled", old); err != nil {
			t.Errorf("restore registration_enabled: %v", err)
		}
	})
}

// accountHostileUser creates a user whose username carries markup (InsertUser does not validate
// it, unlike registration) and returns it with a session cookie.
func accountHostileUser(t *testing.T) (string, *http.Cookie) {
	t.Helper()
	name := fmt.Sprintf("w0acc_%d<script>evil()</script>", w0Seq.Add(1))
	u, err := w0CreateUser(name, false)
	if err != nil {
		t.Fatal(err)
	}
	sid, err := w0DB(t).CreateUserSession(u.ID, "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	return name, &http.Cookie{Name: "session_id", Value: sid}
}

func TestAccountLoginPage(t *testing.T) {
	accountRegistration(t)
	body := accountGet(t, "/login?redirect=/groups", nil)
	accountShell(t, "login", body)
	form := accountForm(t, "login", body, "/login")
	accountWant(t, "login form", form,
		`method="POST"`,
		`name="username"`, `id="username"`,
		`name="password"`, `id="password"`, `type="password"`,
		`type="submit"`,
		`name="redirect" value="/groups"`)
	accountWant(t, "login page", body, `href="/register?redirect=`)

	// Without a redirect parameter there is no redirect field at all.
	body = accountGet(t, "/login", nil)
	if strings.Contains(accountForm(t, "login", body, "/login"), `name="redirect"`) {
		t.Error("login form carries a redirect field without a redirect parameter")
	}
	// An external target is dropped by safeRedirect and never echoed.
	body = accountGet(t, "/login?redirect="+url.QueryEscape("https://evil.example/x"), nil)
	if strings.Contains(body, "evil.example") {
		t.Error("GET /login echoes an external redirect target")
	}
}

func TestAccountRegisterPage(t *testing.T) {
	accountRegistration(t)
	body := accountGet(t, "/register", nil)
	accountShell(t, "register", body)
	form := accountForm(t, "register", body, "/register")
	accountWant(t, "register form", form,
		`method="POST"`,
		`name="username"`, `name="email"`, `type="email"`,
		`name="password1"`, `name="password2"`,
		`type="submit"`)
	accountWant(t, "register page", body, `href="/login"`)

	// The re-rendered form after an error escapes the echoed username and email.
	hostile := `"><script>reg()</script>`
	rec := w0Do(t, w0Req{Method: http.MethodPost, Path: "/register", Form: url.Values{
		"username": {hostile}, "email": {hostile + "@x.invalid"}, "password1": {"a-password-0123"}, "password2": {"another-password-0123"},
	}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /register with mismatched passwords = %d, want 400", rec.Code)
	}
	body = rec.Body.String()
	accountShell(t, "register error", body)
	if strings.Contains(body, "<script>reg()") {
		t.Error("register error page contains the unescaped username")
	}
	accountWant(t, "register error page", body, "Passwords do not match", `&lt;script&gt;reg()&lt;/script&gt;`)
}

func TestAccountProfilePage(t *testing.T) {
	u, cookie := w0NewUser(t, false)
	display := `"><script>dn()</script>`
	if err := w0DB(t).UpdateUserProfile(u.ID, nil, nil, &display); err != nil {
		t.Fatal(err)
	}
	body := accountGet(t, "/profile", cookie)
	accountShell(t, "profile", body)
	form := accountForm(t, "profile", body, "/profile")
	accountWant(t, "profile form", form,
		`method="POST"`,
		`name="email"`, `name="display_name"`,
		`name="current_password"`, `name="new_password"`, `name="confirm_password"`,
		`type="submit"`)
	if strings.Contains(body, "<script>dn()") {
		t.Error("profile page contains the unescaped display name")
	}
	accountWant(t, "profile page", body, `&lt;script&gt;dn()&lt;/script&gt;`, u.Username)

	// A username with markup is escaped in the header and on the page.
	name, hostileCookie := accountHostileUser(t)
	body = accountGet(t, "/profile", hostileCookie)
	if strings.Contains(body, "<script>evil()") {
		t.Error("profile page contains the unescaped username")
	}
	escaped := strings.NewReplacer("<", "&lt;", ">", "&gt;").Replace(name)
	accountWant(t, "profile page (hostile username)", body, escaped)
	accountWant(t, "profile header (hostile username)", shellPart(body, "<header", "</header>"), escaped)
}

func TestAccountSitePostPage(t *testing.T) {
	_, cookie := w0NewUser(t, false)
	body := accountGet(t, "/SitePost", cookie)
	accountShell(t, "sitepost", body)
	form := accountForm(t, "sitepost", body, "/SitePostSubmit")
	accountWant(t, "sitepost form", form,
		`method="POST"`,
		`name="newsgroups"`, `id="newsgroups"`,
		`name="subject"`, `id="subject"`,
		`name="body"`, `id="body"`,
		`id="charCount"`, `id="maxChars"`, `id="charStatus"`,
		`type="submit"`)
	if strings.Contains(form, `name="reply_to"`) || strings.Contains(form, `name="message_id"`) {
		t.Error("new-thread form carries reply fields")
	}
	accountWant(t, "sitepost page", body, "function updateCharCount()")

	// A reply (POST /SitePost from an article) keeps the hidden reply fields, escaped.
	_, cookie = w0NewUser(t, false)
	rec := w0Do(t, w0Req{Method: http.MethodPost, Path: "/SitePost", Cookies: []*http.Cookie{cookie}, Form: url.Values{
		"newsgroup": {`x"><script>ng()</script>`}, "reply_to": {"1"}, "message_id": {`<a"b@c>`},
	}})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /SitePost (reply) = %d, want 200", rec.Code)
	}
	body = rec.Body.String()
	accountShell(t, "sitepost reply", body)
	form = accountForm(t, "sitepost reply", body, "/SitePostSubmit")
	accountWant(t, "sitepost reply form", form,
		`name="reply_to" value="1"`,
		`name="message_id" value="&lt;a&#34;b@c&gt;"`,
		`name="newsgroups"`, `name="subject"`, `name="body"`)
	if strings.Contains(body, "<script>ng()") {
		t.Error("reply page contains the unescaped newsgroup")
	}
}

func TestAccountAIChatPage(t *testing.T) {
	postKey := strings.ReplaceAll(w0Name("accai"), ".", "_")
	display := "Account Model " + postKey
	model, err := w0DB(t).CreateAIModel(postKey, "acct-ollama", display, `</script><script>desc()</script>`, true, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Leave no active model behind for later tests of the shared DB.
	t.Cleanup(func() {
		if err := w0DB(t).DeleteAIModel(model.ID); err != nil {
			t.Errorf("DeleteAIModel(%d): %v", model.ID, err)
		}
	})

	name, cookie := accountHostileUser(t)
	body := accountGet(t, "/aichat", cookie)
	accountShell(t, "aichat", body)
	accountWant(t, "aichat page", body,
		display,
		`class="pl-main pl-layout-chat"`,
		`id="model-select"`, `id="active-model-name"`, `id="active-model-description"`,
		`id="chat-messages"`, `id="chat-form"`, `id="chat-input"`, `id="char-count"`,
		`onsubmit="return sendMessage();"`, `onchange="switchModel()"`,
		`onclick="clearCurrentModel()"`, `onclick="clearAllModels()"`,
		"fetch('/aichat/send'", "fetch('/aichat/counts')", "`/aichat/history/${currentModel}`",
		"'/aichat/clear/' + currentModel", "fetch('/aichat/clear/all'")
	// No leftovers of base_chat.html.
	for _, gone := range []string{"theme-switcher.js", "document.write", "cdn.jsdelivr.net", "position: fixed"} {
		if strings.Contains(body, gone) {
			t.Errorf("aichat page still contains %q", gone)
		}
	}
	if strings.Contains(body, "<script>desc()") || strings.Contains(body, "<script>evil()") {
		t.Error("aichat page contains an unescaped model description or username")
	}
	escaped := strings.NewReplacer("<", "&lt;", ">", "&gt;").Replace(name)
	accountWant(t, "aichat header (hostile username)", shellPart(body, "<header", "</header>"), escaped)
	if _, err := readTemplateFile("base_chat.html"); err == nil {
		t.Error("base_chat.html still exists")
	}

	// Without a session the page redirects to the login page, as before.
	rec := w0Do(t, w0Req{Path: "/aichat"})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login?redirect=/aichat" {
		t.Errorf("GET /aichat without a session = %d %q, want 303 to /login?redirect=/aichat", rec.Code, rec.Header().Get("Location"))
	}
}

// TestAccountAIChatError: a chat page that cannot be built answers 500 with the site's error
// page in the shell, showing the message.
func TestAccountAIChatError(t *testing.T) {
	rec := httptest.NewRecorder()
	c := NewTestContext(rec, httptest.NewRequest(http.MethodGet, "/aichat", nil))
	w0Srv.renderChatError(c, "Configuration Error", "No active AI models found. Please contact administrator.")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("renderChatError: status %d, want 500", rec.Code)
	}
	body := rec.Body.String()
	accountShell(t, "aichat error", body)
	accountWant(t, "aichat error", body, "No active AI models found. Please contact administrator.")
	if strings.Contains(body, "btn-retro") || strings.Contains(body, "cdn.jsdelivr.net") {
		t.Error("aichat error still uses the standalone error page")
	}
}
