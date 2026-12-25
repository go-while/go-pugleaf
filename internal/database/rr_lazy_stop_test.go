package database

import "testing"

// rr6Listed returns how many articles the thread list of group shows (roots and their replies).
// It reads the group database file, as a restarted program does.
func rr6Listed(t *testing.T, db *Database, group string) int {
	t.Helper()
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()
	page, err := db.GetThreadRootsPage(groupDB, ThreadSortActivity, true, 0, ThreadRootsMaxLimit)
	if err != nil {
		t.Fatalf("GetThreadRootsPage: %v", err)
	}
	listed := 0
	for _, entry := range page.Entries {
		listed += 1 + entry.Replies
	}
	return listed
}

// TestRRLazyThreadsQueuedAtStop: articles the batch writer stores after the shutdown has begun
// are in the thread list, also when they are a little more than one chunk.
func TestRRLazyThreadsQueuedAtStop(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunk  int
		queued bool // the stop comes while the articles are queued, not after they were written
	}{
		{"queued at the stop", LazyThreadDefaultChunk, true},
		{"queued at the stop, more than a chunk", 2, true},
		{"nothing queued at the stop", LazyThreadDefaultChunk, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := fuBatchIsolatedDB(t)
			db.dbconfig.LazyThreadChunk = tc.chunk
			group := w0Name("rr6.stop")
			task := db.Batch.GetOrCreateTasksMapKey(group)
			if tc.queued {
				close(db.StopChan)
			}
			root := thrIntakeMsgID("root")
			thrIntakeRun(t, db, task,
				thrIntakeArticle(root, 1, nil, task),
				thrIntakeArticle(thrIntakeMsgID("r1"), 2, []string{root}, task),
				thrIntakeArticle(thrIntakeMsgID("r2"), 3, []string{root}, task),
			)
			if !tc.queued {
				close(db.StopChan)
				thrIntakeRun(t, db, task)
			}
			if got := rr6Listed(t, db, group); got != 3 {
				t.Errorf("the thread list shows %d articles, want 3", got)
			}
		})
	}
}

// TestRRLazyDuplicateLast: when the last batch of a run holds only an article that is stored
// already, the articles of the batches before it still get into the thread list.
func TestRRLazyDuplicateLast(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	db.dbconfig.LazyThreadChunk = LazyThreadDefaultChunk
	db.Batch.maxDBbatch = 2
	group := w0Name("rr6.dup")
	task := db.Batch.GetOrCreateTasksMapKey(group)
	root := thrIntakeMsgID("root")
	thrIntakeRun(t, db, task,
		thrIntakeArticle(root, 1, nil, task),
		thrIntakeArticle(thrIntakeMsgID("r1"), 2, []string{root}, task),
		thrIntakeArticle(root, 1, nil, task),
	)
	if got := rr6Listed(t, db, group); got != 0 {
		t.Fatalf("%d articles listed after the first batch, want 0: the test needs a waiting backlog", got)
	}
	fuBatchRun(t, db, task, testWait, &fuBatchLogs{})
	if got := rr6Listed(t, db, group); got != 2 {
		t.Errorf("the thread list shows %d articles, want 2", got)
	}
}

// TestRRLazyStopsAfterOneChunk: with a large backlog a stop still ends the call after one chunk.
func TestRRLazyStopsAfterOneChunk(t *testing.T) {
	db, group := thrLazyUnthreaded(t, newThrLazyIDs()) // articles 1-10, none threaded
	close(db.StopChan)
	if threaded, _, err := db.ThreadPendingGroup(group, 4); threaded != 4 || err == nil {
		t.Errorf("threaded %d, err %v; want 4 and the shutdown error", threaded, err)
	}
}
