package main

// Tests of plan sqlite-pagesize-64k at the command line: -sqlite-page-size sets the page size of
// the databases a run creates, and -convert-pagesize converts the group databases a later run
// opens; nothing is lost. Databases live below t.TempDir(); ./data is never used.

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
)

// psOther is a valid page size other than def
func psOther(def int) int {
	if def == 4096 {
		return 65536
	}
	return 4096
}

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
		{"history page size", []string{"-history-page-size", "1000", "x.mbox"}},
		{"negative max mb", []string{"-convert-pagesize", "-convert-pagesize-max-mb", "-1", "x.mbox"}},
		{"negative min mb", []string{"-convert-pagesize", "-convert-pagesize-min-mb", "-1", "x.mbox"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, _ := miRun(t, tc.args...); code != 2 {
				t.Errorf("exit %d, want 2", code)
			}
		})
	}
}

// A run with -sqlite-page-size / -history-page-size other than the defaults creates databases
// with those page sizes; a later run with -convert-pagesize converts the group databases it
// opens to the default and stores its articles. The main database and the history keep their
// page size (not converted on load).
func TestMboxCmdConvertPageSize(t *testing.T) {
	miNeedDB(t)
	miSetup(t)
	data := filepath.Join(t.TempDir(), "data")
	in1 := miWrite(t, t.TempDir(), "g.mbox", miFixture())
	oldPS, histPS := psOther(database.DefaultSQLitePageSize), psOther(history.DefaultShardPageSize)
	if code, _ := miRun(t, "-data", data, "-sqlite-page-size", fmt.Sprint(oldPS), "-history-page-size", fmt.Sprint(histPS), in1); code != 0 {
		t.Fatalf("first run: exit %d", code)
	}
	alpha, beta := database.GroupDBFile(data, miAlpha), database.GroupDBFile(data, miBeta)
	mainDB := filepath.Join(data, "cfg", "pugleaf.sq3")
	hist0 := filepath.Join(data, "history", "hashdb_0.sqlite3")
	for _, p := range []string{alpha, beta} {
		if ps := psPageSize(t, p); ps != oldPS {
			t.Fatalf("first run: %s has page size %d, want %d", p, ps, oldPS)
		}
	}
	if ps := psPageSize(t, mainDB); ps != database.DefaultMainDBPageSize {
		t.Fatalf("first run: %s has page size %d, want %d", mainDB, ps, database.DefaultMainDBPageSize)
	}
	if ps := psPageSize(t, hist0); ps != histPS {
		t.Fatalf("first run: %s has page size %d, want %d", hist0, ps, histPS)
	}

	const id4, id5 = "<four@mbox.test.invalid>", "<five@mbox.test.invalid>"
	in2 := miWrite(t, t.TempDir(), "h.mbox",
		miArticle(id4, miAlpha, "fourth")+miArticle(id5, miBeta, "fifth"))
	logs := &psLogBuffer{}
	log.SetOutput(logs)
	code, sum := miRun(t, "-data", data, "-convert-pagesize", "-convert-pagesize-min-mb", "0", in2)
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
	if ps := psPageSize(t, mainDB); ps != database.DefaultMainDBPageSize {
		t.Errorf("%s has page size %d, want %d (not converted on load)", mainDB, ps, database.DefaultMainDBPageSize)
	}
	if ps := psPageSize(t, hist0); ps != histPS {
		t.Errorf("%s has page size %d, want %d (not converted on load)", hist0, ps, histPS)
	}
	out := logs.String()
	for _, g := range []string{miAlpha, miBeta} {
		if !strings.Contains(out, fmt.Sprintf("[DATABASE] page size of group '%s' converted %d -> %d", g, oldPS, database.DefaultSQLitePageSize)) {
			t.Errorf("no conversion log line for %s:\n%s", g, out)
		}
	}
	miCheckGroups(t, data, map[string][]string{miAlpha: {miID1, id4}, miBeta: {miID2, id5}}, []string{miID1, miID2, id4, id5})
}
