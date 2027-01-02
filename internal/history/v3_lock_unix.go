//go:build unix

package history

// Init lock of the v3 classification (plan history-v3 section 7): every process that finds no
// VERSION takes an exclusive flock on history.init.lock before it looks at the directory; with
// VERSION present the directory is checked and the 16 files are opened under a shared flock
// (lockV3InitNoWait). The kernel releases it when the process exits.

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"syscall"
	"time"
)

// openLockFile opens (and creates, when it can) the advisory lock file at path. flock works on
// a read-only descriptor as well, so when the read-write open is denied (a lock file created
// by another user with mode 0644, or a read-only filesystem) it falls back to a read-only open
// of the existing file. The error names both attempts when neither works.
func openLockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, fs.ErrPermission) && !errors.Is(err, syscall.EROFS) {
		return nil, err
	}
	f, rerr := os.Open(path)
	if rerr == nil {
		return f, nil
	}
	return nil, fmt.Errorf("lock file %s can not be opened read-write (%w) nor read-only (%w): every process that uses the history directory needs read access to it (check the owner and mode of the file and of the directory)",
		path, err, rerr)
}

// lockV3Init waits for the exclusive flock on path and returns the function that releases it.
// It logs every 10 s while another process holds the lock.
func lockV3Init(path string) (unlock func(), err error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	lastLog := time.Now()
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, err
		}
		if time.Since(lastLog) >= 10*time.Second {
			log.Printf("[HISTORY] waiting for %s: another process classifies or initializes the history directory", path)
			lastLog = time.Now()
		}
		time.Sleep(50 * time.Millisecond)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) // closing the file releases it as well
		f.Close()
	}, nil
}

// lockV3InitNoWait takes the flock on path, shared or exclusive, for an open of an index with
// VERSION present: it retries for v3JobLockGrace (another process finishing an init holds the
// lock exclusively for a moment) and then refuses with errV3JobRunning instead of waiting
// (history-rebuild -v3-rebuild holds the lock exclusively for its whole run). Shared holders
// never block each other, so services that start together all open.
func lockV3InitNoWait(path string, exclusive bool) (unlock func(), err error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	deadline := time.Now().Add(v3JobLockGrace)
	for {
		err = syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, err
		}
		if !time.Now().Before(deadline) {
			f.Close()
			return nil, fmt.Errorf("%s is held exclusively by another process: %w", path, errV3JobRunning)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// flockExclusive waits for the exclusive flock on f. The lock belongs to the open file, so goroutines of one process
// do not exclude each other.
func flockExclusive(f *os.File) error {
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func funlock(f *os.File) { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }

// syncDir fsyncs a directory, so renames and new names in it are durable
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
