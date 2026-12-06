package main

// Per-provider progress lock. The fetcher serves a provider's progress from memory while its
// pass runs (database.ProgressDB.EnableProviderCache): another process writing the same
// provider's progress meanwhile (a second fetcher, -reset-progress) would be overwritten by the
// stale map or overwrite it. Every fetch pass and every -reset-progress run therefore holds an
// exclusive, non-blocking advisory lock (flock) on a file per provider for as long as it uses
// that provider's progress; a run that finds it held refuses that provider. The kernel drops
// the lock when the process ends, so a crash never leaves a provider locked out.
//
// Every code path that writes a provider's progress (today: the fetch passes and -reset-progress)
// must hold this lock. Platforms without flock have no lock (providerlock_other.go).

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// lockReadOnlyLogged remembers the lock files already logged as opened read-only.
var lockReadOnlyLogged sync.Map

// errProviderBusy is returned by lockProvider when another process (or another open of the
// lock file) holds the provider's lock.
var errProviderBusy = errors.New("held by another fetcher or -reset-progress run")

// providerLockPath returns the lock file of provider below dataDir: in the progress database
// directory (<data>/progress.db/), named from a safe form of the provider name (letters,
// digits, '.', '-' and '_' kept, everything else '_') plus a short hash of the full name, so
// two names never share a file and no name can leave the directory.
func providerLockPath(dataDir, provider string) string {
	var b strings.Builder
	for _, r := range provider {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r == '.' && b.Len() > 0: // never a leading dot ("..", hidden files)
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 64 {
			break
		}
	}
	sum := sha256.Sum256([]byte(provider))
	name := fmt.Sprintf("fetch-provider-%s-%s.lock", b.String(), hex.EncodeToString(sum[:4]))
	return filepath.Join(dataDir, "progress.db", name)
}

// lockProvider takes the progress lock of provider below dataDir without waiting. It returns
// the release function, errProviderBusy (wrapped, with the lock path) when the lock is held,
// or another error when the lock file cannot be used.
func lockProvider(dataDir, provider string) (func(), error) {
	path := providerLockPath(dataDir, provider)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("provider lock %s: %w", path, err)
	}
	writable := true
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if errors.Is(err, fs.ErrPermission) {
		// the file was made by another user (a run as root): flock works on a read-only
		// descriptor too, only the informational pid line is left out
		f, err = os.Open(path)
		writable = false
		if err == nil {
			if _, seen := lockReadOnlyLogged.LoadOrStore(path, true); !seen {
				log.Printf("[FETCHER]: provider lock %s is not writable for this user: locked read-only (no pid line)", path)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("provider lock %s: %w", path, err)
	}
	held, err := flockExclusive(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("provider lock %s: %w", path, err)
	}
	if !held {
		_ = f.Close()
		return nil, fmt.Errorf("provider '%s' (lock %s): %w", provider, path, errProviderBusy)
	}
	// who holds it, for an admin who finds the file (informational only, best effort)
	if writable {
		if err := f.Truncate(0); err == nil {
			_, _ = fmt.Fprintf(f, "pid %d provider %q\n", os.Getpid(), provider)
		}
	}
	return func() {
		funlock(f)
		_ = f.Close()
	}, nil
}
