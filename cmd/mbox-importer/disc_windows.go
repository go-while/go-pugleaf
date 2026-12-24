package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// setProcessGroup does nothing on Windows: there are no process groups to start the
// command in, killGroup kills the process alone.
func setProcessGroup(*exec.Cmd) {}

// killProcessGroup is not supported on Windows: killGroup falls back to Process.Kill.
func killProcessGroup(*exec.Cmd) error {
	return errors.ErrUnsupported
}

// trackPidAlive reports whether a process with this pid exists: on Windows os.FindProcess
// opens the process (OpenProcess), which fails with ERROR_INVALID_PARAMETER (87) when there
// is none. Any other error (access denied: another account's importer) counts as alive, so a
// live run keeps its claim. Like the signal-0 probe of the other systems it cannot tell a
// recycled pid apart.
func trackPidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return !errors.Is(err, syscall.Errno(87))
	}
	_ = p.Release()
	return true
}
