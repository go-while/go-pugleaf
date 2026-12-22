package main

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// TestTransferNoWorkersFailsRun: a batch that finds no check queue fails the run
// (issues.md #10); it used to be logged and the run reported success.
func TestTransferNoWorkersFailsRun(t *testing.T) {
	db := txIHaveOpenDB(t)
	group := "test.transfer.noworkers"
	txIHaveSeed(t, db, group, 1)
	QueuesMutex.Lock()
	before := CheckQueues
	CheckQueues = nil
	QueuesMutex.Unlock()
	t.Cleanup(func() {
		QueuesMutex.Lock()
		CheckQueues = before
		QueuesMutex.Unlock()
	})

	done := make(chan error, 1)
	go func() {
		var wg sync.WaitGroup
		wg.Add(1)
		done <- runTransfer(db, []*models.Newsgroup{{Name: group}}, 1, 1, false, nil, nil, false, &wg, nil, nil)
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "no workers") {
			t.Fatalf("runTransfer error = %v, want a 'no workers' error", err)
		}
	case <-time.After(txIHaveWait):
		t.Fatal("runTransfer did not finish")
	}
}

// TestTransferSkipsBodyMissing: overview-only rows are dropped and booked as skipped.
func TestTransferSkipsBodyMissing(t *testing.T) {
	full := &models.Article{MessageID: "<full@tx.invalid>", BodyText: "body"}
	over := &models.Article{MessageID: "<over@tx.invalid>", Lines: 1, BodyMissing: true}
	progress := &nntp.NewsgroupTransferProgress{}
	got := skipBodyMissing([]*models.Article{full, over, nil}, &nntp.CHTTJob{NGTProgress: progress})
	if len(got) != 2 || got[0] != full || got[1] != nil {
		t.Fatalf("kept %v, want the full article and the nil entry", got)
	}
	if progress.Skipped != 1 {
		t.Fatalf("skipped = %d, want 1", progress.Skipped)
	}
}
