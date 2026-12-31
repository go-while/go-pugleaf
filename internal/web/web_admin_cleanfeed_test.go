package web

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/go-cleanfeed-ng"
	"github.com/go-while/go-pugleaf/internal/config"
)

func TestAdminCleanfeedEditor(t *testing.T) {
	db := w0DB(t)
	_, cookie := w0NewUser(t, true)
	t.Cleanup(func() {
		_, err := db.GetMainDB().Exec("DELETE FROM config WHERE key IN (?, ?)", "cleanfeed_settings", "cleanfeed_settings_revision")
		if err != nil {
			t.Errorf("remove test settings: %v", err)
		}
	})
	dir := filepath.Join(db.GetDataDir(), "cfg", "cleanfeed")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	oversize := filepath.Join(dir, "bad_from")
	if err := os.WriteFile(oversize, []byte(strings.Repeat("#", cleanfeed.ListMaxBytes+1)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(oversize); err != nil {
			t.Errorf("remove legacy list: %v", err)
		}
	})
	rec := w0Do(t, w0Req{Method: http.MethodGet, Path: cleanfeedAdminURL, Cookies: []*http.Cookie{cookie}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Save Cleanfeed settings") ||
		!strings.Contains(rec.Body.String(), "Some legacy lists could not be loaded") {
		t.Fatalf("Cleanfeed tab status %d or missing form", rec.Code)
	}
	initial, err := db.CleanfeedSettings()
	if err != nil {
		t.Fatal(err)
	}
	editor := newCleanfeedEditor(initial, "")
	form := url.Values{"revision": {editor.Revision}}
	for _, fields := range [][]cleanfeedField{editor.Limits, editor.Groups, editor.Lists} {
		for _, field := range fields {
			form.Set(field.Name, field.Value)
			if !strings.Contains(rec.Body.String(), `name="`+field.Name+`"`) {
				t.Errorf("Cleanfeed tab lacks field %q", field.Name)
			}
		}
	}
	for _, option := range editor.Intakes {
		if option.Checked || !strings.Contains(rec.Body.String(), `name="`+option.Name+`"`) {
			t.Errorf("unexpected initial intake setting %+v", option)
		}
	}
	for _, option := range editor.Rules {
		if option.Checked {
			form.Set(option.Name, "1")
		}
	}
	save := func() (int, string) {
		rec := w0Do(t, w0Req{Method: http.MethodPost, Path: cleanfeedSavePath, Form: form, Cookies: []*http.Cookie{cookie}})
		return rec.Code, rec.Body.String()
	}

	form.Set(config.CleanfeedFetcher, "1")
	form.Set("max_followups", "3")
	form.Set("raw_base64_lines", "0")
	form.Set("repeat_body_cutoff", "2")
	if code, body := save(); code != http.StatusUnprocessableEntity || !strings.Contains(body, "confirm that the saved policy") {
		t.Fatalf("unconfirmed replacement returned status %d without warning", code)
	}
	form.Set("replace_unreadable", "1")
	form.Set("bad_subject", "(?<=unsupported)")
	if code, body := save(); code != http.StatusUnprocessableEntity || !strings.Contains(body, "bad_subject:1") ||
		!strings.Contains(body, "unsupported") {
		t.Fatalf("invalid rule returned status %d without its draft error", code)
	}
	current, err := db.CleanfeedSettings()
	if err != nil || current.Revision != initial.Revision || current.Enabled[config.CleanfeedFetcher] {
		t.Fatalf("invalid save changed settings: %+v, %v", current, err)
	}
	form.Set("bad_subject", "^blocked subject$")
	comments := strings.Repeat("#"+strings.Repeat("+", 79)+"\n", 1800)
	for _, name := range []string{"trusted_paths", "trusted_hosts", "trusted_from"} {
		form.Set(name, comments)
	}
	if encoded := len(form.Encode()); encoded <= int(httpxDefaultMaxBodyBytes) {
		t.Fatalf("form length %d did not exceed the normal route limit", encoded)
	}
	denied := w0Do(t, w0Req{Method: http.MethodPost, Path: cleanfeedSavePath, Form: form})
	if denied.Code != http.StatusSeeOther || denied.Header().Get("Location") != "/login" {
		t.Fatalf("anonymous large form status %d, location %q", denied.Code, denied.Header().Get("Location"))
	}
	if code, _ := save(); code != http.StatusSeeOther {
		t.Fatalf("valid save status %d", code)
	}
	current, err = db.CleanfeedSettings()
	if err != nil || !current.Enabled[config.CleanfeedFetcher] || current.Enabled[config.CleanfeedNNTP] ||
		current.Policy.MaxFollowups != 3 || current.Policy.Thresholds.RepeatBody != 2 || current.Policy.Thresholds.RawBase64Lines != 0 ||
		strings.Join(current.Policy.TextGroupPatterns, "\n") != strings.Join(initial.Policy.TextGroupPatterns, "\n") || len(initial.Policy.TextGroupPatterns) == 0 ||
		current.Lists["bad_subject"] != "^blocked subject$" || current.Lists["trusted_hosts"] != comments {
		t.Fatalf("saved settings differ from the submitted policy: %v", err)
	}
	profile := url.Values{"action": {"load_profile"}, "profile": {`{"Policy":{"MaxFollowups":8,"Legacy":{"Rules":[{"Code":"CF-SITE-SAMPLE","Subject":"^sample$"}]}},"Lists":{"bad_subject":"^new profile subject$"}}`}}
	load := func() (int, string) {
		rec := w0Do(t, w0Req{Method: http.MethodPost, Path: cleanfeedSavePath, Form: profile, Cookies: []*http.Cookie{cookie}})
		return rec.Code, rec.Body.String()
	}
	if code, body := load(); code != http.StatusOK || !strings.Contains(body, "Profile loaded into the form") ||
		!strings.Contains(body, "CF-SITE-SAMPLE") || !strings.Contains(body, "new profile subject") {
		t.Fatalf("valid profile preview returned %d without the policy draft", code)
	}
	previewed, err := db.CleanfeedSettings()
	if err != nil || previewed.Revision != current.Revision || !previewed.Enabled[config.CleanfeedFetcher] ||
		previewed.Lists["bad_subject"] != "^blocked subject$" {
		t.Fatalf("preview changed settings: %v", err)
	}
	profile.Set("profile", `{"Policy":{},"Enabled":{"cleanfeed_nntp":true}}`)
	if code, body := load(); code != http.StatusUnprocessableEntity || !strings.Contains(body, "unknown field") {
		t.Fatalf("invalid profile returned %d without the validation error", code)
	}
	profile.Set("profile", `{"Policy":{"ExcludeGroupPrefixes":["comp. invalid"]}}`)
	if code, body := load(); code != http.StatusUnprocessableEntity || !strings.Contains(body, "contain no whitespace") {
		t.Fatalf("ambiguous profile prefix returned %d without the validation error", code)
	}
	form.Set("bad_subject", "^stale overwrite$")
	if code, body := save(); code != http.StatusUnprocessableEntity || !strings.Contains(body, "changed since this form was opened") {
		t.Fatalf("stale save status %d without conflict", code)
	}
	form.Set("revision", current.Revision)
	form.Set("legacy_policy", "null")
	form.Del(config.CleanfeedFetcher)
	form.Set("bad_subject", "")
	if code, _ := save(); code != http.StatusSeeOther {
		t.Fatalf("clearing rule and switch returned %d", code)
	}
	current, err = db.CleanfeedSettings()
	if err != nil || current.Enabled[config.CleanfeedFetcher] || current.Policy.Legacy != nil || current.Lists["bad_subject"] != "" {
		t.Fatalf("saved settings did not clear the switch and rule: %v", err)
	}
}
