package database

import (
	"errors"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

// db_batch_inputbarrier_test.go covers InputBarrier (db_batch_commit.go): the commit barrier
// of one mbox-importer input. With -parallel two inputs can feed the same group; the group
// count of WaitCommitted can then be satisfied by the other input's later article while this
// input's article is still on its way to the batch writer (issues.md, Codex review 2026-11-23).

// ibCapture does what processorInput.handle and ProcessArticle do for a captured article:
// Track, NoteCapturedArticle (ProcessArticle, synchronously) and Untrack after the call.
func ibCapture(sq *SQ3batch, in *InputBarrier, task *BatchTasks, a *models.Article) {
	in.Track(a, *task.Newsgroup)
	sq.NoteCapturedArticle(a, []*string{task.Newsgroup})
	in.Untrack(a, *task.Newsgroup)
}

// ibPending returns the captured tracked articles of in that are not settled yet.
func ibPending(sq *SQ3batch, in *InputBarrier) int {
	sq.commitMu.Lock()
	defer sq.commitMu.Unlock()
	n := 0
	for _, p := range in.pending {
		n += p
	}
	return n
}

// ibReleased reports whether group tracks no article and has released its tracked map (the
// counters are never expired, so an empty map would stay for good).
func ibReleased(sq *SQ3batch, group string) bool {
	sq.commitMu.Lock()
	defer sq.commitMu.Unlock()
	return sq.countersLocked(group).tracked == nil
}

// TestInputBarrierOwnArticles: input A's article is captured but has not reached the batch
// writer when A starts waiting; input B's later article of the same group commits first. A
// must keep waiting until its own article is committed.
func TestInputBarrierOwnArticles(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	sq := db.Batch
	name := w0Name("inputbarrier.own")
	task := sq.GetOrCreateTasksMapKey(name)
	inA, inB := sq.NewInputBarrier(), sq.NewInputBarrier()
	artA, artB := adfBatchArticle(task, adfBatchMsgID()), adfBatchArticle(task, adfBatchMsgID())

	ibCapture(sq, inA, task, artA) // its capture goroutine has not run yet
	doneA := make(chan error, 1)
	go func() { doneA <- inA.Wait(testWait) }()

	ibCapture(sq, inB, task, artB)
	adfBatchQueue(sq, task, artB)
	fuBatchRun(t, db, task, adfBatchWait, &fuBatchLogs{})
	if err := inB.Wait(testWait); err != nil {
		t.Fatalf("input B after its batch: %v, want nil", err)
	}
	if n := ibPending(sq, inA); n != 1 {
		t.Fatalf("input A has %d pending articles after B's batch, want 1", n)
	}
	select {
	case err := <-doneA:
		t.Fatalf("input A returned %v while its article was not committed", err)
	default:
	}

	adfBatchQueue(sq, task, artA)
	fuBatchRun(t, db, task, adfBatchWait, &fuBatchLogs{})
	if err := <-doneA; err != nil { // inA.Wait has its own hang guard (testWait)
		t.Fatalf("input A after its batch: %v, want nil", err)
	}
	if got := len(adfBatchNums(t, db, name)); got != 2 {
		t.Errorf("%d articles stored, want 2", got)
	}
	if !ibReleased(sq, name) {
		t.Errorf("tracked map of '%s' not released after the last settle", name)
	}
}

// TestInputBarrierUntrackAndDrop: an article ProcessArticle did not capture is forgotten by
// Untrack and never waited for; a dropped article fails only the input it belongs to.
func TestInputBarrierUntrackAndDrop(t *testing.T) {
	logs := fuBatchCaptureLog(t)
	db := fuBatchIsolatedDB(t)
	sq := db.Batch
	name := w0Name("inputbarrier.drop")
	task := sq.GetOrCreateTasksMapKey(name)
	inA, inB := sq.NewInputBarrier(), sq.NewInputBarrier()

	// A: ProcessArticle returned without a capture (e.g. already stored)
	artA := adfBatchArticle(task, adfBatchMsgID())
	inA.Track(artA, name)
	inA.Untrack(artA, name)
	if !ibReleased(sq, name) {
		t.Fatalf("tracked map of '%s' not released after Untrack of an uncaptured article", name)
	}

	// B: captured, then its batch is dropped (group databases shut down)
	artB := adfBatchArticle(task, adfBatchMsgID())
	ibCapture(sq, inB, task, artB)
	if err := db.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	adfBatchQueue(sq, task, artB)
	fuBatchRun(t, db, task, adfBatchWait, logs)

	if err := inB.Wait(testWait); !errors.Is(err, ErrBatchDropped) {
		t.Fatalf("input B after its dropped batch: %v, want ErrBatchDropped. Last log lines:\n%s", err, logs.tail(12))
	}
	if err := inA.Wait(testWait); err != nil {
		t.Errorf("input A with nothing captured: %v, want nil (B's drop is not A's)", err)
	}
	if !ibReleased(sq, name) {
		t.Errorf("tracked map of '%s' not released after the last settle", name)
	}
}
