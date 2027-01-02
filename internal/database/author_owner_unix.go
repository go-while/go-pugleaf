//go:build unix

package database

import (
	"os"
	"syscall"
)

// chownLike gives path the owner and group of the file fi describes, when this process runs as
// root (only root may change them; another user's conversion keeps its own files).
func chownLike(path string, fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || os.Geteuid() != 0 {
		return nil
	}
	return os.Chown(path, int(st.Uid), int(st.Gid))
}
