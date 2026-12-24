//go:build !unix

package history

// Platforms without flock: the v3 classification runs without the init lock, so two processes
// must not start together on a fresh history directory there.

// lockV3Init grants the lock at once (no advisory lock available)
func lockV3Init(path string) (unlock func(), err error) {
	return func() {}, nil
}

// lockV3InitNoWait grants the lock at once (no advisory lock available)
func lockV3InitNoWait(path string, exclusive bool) (unlock func(), err error) {
	return func() {}, nil
}

// syncDir is a no-op where directories can not be fsynced
func syncDir(dir string) error {
	return nil
}
