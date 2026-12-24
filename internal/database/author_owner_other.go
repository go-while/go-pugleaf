//go:build !unix

package database

import "os"

// chownLike: no Unix owners here.
func chownLike(path string, fi os.FileInfo) error { return nil }
