//go:build !(linux || darwin || freebsd)

package main

// v3NoFileLimit is the soft RLIMIT_NOFILE of this process (0 = unknown)
func v3NoFileLimit() uint64 { return 0 }
