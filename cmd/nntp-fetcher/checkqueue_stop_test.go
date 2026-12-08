package main

// The Check feeder of a pass must not stay blocked on its send once the pass is stopped: runPass
// waits for it (feedDone), and its consumers, the check workers, only drain Check after a
// shutdown or a DB stop. A DB stop alone (db.StopChan closed, common.ShutdownChan open) used to
// leave the feeder on a send nobody took. Hang guards only (routeE2EWait, PUGLEAF_TEST_DEADLINE):
// no step asserts a duration.

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/processor"
)

// TestFetchFeedCheckQueueStopWhileSending: the consumer takes `take` groups and stops reading,
// then the stop closes (in the lookup of the next group, so the feeder is on its way to a send
// nobody takes). The feeder returns with the groups it queued, for the DB stop alone and for
// the shutdown alone.
func TestFetchFeedCheckQueueStopWhileSending(t *testing.T) {
	for _, tc := range []struct {
		name  string
		db    bool // close the DB stop (else the shutdown)
		take  int
		total int
	}{
		{"dbstop-none-taken", true, 0, 3},
		{"dbstop-one-taken", true, 1, 3},
		{"shutdown-one-taken", false, 1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var groups []*models.Newsgroup
			for i := 0; i < tc.total; i++ {
				groups = append(groups, &models.Newsgroup{Name: fmt.Sprintf("feed.stop.%d", i)})
			}
			stop := make(chan struct{})
			var once sync.Once
			var lookups int
			lookup := func(name string) (*models.Newsgroup, error) {
				lookups++
				if lookups == tc.take+1 {
					once.Do(func() { close(stop) }) // the consumer has stopped reading
				}
				return &models.Newsgroup{Name: name, Active: true}, nil
			}
			var shutdown, dbStop <-chan struct{}
			if tc.db {
				dbStop = stop
			} else {
				shutdown = stop
			}
			out := make(chan *string) // unbuffered: a send completes only when the consumer takes it
			done := make(chan feedStats, 1)
			go func() {
				done <- feedCheckQueue(groups, "", true, lookup, out, shutdown, dbStop, nil)
			}()
			for i := 0; i < tc.take; i++ {
				select {
				case n := <-out:
					if *n != groups[i].Name {
						t.Fatalf("took %q, want %q", *n, groups[i].Name)
					}
				case <-time.After(routeE2EWait):
					t.Fatalf("hang guard (%v): group %d never sent", routeE2EWait, i)
				}
			}
			var st feedStats
			select {
			case st = <-done:
			case <-time.After(routeE2EWait):
				t.Fatalf("hang guard (%v): the feeder stays blocked on its send after the stop", routeE2EWait)
			}
			if st.queued != uint64(tc.take) || lookups != tc.take+1 {
				t.Fatalf("queued %d after %d lookups, want %d after %d", st.queued, lookups, tc.take, tc.take+1)
			}
		})
	}
}

// TestFetchRunPassEndsOnDBStop: a pass whose database is stopped (db.StopChan closed,
// common.ShutdownChan open) ends: the feeder stops, the check workers drain and close TodoQ,
// the download and article workers end, runPass returns. The pool is closed and never dialled:
// no check may reach the provider after the DB stop, and proc is nil because no range may start.
func TestFetchRunPassEndsOnDBStop(t *testing.T) {
	dir := t.TempDir()
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dir
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	var groups []*models.Newsgroup
	for i := 0; i < 64; i++ { // more groups than Check holds plus check workers
		name := fmt.Sprintf("stop.test.%02d", i)
		if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: true, Status: "y", LowWater: 1}); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", name, err)
		}
		groups = append(groups, &models.Newsgroup{Name: name})
	}
	progressDB, err := database.NewProgressDB(filepath.Join(dir, "progress.db"))
	if err != nil {
		t.Fatalf("NewProgressDB: %v", err)
	}
	defer func() {
		if err := progressDB.Close(); err != nil {
			t.Errorf("progressDB.Close: %v", err)
		}
	}()
	pool := nntp.NewPool(&nntp.BackendConfig{Host: "127.0.0.1", Port: 1, MaxConns: 1, Provider: &config.Provider{Name: "stop-test"}})
	if err := pool.ClosePool(); err != nil {
		t.Fatalf("ClosePool: %v", err)
	}

	close(db.StopChan) // the DB stop alone: common.ShutdownChan stays open
	done := make(chan passStats, 1)
	go func() {
		done <- runPass(nil, pool, processor.NewBatchQueue(), groups, passOptions{
			db:               db,
			progressDB:       progressDB,
			fetchActiveOnly:  true,
			downloadMaxPar:   1,
			articlesPerGroup: 1000,
		})
	}()
	var st passStats
	select {
	case st = <-done:
	case <-time.After(routeE2EWait):
		t.Fatalf("hang guard (%v): runPass does not return after the DB stop", routeE2EWait)
	}
	if st.todo != 0 || st.downloaded != 0 {
		t.Errorf("pass after the DB stop: todo %d downloaded %d, want none", st.todo, st.downloaded)
	}

	wgDone := make(chan struct{})
	go func() {
		db.WG.Wait()
		close(wgDone)
	}()
	select {
	case <-wgDone:
	case <-time.After(routeE2EWait):
		t.Errorf("hang guard (%v): database background tasks did not stop", routeE2EWait)
	}
	if err := db.Shutdown(); err != nil {
		t.Errorf("db.Shutdown: %v", err)
	}
}
