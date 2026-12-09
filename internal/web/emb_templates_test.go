package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestEmbTemplatesMatchDisk: the embedded template set is exactly web/templates/*.html of the
// checkout, so a template added outside the embed pattern (a subdirectory, another extension)
// fails here instead of at the first page render.
func TestEmbTemplatesMatchDisk(t *testing.T) {
	disk, err := filepath.Glob(filepath.Join(w0RepoRoot, "web", "templates", "*"))
	if err != nil {
		t.Fatal(err)
	}
	onDisk := map[string]bool{}
	for _, p := range disk {
		onDisk[filepath.Base(p)] = true
	}
	entries, err := os.ReadDir(filepath.Join(w0RepoRoot, "web", "templates"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no files in web/templates")
	}
	for _, e := range entries {
		if _, err := readTemplateFile(e.Name()); err != nil {
			t.Errorf("web/templates/%s is on disk but not embedded: %v", e.Name(), err)
		}
	}
}

// TestEmbRenderWithoutDisk: from a working directory without web/, a fresh template set, a
// verbatim template file, the favicon and a rendered page all come from the binary; with
// PUGLEAF_DEV_TEMPLATES=1 the same set must come from disk and therefore fail there.
func TestEmbRenderWithoutDisk(t *testing.T) {
	if devTemplates() {
		t.Skip("PUGLEAF_DEV_TEMPLATES=1 reads templates from disk")
	}
	t.Chdir(t.TempDir())
	if _, err := os.Stat("web"); err == nil {
		t.Fatal("temp working directory unexpectedly has a web/ directory")
	}

	name := "emb-fresh-" + time.Now().Format("150405.000000000")
	if _, err := loadTemplates(name, nil, "base.html", "help.html"); err != nil {
		t.Fatalf("loadTemplates without web/ on disk: %v (templates not embedded?)", err)
	}
	page, err := readTemplateFile("base.html")
	if err != nil || !strings.Contains(string(page), "<html") {
		t.Fatalf("readTemplateFile(base.html) = %d bytes, %v", len(page), err)
	}

	rec := w0Do(t, w0Req{Path: "/favicon.ico"})
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/x-icon" || rec.Body.Len() == 0 {
		t.Errorf("GET /favicon.ico: status %d, Content-Type %q, %d bytes; want 200 image/x-icon from the binary", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	rec = w0Do(t, w0Req{Method: http.MethodHead, Path: "/favicon.ico"})
	if rec.Code != http.StatusOK {
		t.Errorf("HEAD /favicon.ico: status %d, want 200", rec.Code)
	}
	rec = w0Do(t, w0Req{Path: "/SiteHelp"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<html") {
		t.Errorf("GET /SiteHelp: status %d, want 200 with the page rendered from the binary", rec.Code)
	}

	t.Setenv("PUGLEAF_DEV_TEMPLATES", "1")
	if _, err := loadTemplates(name+"-dev", nil, "base.html", "help.html"); err == nil {
		t.Error("PUGLEAF_DEV_TEMPLATES=1 without web/ on disk parsed a template set: dev mode does not read from disk")
	}
}

// TestEmbRemovedFiles404: the files the web redesign replaced are not embedded any more and
// their URLs answer 404: the RockSolid themes and their fonts, the old tree view (script,
// stylesheet, demo page) and the emoji list. /demo/thread-tree has no route: like every
// two-segment path under a reserved first segment it gets the router's trailing-slash 301 to
// /demo/thread-tree/ (the fallback's /{section}/{group}/{$}), which answers 404; a 200 at any
// step fails.
func TestEmbRemovedFiles404(t *testing.T) {
	for _, name := range []string{
		"theme-rocksolid.css", "theme-switcher.js", "theme-bootstrap.css", "icons.html",
		"js/thread-tree.js", "css/thread-tree.css", "fonts/Monaco.woff", "fonts/Fixedsys62.ttf",
	} {
		if _, err := EmbeddedStaticFS.ReadFile("static/" + name); err == nil {
			t.Errorf("static/%s is still embedded", name)
		}
		rec := w0Do(t, w0Req{Path: "/static/" + name})
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET /static/%s = %d, want 404", name, rec.Code)
		}
	}
	for _, name := range []string{"thread-tree-demo.html", "admin.html"} {
		if _, err := readTemplateFile(name); err == nil {
			t.Errorf("web/templates/%s is still embedded", name)
		}
	}

	target := "/demo/thread-tree"
	for hop := 0; ; hop++ {
		rec := w0Do(t, w0Req{Path: target})
		if rec.Code == http.StatusMovedPermanently && hop < 3 {
			target = rec.Header().Get("Location")
			continue
		}
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET /demo/thread-tree: %s answered %d after %d redirects, want 404", target, rec.Code, hop)
		}
		break
	}
	if rec := w0Do(t, w0Req{Path: "/demo/thread-tree/"}); rec.Code != http.StatusNotFound {
		t.Errorf("GET /demo/thread-tree/ = %d, want 404", rec.Code)
	}
}
