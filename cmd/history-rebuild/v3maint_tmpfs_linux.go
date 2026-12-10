//go:build linux

package main

import "syscall"

// v3TmpfsMagic is TMPFS_MAGIC of statfs(2)
const v3TmpfsMagic = 0x01021994

// v3IsTmpfs reports whether path is on a tmpfs (RAM)
func v3IsTmpfs(path string) (bool, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return false, err
	}
	return int64(fs.Type) == v3TmpfsMagic, nil
}
