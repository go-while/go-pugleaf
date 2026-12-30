package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/history/historytest"
	"github.com/go-while/go-pugleaf/internal/models"
)

func TestV5Rebuild25Groups(t *testing.T) {
	db := xrefTestDB(t)
	root := db.GetDataDir()
	var first int64
	for j := range 25 {
		name := fmt.Sprintf("trial.g%02d", j)
		rows := map[int64]string{1: "<crosspost@test>", int64(8000 + j): fmt.Sprintf("<old-%c-%d@test>", 0x80, j), int64(100000 + j): fmt.Sprintf("<gap-%d@test>", j)}
		rows[27] = "<old-" + string([]byte{0xff}) + name + "@test>"
		id := xrefTestGroup(t, db, name, rows)
		if j == 0 {
			first = id
		}
	}
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: "trial.nofile", Active: true}); err != nil {
		t.Fatal(err)
	}
	_, cfg := historytest.Server(t, nil)
	if err := db.SetHistoryRemote(cfg.Address, cfg.Password); err != nil {
		t.Fatal(err)
	}
	remote, err := rebuildRemote(root)
	if err != nil || remote.Address != cfg.Address || remote.Password != cfg.Password {
		t.Fatal("remote not selected", err)
	}
	hd := filepath.Join(root, "history")
	if err := os.WriteFile(hd, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "cfg", "history-0000000000000000")
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeRebuildProgress(other, "zzz"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	h := historytest.Client(t, remote)
	h.AddArticleAt("<crosspost@test>", first, 999)
	h.AddArticleAt("<gone@test>", first, 22)
	h.AddReject("<reject@test>")
	xrefWaitPending(t, h)
	st := runGroups(ctx, db, h, root, hd, 1000, 10000, false, false, false)
	if st.Errors != 0 || st.HistoryQueued != 100 {
		t.Fatalf("top-up: %+v", st)
	}
	xrefWaitPending(t, h)
	st = runGroups(ctx, db, h, root, hd, 1000, 10000, false, false, false)
	if st.Errors != 0 || st.HistoryQueued != 0 || st.HistoryPresent != 100 {
		t.Fatalf("repeat: %+v", st)
	}
	if l, err := h.LookupLocations("<crosspost@test>"); err != nil || len(l) != 25 {
		t.Fatal(l, err)
	}
	if mark, err := readRebuildProgress(other); err != nil || mark != "zzz" {
		t.Fatal(mark, err)
	}
	rd, err := h.RemoteReader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	opts := &v3TrimOptions{DataDir: root, HistoryDir: filepath.Join(root, "cfg", "remote-history"), TmpDir: t.TempDir(), MemBytes: 1 << 20, Remote: rd, Validate: true}
	s, err := runV3Trim(ctx, opts, db, nil)
	if err != nil || s.Found != 100 || s.WrongNumber+s.Missing+s.NoNumber != 0 || s.Stale != 1 || s.RejRows != 1 || s.GroupsNoFile != 1 {
		t.Fatalf("validate: %+v %v", s, err)
	}
	opts.Validate = false
	s, err = runV3Trim(ctx, opts, db, h)
	if err != nil || s.Removed != 1 || s.Errors != 0 {
		t.Fatalf("trim: %+v %v", s, err)
	}
	xrefWaitPending(t, h)
	if found, err := h.Exists("<gone@test>"); found || err != nil {
		t.Fatal(found, err)
	}
	opts.Validate = true
	s, err = runV3Trim(ctx, opts, db, nil)
	if err != nil || s.Found != 100 || s.Stale+s.WrongNumber+s.Missing+s.NoNumber != 0 {
		t.Fatalf("after trim: %+v %v", s, err)
	}
	t.Logf("25 populated groups, 1 absent, %d locations, %d rejects, %d stale after trim", s.Found, s.RejRows, s.Stale)
	v3mClose(t, h)
	if err := db.SetHistoryRemote("", ""); err != nil {
		t.Fatal(err)
	}
	if local, err := db.HistoryRemote(); err != nil || local != (history.RemoteConfig{}) {
		t.Fatal("failed to restore local mode", err)
	}
}
