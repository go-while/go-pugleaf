package main

import (
	"fmt"
	"sync"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// runThreadPending is -thread-pending: it threads, group by group (maxPar at once), the
// articles that are in no thread yet (database.ThreadPendingGroup), the bulk step after a
// -no-threading fetch or import. It keeps existing threads and can be stopped and run again at
// any time: every chunk commits on its own. Exit code 1 when a group failed.
func runThreadPending(db *database.Database, newsgroups []*models.Newsgroup, chunk, maxPar int) int {
	if maxPar < 1 {
		maxPar = 1
	}
	start := time.Now()
	fmt.Printf("🧵 Threading unthreaded articles (%d newsgroups, %d per transaction)...\n", len(newsgroups), chunk)
	var mux sync.Mutex
	var total int64
	var failed, missing int
	par := make(chan struct{}, maxPar)
	var wg sync.WaitGroup
	for i, ng := range newsgroups {
		par <- struct{}{}
		wg.Add(1)
		go func(i int, name string) {
			defer func() {
				<-par
				wg.Done()
			}()
			groupStart := time.Now()
			threaded, noDB, err := db.ThreadPendingGroup(name, chunk)
			mux.Lock()
			defer mux.Unlock()
			total += threaded
			switch {
			case err != nil:
				failed++
				fmt.Printf("❌ [%d/%d] %s: %d articles threaded, then: %v\n", i+1, len(newsgroups), name, threaded, err)
			case noDB:
				missing++
			case threaded > 0:
				fmt.Printf("🧵 [%d/%d] %s: %d articles threaded (%v)\n", i+1, len(newsgroups), name, threaded, time.Since(groupStart).Round(time.Millisecond))
			}
		}(i, ng.Name)
	}
	wg.Wait()
	fmt.Printf("\n🧵 -thread-pending done: %d articles threaded in %d newsgroups (%d without a database, %d failed), took %v\n",
		total, len(newsgroups), missing, failed, time.Since(start).Round(time.Millisecond))
	if failed > 0 {
		return 1
	}
	return 0
}
