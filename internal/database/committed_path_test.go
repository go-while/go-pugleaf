package database

import (
	"slices"
	"testing"
)

func TestCommittedPathObservesFirstGroupCopy(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	logs := &fuBatchLogs{}
	one := db.Batch.GetOrCreateTasksMapKey(w0Name("path.first"))
	two := db.Batch.GetOrCreateTasksMapKey(w0Name("path.second"))
	var paths []string
	db.SetCommittedPathHook(func(path, crosspostID string) {
		if crosspostID != "" {
			path += " " + crosspostID
		}
		paths = append(paths, path)
	})

	id := fhMsgID("path")
	article := fhArticle(id, []*string{one.Newsgroup, two.Newsgroup}, false)
	const path = "ours.invalid!peer.invalid!not-for-mail"
	adfBatchQueue(db.Batch, one, article)
	fuBatchRun(t, db, one, adfBatchWait, logs)
	if !slices.Equal(paths, []string{path}) {
		t.Fatalf("paths after first committed copy = %v, want [%s]", paths, path)
	}

	adfBatchQueue(db.Batch, two, article)
	fuBatchRun(t, db, two, adfBatchWait, logs)
	adfBatchQueue(db.Batch, one, fhArticle(id, []*string{one.Newsgroup}, false))
	fuBatchRun(t, db, one, adfBatchWait, logs)

	copy := fhArticle(fhMsgID("local-copy"), []*string{two.Newsgroup}, false)
	copy.PathFromLocalCopy = true
	adfBatchQueue(db.Batch, two, copy)
	fuBatchRun(t, db, two, adfBatchWait, logs)
	if !slices.Equal(paths, []string{path}) {
		t.Fatalf("paths after crosspost, duplicate, and local copy = %v, want [%s]", paths, path)
	}
	bulkID := fhMsgID("fetched-crosspost")
	for _, task := range []*BatchTasks{one, two} {
		fetched := fhArticle(bulkID, []*string{task.Newsgroup}, false)
		fetched.PathCrossposted = true
		adfBatchQueue(db.Batch, task, fetched)
		fuBatchRun(t, db, task, adfBatchWait, logs)
	}
	want := []string{path, path + " " + bulkID, path + " " + bulkID}
	if !slices.Equal(paths, want) {
		t.Fatalf("paths with distinct bulk copies = %v, want %v", paths, want)
	}
}
