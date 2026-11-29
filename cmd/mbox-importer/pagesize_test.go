package main

// Tests of plan sqlite-pagesize-64k at the command line: -sqlite-page-size sets the page size of
// the databases a run creates, and -convert-pagesize converts the group databases a later run
// opens; nothing is lost. Databases live below t.TempDir(); ./data is never used.

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// psLogBuffer collects log output; safe against a late log line from another goroutine
type psLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *psLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *psLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func psPageSize(t *testing.T, path string) int {
	t.Helper()
	ps, ok, err := database.ReadSQLitePageSize(path)
	if err != nil || !ok {
		t.Fatalf("page size of %s: %v %v", path, ok, err)
	}
	return ps
}

func TestMboxCmdPageSizeFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"page size not a power of two", []string{"-sqlite-page-size", "5000", "x.mbox"}},
		{"page size too small", []string{"-sqlite-page-size", "2048", "x.mbox"}},
		{"page size too large", []string{"-sqlite-page-size", "131072", "x.mbox"}},
		{"negative max mb", []string{"-convert-pagesize", "-convert-pagesize-max-mb", "-1", "x.mbox"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, _ := miRun(t, tc.args...); code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
		})
	}
}

// A run with -sqlite-page-size 4096 creates 4 KiB databases; a later run with
// -convert-pagesize converts the group databases it opens to 64 KiB and stores its articles.
// The main database and the history keep their page size (not converted on load).
func TestMboxCmdConvertPageSize(t *testing.T) {
	miNeedDB(t)
	miSetup(t)
	data := filepath.Join(t.TempDir(), "data")
	in1 := miWrite(t, t.TempDir(), "g.mbox", miFixture())
	if code, _ := miRun(t, "-data", data, "-sqlite-page-size", "4096", in1); code != 0 {
		t.Fatalf("first run: exit %d", code)
	}
	alpha, beta := database.GroupDBFile(data, miAlpha), database.GroupDBFile(data, miBeta)
	mainDB := filepath.Join(data, "cfg", "pugleaf.sq3")
	hist0 := filepath.Join(data, "history", "hashdb_0.sqlite3")
	for _, p := range []string{alpha, beta, mainDB, hist0} {
		if ps := psPageSize(t, p); ps != 4096 {
			t.Fatalf("first run: %s has page size %d, want 4096", p, ps)
		}
	}

	const id4, id5 = "<four@mbox.test.invalid>", "<five@mbox.test.invalid>"
	in2 := miWrite(t, t.TempDir(), "h.mbox",
		miArticle(id4, miAlpha, "fourth")+miArticle(id5, miBeta, "fifth"))
	logs := &psLogBuffer{}
	log.SetOutput(logs)
	code, sum := miRun(t, "-data", data, "-convert-pagesize", in2)
	log.SetOutput(os.Stderr)
	if code != 0 {
		t.Fatalf("second run: exit %d", code)
	}
	miCheck(t, sum, 2, 2, 0, 0, 0, "-")
	for _, p := range []string{alpha, beta} {
		if ps := psPageSize(t, p); ps != database.DefaultSQLitePageSize {
			t.Errorf("%s has page size %d after -convert-pagesize, want %d", p, ps, database.DefaultSQLitePageSize)
		}
	}
	for _, p := range []string{mainDB, hist0} {
		if ps := psPageSize(t, p); ps != 4096 {
			t.Errorf("%s has page size %d, want 4096 (not converted on load)", p, ps)
		}
	}
	out := logs.String()
	for _, g := range []string{miAlpha, miBeta} {
		if !strings.Contains(out, "[DATABASE] page size of group '"+g+"' converted 4096 -> 65536") {
			t.Errorf("no conversion log line for %s:\n%s", g, out)
		}
	}
	miCheckGroups(t, data, map[string][]string{miAlpha: {miID1, id4}, miBeta: {miID2, id5}}, []string{miID1, miID2, id4, id5})
}
