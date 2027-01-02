package main

// -v3-migrate: find other processes that hold history, group DB or main DB files (Linux /proc).

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// v3HolderTarget is a directory (everything below it) or a file path prefix (the file and its
// -wal/-shm)
type v3HolderTarget struct {
	path string
	dir  bool
}

// v3HolderTargets: the history directory, the group DB directory and the main DB
func v3HolderTargets(dataDir, historyDir string) ([]v3HolderTarget, error) {
	var out []v3HolderTarget
	add := func(p string, dir bool) error {
		rp, err := filepath.EvalSymlinks(p)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if rp, err = filepath.Abs(rp); err != nil {
			return err
		}
		out = append(out, v3HolderTarget{path: rp, dir: dir})
		return nil
	}
	if err := add(historyDir, true); err != nil {
		return nil, err
	}
	if dataDir != "" {
		if err := add(filepath.Join(dataDir, "db"), true); err != nil {
			return nil, err
		}
		if err := add(filepath.Join(dataDir, "cfg", "pugleaf.sq3"), false); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func v3MatchTarget(path string, targets []v3HolderTarget) bool {
	for _, t := range targets {
		switch {
		case path == t.path:
			return true
		case t.dir && strings.HasPrefix(path, t.path+string(filepath.Separator)):
			return true
		case !t.dir && strings.HasPrefix(path, t.path):
			return true
		}
	}
	return false
}

// v3FindHolders lists other processes with an open file below the targets; unreadable counts the
// processes whose open files this user cannot see
func v3FindHolders(targets []v3HolderTarget) (holders []string, unreadable int, err error) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		return nil, 0, errV3NoProc
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, 0, err
	}
	self := os.Getpid()
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		fdDir := filepath.Join("/proc", e.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				unreadable++
			}
			continue // or the process ended
		}
		var hits []string
		for _, fd := range fds {
			t, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			t = strings.TrimSuffix(t, " (deleted)")
			if v3MatchTarget(t, targets) {
				hits = append(hits, t)
			}
		}
		if len(hits) == 0 {
			continue
		}
		comm, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		more := ""
		if len(hits) > 3 {
			more = fmt.Sprintf(" (+%d more)", len(hits)-3)
			hits = hits[:3]
		}
		holders = append(holders, fmt.Sprintf("pid %d (%s): %s%s", pid, strings.TrimSpace(string(comm)), strings.Join(hits, ", "), more))
	}
	return holders, unreadable, nil
}
