//go:build linux || darwin || freebsd

package main

import "syscall"

// v3NoFileLimit is the soft RLIMIT_NOFILE of this process (0 = unknown)
func v3NoFileLimit() uint64 {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return 0
	}
	return uint64(rl.Cur)
}
