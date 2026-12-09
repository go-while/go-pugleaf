package web

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
)

// adfXSSBody is a body a Usenet poster controls: raw markup plus entity-encoded markup. Since
// DecodeBodyText (plan followup-leftovers) a text/plain body keeps its entities as text.
const adfXSSBody = "hello <img src=x onerror=alert(1)>\n&lt;svg onload=alert(2)&gt;"

// adfXSSWantCSP is the policy of decision D1 (audit-delta-fixes plan), without the CDN hosts
// in style-src and font-src since the web redesign serves every stylesheet and font from /static.
const adfXSSWantCSP = "default-src 'self'; script-src 'self' 'unsafe-inline'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"font-src 'self' data:; img-src 'self' data:; " +
	"connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'"

// adfXSSNewGroup creates an active group w0Name("adfxss") holding article 1 (body adfXSSBody)
// as a one-article thread, with the threads/thread_cache rows the group and tree pages read.
func adfXSSNewGroup(t *testing.T) string {
	t.Helper()
	db := w0DB(t)
	group := w0Name("adfxss")
	if _, err := database.RetryableExec(db.GetMainDB(),
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (?, '', 1, 1, 1, ?)",
		group, database.ExtractHierarchyFromGroupName(group)); err != nil {
		t.Fatalf("insert newsgroup: %v", err)
	}
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()
	now := time.Now().Add(-time.Hour).UTC().Format("2006-01-02 15:04:05")
	stmts := []struct {
		q    string
		args []any
	}{
		{`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string,
			"references", bytes, lines, reply_count, path, headers_json, body_text, downloaded)
		 VALUES (1, ?, 'adf xss root', 'poster <poster@test.invalid>', ?, '', '', 60, 2, 0, '.POSTED!not-for-mail', '', ?, 1)`,
			[]any{fmt.Sprintf("<adf-xss-%d@test.invalid>", w0Seq.Add(1)), now, adfXSSBody}},
		{"INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (1, NULL, 1, 0, 0)", nil},
		{"INSERT INTO thread_cache (thread_root, root_date, message_count, child_articles, last_child_number, last_activity) VALUES (1, ?, 1, '', 1, ?)",
			[]any{now, now}},
	}
	for _, st := range stmts {
		if _, err := database.RetryableExec(groupDB.DB, st.q, st.args...); err != nil {
			t.Fatalf("%s: %v", st.q, err)
		}
	}
	return group
}

// TestAdfXSSPreviewIsPlainJSON: the preview route answers JSON whose body is decoded plain text
// (markup included as text). The server does not HTML-escape it; the protection is that no
// served script inserts it as HTML (TestAdfXSSStaticJSNoHTMLSinks).
func TestAdfXSSPreviewIsPlainJSON(t *testing.T) {
	group := adfXSSNewGroup(t)
	rec := w0Do(t, w0Req{Path: "/groups/" + group + "/articles/1/preview"})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET preview = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var resp struct {
		Group      string `json:"group"`
		ArticleNum int64  `json:"article_num"`
		Body       string `json:"body"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %s: %v", rec.Body.String(), err)
	}
	if resp.Group != group || resp.ArticleNum != 1 {
		t.Fatalf("group/article_num = %q/%d, want %q/1", resp.Group, resp.ArticleNum, group)
	}
	for _, want := range []string{"&lt;svg onload=alert(2)&gt;", "<img src=x onerror=alert(1)>"} {
		if !strings.Contains(resp.Body, want) {
			t.Fatalf("preview body %q does not contain %q as text", resp.Body, want)
		}
	}
}

// adfXSSJSSink matches the DOM properties and methods that parse a string as HTML.
var adfXSSJSSink = regexp.MustCompile(`\b(innerHTML|outerHTML|insertAdjacentHTML|createContextualFragment|srcdoc)\b`)

// adfXSSJSCode matches code that runs a string: document.write(ln), eval, the Function
// constructor and timers given a string instead of a function.
var adfXSSJSCode = regexp.MustCompile(`\bdocument\s*\.\s*write(ln)?\b|\beval\s*\(|\bFunction\s*\(|` +
	`\bset(Timeout|Interval)\s*\(\s*['"\x60]`)

// TestAdfXSSStaticJSNoHTMLSinks scans every served /static/js/*.js: HTML from a string is parsed
// only by reader.js's swapFragment (its one innerHTML assignment, on a <template>, for fragments
// html/template escaped), and no script writes the document or evaluates a string. Lines that
// are whole // comments are skipped; any other match fails, comments in code lines included.
func TestAdfXSSStaticJSNoHTMLSinks(t *testing.T) {
	entries, err := fs.ReadDir(EmbeddedStaticFS, "static/js")
	if err != nil {
		t.Fatalf("read embedded static/js: %v", err)
	}
	scanned, swapSinks := 0, 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".js") {
			continue
		}
		urlPath := "/static/js/" + e.Name()
		rec := w0Do(t, w0Req{Path: urlPath})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", urlPath, rec.Code)
		}
		scanned++
		fn := "" // name of the last function declaration seen
		for i, line := range strings.Split(rec.Body.String(), "\n") {
			code := strings.TrimSpace(line)
			if strings.HasPrefix(code, "//") {
				continue
			}
			if k := strings.Index(code, "function "); k >= 0 {
				name := strings.TrimSpace(code[k+len("function "):])
				if p := strings.IndexByte(name, '('); p > 0 {
					fn = strings.TrimSpace(name[:p])
				}
			}
			if m := adfXSSJSCode.FindString(code); m != "" {
				t.Errorf("%s line %d evaluates or writes a string (%q): %s", urlPath, i+1, m, code)
			}
			if m := adfXSSJSSink.FindString(code); m != "" {
				if e.Name() == "reader.js" && fn == "swapFragment" && code == "tpl.innerHTML = html;" {
					swapSinks++
					continue
				}
				t.Errorf("%s line %d parses a string as HTML (%q) outside reader.js swapFragment: %s", urlPath, i+1, m, code)
			}
		}
	}
	if scanned == 0 {
		t.Fatal("no .js file under static/js")
	}
	if swapSinks != 1 {
		t.Fatalf("reader.js swapFragment innerHTML assignments = %d, want exactly 1", swapSinks)
	}
}

// TestAdfXSSCSPHeader: pages, reader fragments, the legacy tree redirect and the preview JSON
// carry the D1 Content-Security-Policy, and the reader's thread view still renders.
func TestAdfXSSCSPHeader(t *testing.T) {
	group := adfXSSNewGroup(t)
	// The legacy tree URL answers a redirect, with the same policy.
	rec := w0Do(t, w0Req{Path: "/groups/" + group + "/tree/1"})
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("GET /groups/%s/tree/1 = %d, want 301", group, rec.Code)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); csp != adfXSSWantCSP {
		t.Fatalf("legacy tree redirect: Content-Security-Policy\n got %q\nwant %q", csp, adfXSSWantCSP)
	}
	for _, path := range []string{
		"/",
		"/groups/" + group,
		"/groups/" + group + "?pane=list",
		"/groups/" + group + "/threads/1",
		"/groups/" + group + "/articles/1/preview",
	} {
		rec := w0Do(t, w0Req{Path: path})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200; body %.500s", path, rec.Code, rec.Body.String())
		}
		csp := rec.Header().Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'self'", "connect-src 'self'", "object-src 'none'", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, want) {
				t.Fatalf("GET %s: Content-Security-Policy %q lacks %q", path, csp, want)
			}
		}
		if csp != adfXSSWantCSP {
			t.Fatalf("GET %s: Content-Security-Policy\n got %q\nwant %q", path, csp, adfXSSWantCSP)
		}
	}
	// The thread view renders the root as a row of the treegrid.
	rec = w0Do(t, w0Req{Path: "/groups/" + group + "/threads/1"})
	if body := rec.Body.String(); !strings.Contains(body, `role="treegrid"`) || !strings.Contains(body, `id="article-1"`) ||
		!strings.Contains(body, "adf xss root") {
		t.Fatalf("thread view not rendered: %.500s", body)
	}
}
