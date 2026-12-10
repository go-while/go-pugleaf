//go:build unix

package history

// Init lock of the v3 classification (plan history-v3 section 7): every process that finds no
// VERSION takes an exclusive flock on history.init.lock before it looks at the directory. The
// kernel releases it when the process exits.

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
