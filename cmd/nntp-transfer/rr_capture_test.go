package main

import (
	"fmt"
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

// TestRRDebugCaptureSeveralThreads: -debug-capture with -max-threads above 1. The thread of
// every group writes its message-ids into one map. Without the map's lock the race detector
// reports the writes, and two of them at the same instant end the process ("concurrent map
// writes").
func TestRRDebugCaptureSeveralThreads(t *testing.T) {
	db := txIHaveOpenDB(t)
	ngs := make([]*models.Newsgroup, 32)
	for g := range ngs {
		name := fmt.Sprintf("rr.transfer.capture.g%02d", g)
		txIHaveSeed(t, db, name, 1)
		ngs[g] = &models.Newsgroup{Name: name}
	}
	t.Cleanup(func() {
		debugMutex.Lock()
		for _, ng := range ngs {
			delete(debugArticles, ng.Name)
		}
		debugMutex.Unlock()
	})
	var wg sync.WaitGroup
	wg.Add(1) // runTransfer gives it back
	if err := runTransfer(db, ngs, 100, 8, true, nil, nil, true, &wg, nil, nil); err != nil {
		t.Fatalf("runTransfer: %v", err)
	}
	debugMutex.Lock()
	captured := 0
	for _, ng := range ngs {
		captured += len(debugArticles[ng.Name])
	}
	debugMutex.Unlock()
	if captured != len(ngs) {
		t.Fatalf("captured %d message-ids, want one of each of the %d groups", captured, len(ngs))
	}
}
