//go:build !unix

package main

import "os"

// Unix owner and group IDs are unavailable on this platform.
func preserveActiveOwner(*os.File, os.FileInfo) error { return nil }
