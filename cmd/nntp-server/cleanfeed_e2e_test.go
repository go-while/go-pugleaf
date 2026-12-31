package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
)

func TestE2ECleanfeedIntake(t *testing.T) {
	if err := e2eRunIsolated(t, testWait, func(t *testing.T) {
		if c := e2eDial(t); strings.Contains(c.Greeting, "+CF") {
			t.Fatalf("disabled greeting: %q", c.Greeting)
		}
		if err := e2eDB.SetConfigBool(config.CleanfeedNNTP, true); err != nil {
			t.Fatal(err)
		}
		// our own identity is listed: the filter must see the Path as the peer sent it
		dir := filepath.Join(e2eDB.GetDataDir(), "cfg", "cleanfeed")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "bad_paths"), []byte(e2eHostname+"\nbad.hop.invalid\n"), 0600); err != nil {
			t.Fatal(err)
		}
		e2eDB.StartCleanfeed(config.CleanfeedNNTP)
		c := e2ePoster(t)
		if !strings.HasSuffix(c.Greeting, " +CF") {
			t.Fatalf("enabled greeting: %q", c.Greeting)
		}
		g, id := e2eGroup(t, "cf"), e2eMsgID("cf")
		offer := func() {
			t.Helper()
			if code, line := c.Cmd("IHAVE %s", id); code != 335 {
				t.Fatalf("IHAVE reply: %q, want 335", line)
			}
		}
		head := e2eHead(id, g, "Cleanfeed intake", e2eNow())
		offer()
		binary := append(append([]string(nil), head...), "Content-Type: application/octet-stream")
		if err := c.Send(e2eWire(binary, []string{"binary-type fixture"})); err != nil {
			t.Fatal(err)
		}
		if code, line, err := c.ReadStatus(); err != nil || code != 437 || !strings.Contains(line, "CF-BINARY-MIME") {
			t.Fatalf("filtered IHAVE: %d %q %v", code, line, err)
		}
		offer() // policy refusals release the claim without remembering the ID
		if err := c.Send(e2eWire(head, []string{"ordinary text"})); err != nil {
			t.Fatal(err)
		}
		if code, line, err := c.ReadStatus(); err != nil || code != 235 {
			t.Fatalf("corrected IHAVE: %d %q %v", code, line, err)
		}
		e2eWaitStored(t, id, g)

		take := func(path string, want int, text string) {
			t.Helper()
			id := e2eMsgID("cf")
			head := e2eHead(id, g, "Cleanfeed takethis", e2eNow())
			head[0] = "Path: " + path
			if err := c.Send("TAKETHIS " + id + "\r\n" + e2eWire(head, []string{"ordinary text"})); err != nil {
				t.Fatal(err)
			}
			if code, line, err := c.ReadStatus(); err != nil || code != want || !strings.Contains(line, text) {
				t.Fatalf("TAKETHIS with Path %s: %d %q %v, want %d %s", path, code, line, err, want, text)
			}
		}
		take("e2e.client.invalid!bad.hop.invalid!not-for-mail", 439, "CF-BAD-PATH")
		take("e2e.client.invalid!not-for-mail", 239, "")
	}); err != nil {
		t.Fatal(err)
	}
}
