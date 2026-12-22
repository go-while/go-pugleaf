package web

// Tests of the "386" theme (plan small-fixes-2026-12-22, slice web-386) and of the bulk settings
// cap of the admin newsgroups tab.

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestTheme386: theme-init.js accepts the stored choice "386", every page (reader and admin)
// links theme-386.css, the file is served as CSS, and each of its selectors starts with
// html[data-pl-theme="386"], so the other themes look as before. It bundles no font file and
// its blinking cursor steps (no fade) and stops for prefers-reduced-motion.
func TestTheme386(t *testing.T) {
	js, err := EmbeddedStaticFS.ReadFile("static/js/theme-init.js")
	if err != nil {
		t.Fatalf("read theme-init.js: %v", err)
	}
	if !strings.Contains(string(js), "pref !== '386'") {
		t.Error("theme-init.js does not accept the stored theme '386': it falls back to auto")
	}
	cycle, err := EmbeddedStaticFS.ReadFile("static/js/pugleaf.js")
	if err != nil {
		t.Fatalf("read pugleaf.js: %v", err)
	}
	if !strings.Contains(string(cycle), "var THEMES = ['auto', 'light', 'dark', '386'];") {
		t.Error("pugleaf.js: the theme button does not cycle through '386'")
	}

	_, admin := w0NewUser(t, true)
	for _, page := range []w0Req{{Path: "/"}, {Path: "/admin?tab=users", Cookies: []*http.Cookie{admin}}} {
		rec := w0Do(t, page)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d", page.Path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `<link rel="stylesheet" href="/static/css/theme-386.css?v=test">`) {
			t.Errorf("GET %s: page does not link theme-386.css", page.Path)
		}
	}

	rec := w0Do(t, w0Req{Path: "/static/css/theme-386.css"})
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("GET /static/css/theme-386.css: status %d, Content-Type %q; want 200 text/css", rec.Code, rec.Header().Get("Content-Type"))
	}
	css := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(rec.Body.String(), "")
	for _, want := range []string{"#000084", "#bbbbbb", "#fefe54", "#33ff00", "steps(1", "prefers-reduced-motion"} {
		if !strings.Contains(css, want) {
			t.Errorf("theme-386.css lacks %q", want)
		}
	}
	for _, gone := range []string{"@font-face", "@import", ".woff", ".ttf"} {
		if strings.Contains(css, gone) {
			t.Errorf("theme-386.css contains %q: no font file is bundled or fetched", gone)
		}
	}

	const scope = `html[data-pl-theme="386"]`
	stop := regexp.MustCompile(`^(\d+(\.\d+)?%|from|to)(\s*,\s*(\d+(\.\d+)?%|from|to))*$`)
	n := 0
	for _, m := range regexp.MustCompile(`([^{}]+)\{`).FindAllStringSubmatch(css, -1) {
		prelude := strings.TrimSpace(m[1])
		if strings.HasPrefix(prelude, "@") || stop.MatchString(prelude) {
			continue
		}
		for _, sel := range theme386SplitSelectors(prelude) {
			n++
			if !strings.HasPrefix(sel, scope) {
				t.Errorf("theme-386.css selector %q does not start with %s", sel, scope)
			}
		}
	}
	if n == 0 {
		t.Fatal("theme-386.css has no selectors")
	}
}

// theme386SplitSelectors splits a selector list at its top-level commas (not inside :is()).
func theme386SplitSelectors(list string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range list {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(list[start:i]))
				start = i + 1
			}
		}
	}
	return append(out, strings.TrimSpace(list[start:]))
}

// TestAdminBulkSettingsCapIsPageSize: one bulk settings POST takes as many names as the largest
// page of the newsgroups tab lists, so "Select All" on a full page is never refused.
func TestAdminBulkSettingsCapIsPageSize(t *testing.T) {
	if largest := slices.Max(adminNewsgroupPageSizes); adminBulkSettingsMaxNames != largest {
		t.Errorf("adminBulkSettingsMaxNames = %d, want the largest admin newsgroups page size %d", adminBulkSettingsMaxNames, largest)
	}
}
