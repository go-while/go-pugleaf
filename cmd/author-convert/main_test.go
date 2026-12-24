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

// TestFinishBloom: an incomplete run writes only the checkpoint; a complete one publishes the
// bloom file and removes the checkpoint.
func TestFinishBloom(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", database.AuthorBloomFileName)
	b := database.NewAuthorBloom()
	b.SetGroup("a.b", 1, []string{"x@y.invalid"}, database.DefaultAuthorBloomBitsPerKey)
	if err := finishBloom(b, path, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete run published %s (%v)", path, err)
	}
	if _, err := database.LoadAuthorBloom(path + ".partial"); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if err := finishBloom(b, path, true); err != nil {
		t.Fatal(err)
	}
	if l, err := database.LoadAuthorBloom(path); err != nil || l.Len() != 1 {
		t.Fatalf("published file: %v", err)
	}
	if _, err := os.Stat(path + ".partial"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkpoint left after publishing (%v)", err)
	}
}
