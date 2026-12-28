//go:build unix

package main

import (
	"os"
	"syscall"
)

// A replacement must remain readable by the same owner and group.
func preserveActiveOwner(file *os.File, old os.FileInfo) error {
	current, err := file.Stat()
	if err != nil {
		return err
	}
	want := old.Sys().(*syscall.Stat_t)
	have := current.Sys().(*syscall.Stat_t)
	if want.Uid == have.Uid && want.Gid == have.Gid {
		return nil
	}
	return file.Chown(int(want.Uid), int(want.Gid))
}
