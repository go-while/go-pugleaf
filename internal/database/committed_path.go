package database

// SetCommittedPathHook installs or clears a local observer for an article's
// first committed group copy. The callback receives the path and, for a
// fetched crosspost, its Message-ID. It must return promptly.
func (db *Database) SetCommittedPathHook(observe func(path, crosspostID string)) {
	if observe == nil {
		db.committedPathHook.Store(nil)
		return
	}
	db.committedPathHook.Store(&observe)
}
