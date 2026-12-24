package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// TestDedupe: a group named twice (overlapping -group and -groups-file) is converted once.
func TestDedupe(t *testing.T) {
	got := dedupe([]string{"a.b", "c.d", "a.b", "e.f", "c.d"})
	if want := []string{"a.b", "c.d", "e.f"}; !reflect.DeepEqual(got, want) {
		t.Errorf("dedupe = %v, want %v", got, want)
	}
}

// TestFlagError: converting needs -force and the acknowledgement that the history index must be
// rebuilt; a dry run needs neither.
func TestFlagError(t *testing.T) {
	for _, tc := range []struct {
		dry, force, ack, ok bool
	}{
		{dry: true, ok: true},
		{force: false, ack: true},
		{force: true, ack: false},
		{force: true, ack: true, ok: true},
	} {
		if msg := flagError(tc.dry, tc.force, tc.ack); (msg == "") != tc.ok {
			t.Errorf("dry %v force %v ack %v: %q", tc.dry, tc.force, tc.ack, msg)
		}
	}
}

// TestCheckpointInterrupted: a run over A, B, C is interrupted after A; a retry of B alone
// keeps C in the selection and publishes nothing; the retry of C publishes the file and
// removes the checkpoint.
func TestCheckpointInterrupted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", database.AuthorBloomFileName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	b := database.NewAuthorBloom()
	cp, err := loadCheckpoint(path + ".partial.json")
	if err != nil {
		t.Fatal(err)
	}
	cp.add([]string{"g.a", "g.b", "g.c"})
	b.SetGroup("g.a", 1, []string{"a@x.invalid"}, database.DefaultAuthorBloomBitsPerKey)
	cp.markDone("g.a")
	retry := func(name string) bool {
		t.Helper()
		cp, err := loadCheckpoint(path + ".partial.json")
		if err != nil {
			t.Fatal(err)
		}
		if b, err = database.LoadAuthorBloom(path + ".partial"); err != nil {
			t.Fatal(err)
		}
		cp.add([]string{name})
		b.SetGroup(name, 1, []string{name + "@x.invalid"}, database.DefaultAuthorBloomBitsPerKey)
		cp.markDone(name)
		complete, err := finishBloom(b, path, cp)
		if err != nil {
			t.Fatal(err)
		}
		return complete
	}
	if complete, err := finishBloom(b, path, cp); err != nil || complete {
		t.Fatalf("interrupted run: complete %v, %v", complete, err)
	}
	if retry("g.b") {
		t.Fatal("retry of g.b alone published although g.c is not done")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bloom file published with g.c outstanding (%v)", err)
	}
	if !retry("g.c") {
		t.Fatal("retry of g.c: not complete")
	}
	l, err := database.LoadAuthorBloom(path)
	if err != nil || l.Len() != 3 {
		t.Fatalf("published file: %v groups, %v; want 3", l, err)
	}
	for _, p := range []string{path + ".partial", path + ".partial.json"} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left after publishing (%v)", p, err)
		}
	}
}
