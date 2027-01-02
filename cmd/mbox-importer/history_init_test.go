package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/processor"
)

// TestMboxCmdHistoryInit (plan history-v3 section 7): an empty history directory beside group
// databases with articles (an unmounted history dataset) is refused at start; -history-init
// creates the deliberately empty v3 index. The test processor opens the history with the
// configuration of processor.NewProcessorE (the database as the group database check,
// HistoryAllowInit from the flag), only without its DNS check.
func TestMboxCmdHistoryInit(t *testing.T) {
	miNeedDB(t)
	miSetup(t)
	oldEnable, oldInit := history.ENABLE_HISTORY, processor.HistoryAllowInit
	t.Cleanup(func() { history.ENABLE_HISTORY, processor.HistoryAllowInit = oldEnable, oldInit })
	newProcessor = func(db *database.Database, hashLen int) (*processor.Processor, error) {
		cfg := processor.HistoryConfigFor(db.GetDataDir(), hashLen, db)
		cfg.BatchTimeout = 50 // ms
		cfg.MaxConnections = 4
		return miNewProcessorCfg(db, cfg)
	}
	data := filepath.Join(t.TempDir(), "data")
	histDir := filepath.Join(data, "history")

	// an import without the history: group databases with articles, no history index
	code, sum := miRun(t, "-data", data, "-trackdb", "off", "-history=false", miWrite(t, t.TempDir(), "g.mbox", miFixture()))
	if code != 0 {
		t.Fatalf("import with -history=false: exit %d", code)
	}
	miCheck(t, sum, 3, 2, 0, 0, 0, "no-subject=1")

	const id4 = "<history-init-four@mbox.test.invalid>"
	in := miWrite(t, t.TempDir(), "h.mbox", miArticle(id4, miAlpha, "fourth"))

	// the empty history directory is refused, nothing is created in it
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	code, _ = miRun(t, "-data", data, "-trackdb", "off", "-mark-done=false", in)
	log.SetOutput(os.Stderr) // the buffer is read only after the logger stopped writing to it
	if code != 1 {
		t.Fatalf("empty history beside group databases with articles: exit %d, want 1\n%s", code, buf.String())
	}
	if out := buf.String(); !strings.Contains(out, "group databases exist") || !strings.Contains(out, "-history-init") {
		t.Fatalf("refusal not logged:\n%s", out)
	}
	for _, name := range []string{history.V3VersionFile, history.V3ManifestFile, history.V3FileName(0), history.V2FileName(0)} {
		if miExists(filepath.Join(histDir, name)) {
			t.Errorf("refused start left %s", name)
		}
	}

	// -history-init: a new empty v3 index, which learns the articles of this run only
	code, sum = miRun(t, "-data", data, "-trackdb", "off", "-mark-done=false", "-history-init", in)
	if code != 0 {
		t.Fatalf("import with -history-init: exit %d", code)
	}
	miCheck(t, sum, 1, 1, 0, 0, 0, "-")
	miWithHistory(t, data, func(h *history.History) {
		if !h.IsV3() {
			t.Fatal("history not in v3 mode after -history-init")
		}
		if ok, err := h.Exists(id4); err != nil || !ok {
			t.Errorf("Exists(%s) = %v, %v; want true", id4, ok, err)
		}
		if ok, err := h.Exists(miID1); err != nil || ok {
			t.Errorf("Exists(%s) = %v, %v; want false (imported without the history)", miID1, ok, err)
		}
	})
}
