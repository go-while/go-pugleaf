//go:build !(linux || darwin || freebsd)

package main

// v3NoFileLimit is the soft RLIMIT_NOFILE of this process (0 = unknown)
func v3NoFileLimit() uint64 { return 0 }

// v3OpenFDs counts the open descriptors of this process (-1 = unknown)
func v3OpenFDs() int { return -1 }

func v4RecordSize(path string) int64 { return 0 }
