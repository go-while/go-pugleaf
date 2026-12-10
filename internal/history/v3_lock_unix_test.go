//go:build unix

package history

// The init lock and the reject prune lock fall back to a read-only open when the lock file
// can not be opened read-write (plan history-v3 wave 2, v3-backend-followups): flock works on
// a read-only descriptor.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func v3TestSkipRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root opens every file read-write")
	}
}

// v3TestLockHeld reports whether another open file description can not take the flock on path
func v3TestLockHeld(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return false
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("flock: %v", err)
	}
	return true
}

func TestV3InitLockReadOnlyFallback(t *testing.T) {
	v3TestSkipRoot(t)
	dir := t.TempDir()
	path := filepath.Join(dir, V3InitLockFile)
	if err := os.WriteFile(path, nil, 0444); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockV3Init(path)
	if err != nil {
		t.Fatalf("lockV3Init on a read-only lock file: %v", err)
	}
	if !v3TestLockHeld(t, path) {
		t.Error("the read-only descriptor does not hold the lock")
	}
	unlock()
	if v3TestLockHeld(t, path) {
		t.Error("lock still held after unlock")
	}

	// neither read-write nor read-only: a clear error naming both
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0644) })
	if _, err := lockV3Init(path); err == nil {
		t.Fatal("lockV3Init on an unreadable lock file succeeded")
	} else if !strings.Contains(err.Error(), "read-write") || !strings.Contains(err.Error(), "nor read-only") ||
		!errors.Is(err, os.ErrPermission) {
		t.Errorf("error = %v, want both attempts named", err)
	}

	// read-only directory without a lock file: no create, no fallback file to open
	ro := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(ro, 0555); err != nil {
		t.Fatal(err)
	}
	if _, err := lockV3Init(filepath.Join(ro, V3InitLockFile)); err == nil || !strings.Contains(err.Error(), "nor read-only") {
		t.Errorf("lock in a read-only directory without the file: %v", err)
	}
}

// TestV3InitLockReadOnlyOpen: NewHistory classifies and creates the index with a lock file it
// can only read, and refuses with the lock error when it can not even read it
func TestV3InitLockReadOnlyOpen(t *testing.T) {
	v3TestSkipRoot(t)
	dir := v3TestDir(t)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, V3InitLockFile)
	if err := os.WriteFile(path, nil, 0444); err != nil {
		t.Fatal(err)
	}
	if h := v3TestOpen(t, v3TestConfig(dir)); !h.IsV3() {
		t.Fatal("not v3")
	}

	dir = v3TestDir(t)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir, V3InitLockFile)
	if err := os.WriteFile(path, nil, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0644) })
	v3TestOpenErr(t, v3TestConfig(dir), "history init lock: lock file")
	if _, err := os.Stat(filepath.Join(dir, V3VersionFile)); err == nil {
		t.Error("index created without the lock")
	}
}

func TestRejectPruneLockReadOnlyFallback(t *testing.T) {
	v3TestSkipRoot(t)
	path := filepath.Join(t.TempDir(), pruneLockFileName)
	if err := os.WriteFile(path, nil, 0444); err != nil {
		t.Fatal(err)
	}
	f1, ok, err := acquirePruneLock(path)
	if err != nil || !ok || f1 == nil {
		t.Fatalf("acquirePruneLock on a read-only lock file = %v, %v, %v", f1, ok, err)
	}
	f2, ok, err := acquirePruneLock(path)
	if err != nil || ok || f2 != nil {
		releasePruneLock(f2)
		t.Errorf("second acquirePruneLock = %v, %v, %v; want not held, no error", f2, ok, err)
	}
	releasePruneLock(f1)

	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0644) })
	if f, ok, err := acquirePruneLock(path); err == nil || ok || f != nil {
		releasePruneLock(f)
		t.Errorf("acquirePruneLock on an unreadable file = %v, %v, %v; want an error", f, ok, err)
	} else if !strings.Contains(err.Error(), "nor read-only") {
		t.Errorf("error = %v, want both attempts named", err)
	}
}
