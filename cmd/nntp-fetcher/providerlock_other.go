//go:build !unix

package main

import "os"

// flockExclusive: platforms without flock have no provider lock; the lock is always granted,
// and running one fetcher (or -reset-progress) per provider at a time is up to the admin.
func flockExclusive(f *os.File) (bool, error) { return true, nil }

// funlock is a no-op without flock.
func funlock(f *os.File) {}
