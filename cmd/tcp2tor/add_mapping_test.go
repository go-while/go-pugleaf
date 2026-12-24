package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const commentedMapping = "127.0.0.1:11119:sample.onion:119 # news\n"

// issues.md #19: a mapping that exists with an inline comment is not appended again.
func TestAddSkipsCommentedDuplicate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tor.cfg")
	if err := os.WriteFile(path, []byte(commentedMapping), 0600); err != nil {
		t.Fatal(err)
	}
	addEntryToConfigFile(path, "127.0.0.1", 11119, "sample.onion:119", false)
	configs, _, err := parseConfigFile(path, "", "127.0.0.1", 9050, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 {
		t.Fatalf("got %d listeners after reload, want 1", len(configs))
	}
}

// issues.md #19: another target for the same listen address is refused before writing
// (addEntryToConfigFile exits on refusal, so it runs in a child test process).
func TestAddRejectsConflictingMapping(t *testing.T) {
	if p := os.Getenv("TCP2TOR_TEST_ADD_CONFLICT"); p != "" {
		addEntryToConfigFile(p, "127.0.0.1", 11119, "other.onion:119", false)
		os.Exit(0)
	}
	path := filepath.Join(t.TempDir(), "tor.cfg")
	if err := os.WriteFile(path, []byte(commentedMapping), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAddRejectsConflictingMapping$")
	cmd.Env = append(os.Environ(), "TCP2TOR_TEST_ADD_CONFLICT="+path)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("child process hung: %v\n%s", ctx.Err(), out)
	}
	if err == nil {
		t.Fatalf("conflicting -add succeeded:\n%s", out)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != commentedMapping {
		t.Fatalf("config file changed (%v):\n%s", err, got)
	}
}

// TestAddAfterLastLineWithoutNewline: a valid file whose last line has no newline keeps
// loading after -add (the new entry starts a line of its own).
func TestAddAfterLastLineWithoutNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tor.cfg")
	if err := os.WriteFile(path, []byte("127.0.0.1:11119:sample.onion:119"), 0600); err != nil {
		t.Fatal(err)
	}
	addEntryToConfigFile(path, "127.0.0.1", 11120, "other.onion:119", false)
	configs, _, err := parseConfigFile(path, "", "127.0.0.1", 9050, "", "")
	if err != nil {
		t.Fatalf("config does not load after -add: %v", err)
	}
	if len(configs) != 2 {
		t.Fatalf("got %d listeners after reload, want 2", len(configs))
	}
}
