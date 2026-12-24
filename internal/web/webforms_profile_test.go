package web

import (
	"net/url"
	"testing"
)

// TestWebformsProfileOneNewPasswordField (issues.md #21): with the correct current password,
// a profile save with only one new-password field filled is refused before any write, and
// two empty fields still allow a profile-only edit.
func TestWebformsProfileOneNewPasswordField(t *testing.T) {
	user, cookie := w0NewUser(t, false)
	before := fuFormsUser(t, user.ID)
	form := func(field string) url.Values {
		f := url.Values{"email": {user.Username + ".webforms" + field + "@test.invalid"},
			"display_name": {"webforms" + field}, "current_password": {w0Password}}
		if field != "" {
			f.Set(field, "webforms-newpassword-1")
		}
		return f
	}

	for _, field := range []string{"new_password", "confirm_password"} {
		fuFormsPostProfile(t, cookie, form(field))
		if _, failure := GetAndClearFlash(cookie.Value, "error"); failure == "" {
			t.Errorf("only %s filled: no error", field)
		}
		after := fuFormsUser(t, user.ID)
		if after.Email != before.Email || after.DisplayName != before.DisplayName || after.PasswordHash != before.PasswordHash {
			t.Errorf("only %s filled: email=%q display_name=%q, want nothing written", field, after.Email, after.DisplayName)
		}
	}

	fuFormsPostProfile(t, cookie, form(""))
	after := fuFormsUser(t, user.ID)
	if after.Email != form("").Get("email") || after.DisplayName != "webforms" || after.PasswordHash != before.PasswordHash {
		t.Errorf("both new-password fields empty: email=%q display_name=%q, want the profile edit without a password change",
			after.Email, after.DisplayName)
	}
}
