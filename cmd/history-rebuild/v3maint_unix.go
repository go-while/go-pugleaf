//go:build linux || darwin || freebsd

package main

import (
	"os"
	"syscall"
)

// v3NoFileLimit is the soft RLIMIT_NOFILE of this process (0 = unknown)
func v3NoFileLimit() uint64 {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return 0
	}
	return uint64(rl.Cur)
}

// v4RecordSize is the block size of a file as the filesystem reports it; on ZFS the recordsize it was written with
func v4RecordSize(path string) int64 {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0
	}
	return int64(st.Blksize)
}

// v3OpenFDs counts the open descriptors of this process (/proc/self/fd, else /dev/fd; -1 when
// neither can be read). The directory read itself holds one more for a moment.
func v3OpenFDs() int {
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		if entries, err := os.ReadDir(dir); err == nil {
			return len(entries)
		}
	}
	return -1
}
