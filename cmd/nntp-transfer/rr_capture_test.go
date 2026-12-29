package main

import (
	"fmt"
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// TestRRDebugCaptureSeveralThreads: -debug-capture with -max-threads 1 and above. The thread of
// every group writes its message-ids into one map. Without the map's lock the race detector
// reports the writes, and two of them at the same instant end the process ("concurrent map
// writes"). Every batch of a group is captured, not only the first, and the dry run leaves no
// progress row, which would make a later transfer skip the group.
func TestRRDebugCaptureSeveralThreads(t *testing.T) {
	const articles, batch = 5, 2
	for _, threads := range []int{1, 8} {
		t.Run(fmt.Sprintf("threads-%d", threads), func(t *testing.T) {
			db := txIHaveOpenDB(t)
			progress, err := nntp.OpenTransferProgressDB(t.TempDir(), "fixture.invalid")
			if err != nil {
				t.Fatal(err)
			}
			defer progress.Close()
			ngs := make([]*models.Newsgroup, 32)
			want := make(map[string][]*string)
			for g := range ngs {
				name := fmt.Sprintf("rr.transfer.capture.t%d.g%02d", threads, g)
				want[name] = txIHaveSeed(t, db, name, articles)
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
			if err := runTransfer(db, ngs, batch, threads, true, nil, nil, true, &wg, nil, progress); err != nil {
				t.Fatalf("runTransfer: %v", err)
			}
			debugMutex.Lock()
			defer debugMutex.Unlock()
			for _, ng := range ngs {
				captured := make(map[string]int)
				for _, id := range debugArticles[ng.Name] {
					captured[*id]++
				}
				for _, id := range want[ng.Name] {
					if captured[*id] != 1 {
						t.Errorf("%s: %s captured %d times, want once", ng.Name, *id, captured[*id])
					}
				}
				if len(captured) != articles {
					t.Errorf("%s: %d message-ids captured, want %d", ng.Name, len(captured), articles)
				}
				if exists, err := progress.NewsgroupExists(ng.Name, nil, nil); exists || err != nil {
					t.Errorf("%s: progress row present = %t, err = %v, want none", ng.Name, exists, err)
				}
			}
		})
	}
}
