//go:build linux || darwin || freebsd

package main

// -v3-migrate system calls: free space, open file limit, init lock.

import (
	"errors"
	"log"
	"os"
	"syscall"
)

const v3Supported = true

// v3WarnOwner warns when the history directory belongs to another user than the one running
// the tool (the new files would get the wrong owner)
func v3WarnOwner(dir string) {
	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err != nil {
		return
	}
	if uid := os.Getuid(); uint64(st.Uid) != uint64(uid) {
		log.Printf("%s WARNING: %s belongs to uid %d, this process runs as uid %d: the new files get uid %d (run the tool as the directory's owner)",
			v3Log, dir, st.Uid, uid, uid)
	}
}

// v3DiskFree returns the bytes available to this user and the device of the filesystem of path
func v3DiskFree(path string) (free, dev uint64, err error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, 0, err
	}
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, 0, err
	}
	return uint64(fs.Bavail) * uint64(fs.Bsize), uint64(st.Dev), nil
}

// v3RaiseNoFile raises the soft RLIMIT_NOFILE to the hard limit when it is below need; false when
// the hard limit is below need (the soft limit is raised to the hard limit all the same)
func v3RaiseNoFile(need uint64) (bool, error) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return false, err
	}
	if uint64(rl.Cur) >= need {
		return true, nil
	}
	if rl.Cur < rl.Max {
		rl.Cur = rl.Max
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
			return false, err
		}
	}
	return uint64(rl.Max) >= need, nil
}

// v3LockInit takes the exclusive flock on history.init.lock without waiting
func v3LockInit(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errV3LockBusy
		}
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
