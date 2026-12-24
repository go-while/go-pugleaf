package main

import "testing"

// TestRecoverRebuildThreadsCountsFailures: -rebuild-threads counts a group whose rebuild
// failed, so main exits 1 instead of 0.
func TestRecoverRebuildThreadsCountsFailures(t *testing.T) {
	db := adfOptOpenDB(t)
	groups := exitGroups(t, db)
	if failed := rebuildThreadsOf(db, groups, 1, false); failed != 1 {
		t.Fatalf("rebuildThreadsOf counted %d failed groups, want 1", failed)
	}
}
