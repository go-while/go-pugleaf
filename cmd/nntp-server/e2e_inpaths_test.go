package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/inpaths"
)

func TestE2EInpathsRecordsCommittedPeerArticle(t *testing.T) {
	e2eNeedDB(t)
	root := t.TempDir()
	recorder, err := inpaths.Open(root, "server")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		e2eDB.SetCommittedPathHook(nil)
		_ = recorder.Close()
	})

	const (
		relay  = "inpaths-test-relay.invalid"
		origin = "inpaths-test-origin.invalid"
	)
	recorded := make(chan struct{}, 1)
	e2eDB.SetCommittedPathHook(func(path, crosspostID string) {
		if !strings.Contains(path, relay) {
			return
		}
		recorder.Add(path, crosspostID)
		select {
		case recorded <- struct{}{}:
		default:
		}
	})

	group := e2eGroup(t, "inpaths")
	id := e2eMsgID("inpaths")
	head := e2eHead(id, group, "Inpaths capture", e2eNow())
	head[0] = "Path: " + relay
	head = slices.Insert(head, 1, " !"+origin+"!not-for-mail")
	c := e2eDial(t)
	if code, line, sent := c.Ihave(id, e2eArticle(head, []string{"body"})); code != 235 || !sent {
		t.Fatalf("IHAVE %q (sent=%t), want acceptance", line, sent)
	}
	select {
	case <-recorded:
	case <-time.After(testWait):
		t.Fatal("committed article did not reach the inpaths recorder")
	}
	if err := recorder.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "logs", "path")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("published dumps = %v (%v), want one dump", entries, err)
	}
	file, err := os.Open(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	dump, err := inpaths.ReadDump(file)
	if err != nil {
		t.Fatal(err)
	}
	if dump.Articles != 1 || !strings.Contains(entries[0].Name(), ".server.") {
		t.Fatalf("unexpected server dump %q with %d articles", entries[0].Name(), dump.Articles)
	}
	if !slices.Contains(dump.Links, inpaths.Link{From: relay, To: origin, Count: 1}) {
		t.Fatalf("folded Path hop %s!%s missing from dump links %v", relay, origin, dump.Links)
	}
}
