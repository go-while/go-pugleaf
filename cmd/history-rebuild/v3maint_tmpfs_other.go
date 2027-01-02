//go:build !linux

package main

// v3IsTmpfs reports whether path is on a tmpfs; outside Linux it is not detected
func v3IsTmpfs(path string) (bool, error) { return false, nil }
