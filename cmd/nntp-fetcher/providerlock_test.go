//go:build unix

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The provider lock is exclusive per provider (also against a second open in the same
// process, as a second fetcher would hold it), free again after release, independent
// between providers, and its file stays in <data>/progress.db/ whatever the provider name.
func TestProviderLock(t *testing.T) {
	data := t.TempDir()
	release, err := lockProvider(data, "prov-a")
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	if _, err := lockProvider(data, "prov-a"); !errors.Is(err, errProviderBusy) {
		t.Fatalf("second lock while held: %v, want errProviderBusy", err)
	}
	other, err := lockProvider(data, "prov-b")
	if err != nil {
		t.Fatalf("another provider while prov-a is held: %v", err)
	}
	other()
	release()
	again, err := lockProvider(data, "prov-a")
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	again()

	// a lock file another user made (here: made read-only) is still locked, read-only, and
	// still exclusive (as root the chmod does not bind: the lock then opens read-write)
	if err := os.Chmod(providerLockPath(data, "prov-a"), 0o444); err != nil {
		t.Fatal(err)
	}
	ro, err := lockProvider(data, "prov-a")
	if err != nil {
		t.Fatalf("lock on a read-only lock file: %v", err)
	}
	if _, err := lockProvider(data, "prov-a"); !errors.Is(err, errProviderBusy) {
		t.Fatalf("second lock while the read-only lock is held: %v, want errProviderBusy", err)
	}
	ro()

	dir := filepath.Join(data, "progress.db")
	seen := make(map[string]string)
	for _, name := range []string{"../../etc/passwd", "a/b", "a_b", ".hidden", "", "news.example.org", strings.Repeat("x", 300)} {
		p := providerLockPath(data, name)
		if filepath.Dir(p) != dir {
			t.Errorf("lock of %q at %s, outside %s", name, p, dir)
		}
		if prev, dup := seen[p]; dup {
			t.Errorf("providers %q and %q share the lock file %s", prev, name, p)
		}
		seen[p] = name
	}
}
