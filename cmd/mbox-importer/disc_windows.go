package main

import (
	"errors"
	"os"
	"os/exec"
)

// setProcessGroup does nothing on Windows: there are no process groups to start the
// command in, killGroup kills the process alone.
func setProcessGroup(*exec.Cmd) {}

// killProcessGroup is not supported on Windows: killGroup falls back to Process.Kill.
func killProcessGroup(*exec.Cmd) error {
	return errors.ErrUnsupported
}

// trackPidAlive reports whether a process with this pid exists: on Windows os.FindProcess
// opens the process (OpenProcess) and fails when there is none. Like the signal-0 probe of
// the other systems it cannot tell a recycled pid apart.
func trackPidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = p.Release()
	return true
}
