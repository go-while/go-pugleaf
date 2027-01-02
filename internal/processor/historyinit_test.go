package processor

// The group database check and -history-init through the configuration NewProcessorE uses
// (plan history-v3 section 7): an empty history directory becomes a v3 index while no group
// database has articles; beside groups with articles it is refused unless HistoryAllowInit.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history"
)

func TestHistoryInitByGroupDBCheck(t *testing.T) {
	db := flNntpdbOpenDB(t)
	oldEnable, oldInit := history.ENABLE_HISTORY, HistoryAllowInit
	history.ENABLE_HISTORY = true
	t.Cleanup(func() { history.ENABLE_HISTORY, HistoryAllowInit = oldEnable, oldInit })

	open := func(dataDir string) (*history.History, error) {
		cfg := HistoryConfigFor(dataDir, 7, db)
		cfg.BatchTimeout = 50 // ms
		cfg.MaxConnections = 2
		return history.NewHistory(cfg, nil)
	}
	wantV3 := func(name, dataDir string) {
		t.Helper()
		h, err := open(dataDir)
		if err != nil {
			t.Fatalf("%s: NewHistory: %v", name, err)
		}
		v3 := h.IsV3()
		if err := h.Close(); err != nil {
			t.Errorf("%s: history close: %v", name, err)
		}
		if !v3 {
			t.Fatalf("%s: history not in v3 mode", name)
		}
		if _, err := os.Stat(filepath.Join(dataDir, "history", history.V3VersionFile)); err != nil {
			t.Fatalf("%s: no VERSION: %v", name, err)
		}
	}

	// a fresh install: no newsgroup with articles, no group database
	HistoryAllowInit = false
	wantV3("fresh", db.GetDataDir())

	// a group with articles (counters of the main database): an empty history directory is
	// refused and nothing is created in it
	if _, err := db.GetMainDB().Exec(`INSERT INTO newsgroups (name, message_count, high_water) VALUES ('hist.init.full', 5, 5)`); err != nil {
		t.Fatal(err)
	}
	refused := t.TempDir()
	h, err := open(refused)
	if err == nil {
		v3 := h.IsV3()
		_ = h.Close()
		t.Fatalf("empty history beside a group with articles: opened (v3=%v), want a refusal", v3)
	}
	if !strings.Contains(err.Error(), "group databases exist") || !strings.Contains(err.Error(), "-history-init") {
		t.Fatalf("refusal = %v, want the unmounted-dataset message naming -history-init", err)
	}
	for _, name := range []string{history.V3VersionFile, history.V3ManifestFile, history.V3FileName(0), history.V2FileName(0)} {
		if _, err := os.Stat(filepath.Join(refused, "history", name)); err == nil {
			t.Errorf("refused init left %s", name)
		}
	}

	// -history-init: the deliberately empty history is created
	HistoryAllowInit = true
	wantV3("history-init", refused)
}
