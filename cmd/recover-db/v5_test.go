package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history/historytest"
)

func TestV5CaseMergeWithoutLocalFiles(t *testing.T) {
	db := adfOptOpenDB(t)
	ids := cmGroups(t, db, map[string]bool{"net.general": true, "NET.general": true})
	mid := "<remote@cm>"
	cmInsert(t, db, "NET.general", 1, mid, "", "v")
	_, cfg := historytest.Server(t, nil)
	if err := db.SetHistoryRemote(cfg.Address, cfg.Password); err != nil {
		t.Fatal(err)
	}
	if code := runCaseMergeMode(db, db.GetDataDir(), "$all", true, false); code != 0 {
		t.Fatal(code)
	}
	if _, err := os.Stat(filepath.Join(db.GetDataDir(), "history", "VERSION")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	h := historytest.Client(t, cfg)
	l, err := h.LookupLocations(mid)
	if err != nil || len(l) != 1 || l[0].GroupID != ids["net.general"] || l[0].ArticleNum == 0 {
		t.Fatal(l, err)
	}
}
