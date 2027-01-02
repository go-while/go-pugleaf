//go:build unix

package history

// An open of an existing v3 index (VERSION present) checks the directory and opens the 16 files
// under a shared hold of history.init.lock and refuses while a history job (history-rebuild
// -v3-rebuild) holds it exclusively (round-0 review finding B of the history v3 council).

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// v3TestFlock tries a non-blocking flock of kind how on path through a new open file description
// and reports whether it was granted (released again at once)
func v3TestFlock(t *testing.T, path string, how int) bool {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
	if err == nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return true
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("flock: %v", err)
	}
	return false
}

// v3TestHoldLock takes a flock of kind how on path (blocking) and releases it at cleanup or
// when the returned function is called
func v3TestHoldLock(t *testing.T, path string, how int) func() {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		t.Fatal(err)
	}
	done := false
	release := func() {
		if !done {
			done = true
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			f.Close()
		}
	}
	t.Cleanup(release)
	return release
}

func v3TestManifestExists(t *testing.T, dir string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(dir, V3ManifestFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func v3TestSetHook(t *testing.T, fn func(point string)) {
	t.Helper()
	v3TestHook = fn
	t.Cleanup(func() { v3TestHook = nil })
}

// TestV3OpenUnderSharedLock: the files are opened while this process holds the init lock
// shared (another shared holder gets in, an exclusive one does not); the lock is released after
// the open
func TestV3OpenUnderSharedLock(t *testing.T) {
	dir, _ := v3TestClosedIndex(t)
	path := filepath.Join(dir, V3InitLockFile)
	var points []string
	v3TestSetHook(t, func(point string) {
		points = append(points, point)
		if point != "locked" {
			return
		}
		if v3TestFlock(t, path, syscall.LOCK_EX) {
			t.Error("exclusive lock granted while the files are being opened")
		}
		if !v3TestFlock(t, path, syscall.LOCK_SH) {
			t.Error("a second shared holder was refused while the files are being opened")
		}
	})
	h := v3TestOpen(t, v3TestConfig(dir))
	if !h.IsV3() {
		t.Fatal("not v3")
	}
	if strings.Join(points, ",") != "before-lock,locked" {
		t.Fatalf("hook points %v", points)
	}
	if !v3TestFlock(t, path, syscall.LOCK_EX) {
		t.Error("init lock still held after the open")
	}
}

// TestV3OpenRefusedWhileJobHoldsLock: a held exclusive lock (a rebuild) makes NewHistory refuse
// instead of waiting; nothing in the directory changes; the open works once it is released
func TestV3OpenRefusedWhileJobHoldsLock(t *testing.T) {
	old := v3JobLockGrace
	v3JobLockGrace = 0
	t.Cleanup(func() { v3JobLockGrace = old })
	dir, salt := v3TestClosedIndex(t)
	release := v3TestHoldLock(t, filepath.Join(dir, V3InitLockFile), syscall.LOCK_EX)
	before := v3TestEntries(t, dir)
	err := v3TestOpenErr(t, v3TestConfig(dir), "a history job is running")
	if !errors.Is(err, errV3JobRunning) {
		t.Fatalf("error %v does not wrap errV3JobRunning", err)
	}
	if after := v3TestEntries(t, dir); strings.Join(after, ",") != strings.Join(before, ",") {
		t.Fatalf("refused open changed the directory: %v -> %v", before, after)
	}
	// a leftover init MANIFEST is not removed while the lock is held either
	v3TestWriteManifest(t, dir, V3ManifestInit, salt)
	v3TestOpenErr(t, v3TestConfig(dir), "a history job is running")
	if !v3TestManifestExists(t, dir) {
		t.Fatal("MANIFEST removed while a history job holds the lock")
	}
	release()
	if h := v3TestOpen(t, v3TestConfig(dir)); !h.IsV3() {
		t.Fatal("not v3 after the lock was released")
	}
	if v3TestManifestExists(t, dir) {
		t.Fatal("leftover init MANIFEST not removed")
	}
}

// TestV3OpenRereadsVersionUnderLock: a VERSION replaced between the first read and the lock (a
// -new-salt rebuild publishing) is read again: the index opens with the new salt
func TestV3OpenRereadsVersionUnderLock(t *testing.T) {
	dir, salt := v3TestClosedIndex(t)
	next := salt
	next[0] ^= 0xff
	v3TestSetHook(t, func(point string) {
		if point != "before-lock" {
			return
		}
		v := V3Version{Format: V3FormatVersion, Files: V3NumFiles, Salt: next, Created: time.Now().UTC()}
		if err := v3WriteFileAtomic(dir, V3VersionFile, V3FormatVersionFile(v)); err != nil {
			t.Fatal(err)
		}
	})
	h := v3TestOpen(t, v3TestConfig(dir))
	k, ok := h.KeyOf(v3HelperProbe)
	if !ok || k != V3Key(next[:], v3HelperProbe) {
		t.Fatalf("key %d (v3 %v), want the key of the new salt %d (old salt: %d)", k, ok, V3Key(next[:], v3HelperProbe), V3Key(salt[:], v3HelperProbe))
	}
}

// TestV3TwoProcessesSharedOpen: two processes open an existing index together while a third
// holder keeps the lock shared (both get in); with the lock held exclusively a process refuses
func TestV3TwoProcessesSharedOpen(t *testing.T) {
	dir, salt := v3TestClosedIndex(t)
	path := filepath.Join(dir, V3InitLockFile)
	release := v3TestHoldLock(t, path, syscall.LOCK_SH)
	keys := v3RunHelpers(t, dir, []int64{1, 2})
	want := strconv.FormatInt(V3Key(salt[:], v3HelperProbe), 10)
	for i, k := range keys {
		if k != want {
			t.Fatalf("helper %d key %s, want %s", i, k, want)
		}
	}
	release()

	release = v3TestHoldLock(t, path, syscall.LOCK_EX)
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV3HelperProcess$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), v3HelperDirEnv+"="+dir, v3HelperRefuse+"=1")
	out := &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	text := out.String()
	if len(text) > 8192 {
		text = text[len(text)-8192:]
	}
	if err != nil || !strings.Contains(text, "REFUSED ") {
		t.Fatalf("helper with the lock held exclusively: %v\n%s", err, text)
	}
}
