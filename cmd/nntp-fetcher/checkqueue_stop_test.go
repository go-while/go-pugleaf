package main

// A provider pass must end after a DB stop alone (db.StopChan closed, common.ShutdownChan open):
// the Check feeder must not stay blocked on its send (runPass waits for it, feedDone), the check
// workers drain Check until the feeder closes it, and nothing checked after the stop reaches the
// provider. Hang guards only (routeE2EWait, PUGLEAF_TEST_DEADLINE): no step asserts a duration.
//
// A runPass with both stops at once is not tested: common.ShutdownChan is process-global and
// closes only once (common.ForceShutdown), so closing it would stop every later test of this
// binary. The feeder, which takes both channels as parameters, is tested with both.

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/processor"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestFetchFeedCheckQueueStopWhileSending: the consumer takes `take` groups and stops reading,
// then the stop closes (in the lookup of the next group, so the feeder is on its way to a send
// nobody takes). The feeder returns with the groups it queued, for the DB stop alone, the
// shutdown alone and both at once.
func TestFetchFeedCheckQueueStopWhileSending(t *testing.T) {
	for _, tc := range []struct {
		name               string
		closeDB, closeShut bool
		take, total        int
	}{
		{"dbstop-none-taken", true, false, 0, 3},
		{"dbstop-one-taken", true, false, 1, 3},
		{"shutdown-one-taken", false, true, 1, 3},
		{"both-none-taken", true, true, 0, 3},
		{"both-one-taken", true, true, 1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var groups []*models.Newsgroup
			for i := 0; i < tc.total; i++ {
				groups = append(groups, &models.Newsgroup{Name: fmt.Sprintf("feed.stop.%d", i)})
			}
			dbStop, shutdown := make(chan struct{}), make(chan struct{})
			var lookups int
			lookup := func(name string) (*models.Newsgroup, error) {
				lookups++
				if lookups == tc.take+1 { // the consumer has stopped reading
					if tc.closeDB {
						close(dbStop)
					}
					if tc.closeShut {
						close(shutdown)
					}
				}
				return &models.Newsgroup{Name: name, Active: true}, nil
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

// stopTestEnv is a scratch main database and progress DB for one pass whose DB stop the test
// closes (stopDB). The pass's goroutines never call t.*: a hook reports through atomics that the
// test goroutine checks, so a pass that outlives its test can not fail or panic it late.
type stopTestEnv struct {
	db         *database.Database
	progressDB *database.ProgressDB
	stopOnce   sync.Once
	passEnded  atomic.Bool // set by the pass wait of startPass once runPass returned
}

// afterPass registers restore (a package variable the pass reads) to run after the pass wait of
// startPass (register it before startPass: LIFO), only when the pass ended; a pass still
// running keeps the variable as it is, and the test has already failed.
func (e *stopTestEnv) afterPass(t *testing.T, what string, restore func()) {
	t.Helper()
	t.Cleanup(func() {
		if !e.passEnded.Load() {
			t.Logf("%s left set: runPass did not end", what)
			return
		}
		restore()
	})
}

// stopDB closes the database's StopChan once: the DB stop of a pass.
func (e *stopTestEnv) stopDB() { e.stopOnce.Do(func() { close(e.db.StopChan) }) }

// openStopTestDB opens a scratch main database with the active groups names and a scratch
// progress DB, and returns them with the groups as runPass takes them. Its cleanups run after
// the pass wait of startPass (LIFO): the DB stop, the bounded wait for the database's
// background tasks and db.Shutdown (so a failed test does not leave database.INIT set for later
// tests), then progressDB.Close.
func openStopTestDB(t *testing.T, names []string) (*stopTestEnv, []*models.Newsgroup) {
	t.Helper()
	if euid := os.Geteuid(); euid >= 0 && euid < 1000 {
		t.Skipf("skipping: OpenDatabase refuses euid %d (< 1000)", euid)
	}
	dir := t.TempDir()
	progressDB, err := database.NewProgressDB(filepath.Join(dir, "progress.db"))
	if err != nil {
		t.Fatalf("NewProgressDB: %v", err)
	}
	t.Cleanup(func() {
		if err := progressDB.Close(); err != nil {
			t.Errorf("progressDB.Close: %v", err)
		}
	})
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dir
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	e := &stopTestEnv{db: db, progressDB: progressDB}
	t.Cleanup(func() {
		e.stopDB()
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
	})
	var groups []*models.Newsgroup
	for _, name := range names {
		if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: true, Status: "y", LowWater: 1}); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", name, err)
		}
		groups = append(groups, &models.Newsgroup{Name: name})
	}
	return e, groups
}

// startPass runs runPass in a goroutine and returns its result channel. Its cleanup runs before
// the database cleanups of openStopTestDB: a bounded wait for runPass to return (passEnded). A
// pass can not be stopped from here (its only other stop, common.ShutdownChan, is
// process-global and closes once), so if runPass truly hangs, the test has already failed: its
// blocked goroutines stay, the test hooks are reset (atomically) and the databases are closed
// under them; the variables registered with afterPass keep their test values.
func (e *stopTestEnv) startPass(t *testing.T, proc *processor.Processor, pool *nntp.Pool, bq *processor.BatchQueue, groups []*models.Newsgroup, o passOptions) <-chan passStats {
	t.Helper()
	done := make(chan passStats, 1)
	passDone := make(chan struct{})
	go func() {
		defer close(passDone)
		done <- runPass(proc, pool, bq, groups, o)
	}()
	t.Cleanup(func() {
		select {
		case <-passDone:
			e.passEnded.Store(true)
		case <-time.After(routeE2EWait):
			t.Errorf("hang guard (%v): runPass still running at cleanup, the databases are closed under it", routeE2EWait)
		}
	})
	return done
}

// hookGuard bounds a wait inside a test hook. It is half the pass's hang guard, so a hook guard
// usually fires before waitPass gives up, and a guard that has fired is named in that failure.
// It is no guarantee: a hook entered more than half a guard late fires after waitPass, which
// then only reports that runPass did not return.
var hookGuard = routeE2EWait / 2

// waitPass returns the result of startPass, or fails the test at the hang guard; cause (may be
// nil) names a hook guard that fired, so the failure says why the pass did not return.
func waitPass(t *testing.T, done <-chan passStats, cause func() string) passStats {
	t.Helper()
	select {
	case st := <-done:
		return st
	case <-time.After(routeE2EWait):
		why := ""
		if cause != nil {
			if c := cause(); c != "" {
				why = ": " + c
			}
		}
		t.Fatalf("hang guard (%v): runPass does not return after the DB stop%s", routeE2EWait, why)
		return passStats{}
	}
}

// TestFetchRunPassEndsOnDBStop: the DB stop closes while the check worker holds its first group
// and the feeder has filled Check behind it (the feeder then waits on its next send). The check
// worker checks nothing after the stop (no GROUP reaches the provider) and drains Check: it
// takes every group the feeder queued, the feeder stops and closes Check, and the pass ends.
// The check worker leaving Check undrained after the stop (a return) fails the drain count; the
// old condition (return only when Check is empty) fails the GROUP count.
func TestFetchRunPassEndsOnDBStop(t *testing.T) {
	srv, err := fakeserver.Start(fakeserver.Options{Addr: "127.0.0.1:0", Store: fakeserver.NewStore(), Deadline: routeE2EWait})
	if err != nil {
		t.Fatalf("fake provider: %v", err)
	}
	t.Cleanup(srv.Close)
	var names []string
	for i := 0; i < 4; i++ {
		names = append(names, fmt.Sprintf("stop.test.%02d", i))
	}
	e, groups := openStopTestDB(t, names)
	// one connection: one check worker, one article worker; nothing may dial it after the stop
	pool := nntp.NewPool(&nntp.BackendConfig{
		Host:           srv.Host(),
		Port:           srv.Port(),
		MaxConns:       1,
		ConnectTimeout: 30 * time.Second,
		Provider:       &config.Provider{Name: "stop-test", Host: srv.Host(), Port: srv.Port()},
	})
	t.Cleanup(func() { _ = pool.ClosePool() })
	bq := processor.NewBatchQueue()

	var took atomic.Int64
	var fillGuard atomic.Bool // the feeder never filled Check (reported by the test goroutine)
	hook := func(string) {
		if took.Add(1) != 1 {
			return
		}
		// the feeder files the next group in Check (capacity 1) while this worker holds the
		// first; a guard bounds the wait, it asserts no duration
		guard := time.Now().Add(hookGuard)
		for len(bq.Check) == 0 {
			if time.Now().After(guard) {
				fillGuard.Store(true)
				break
			}
			time.Sleep(time.Millisecond)
		}
		e.stopDB()
	}
	testHookCheckTook.Store(&hook)
	t.Cleanup(func() { testHookCheckTook.Store(nil) }) // after the pass wait (LIFO)

	done := e.startPass(t, nil, pool, bq, groups, passOptions{
		db:               e.db,
		progressDB:       e.progressDB,
		fetchActiveOnly:  true,
		downloadMaxPar:   1,
		articlesPerGroup: 1000,
	})
	fillMsg := fmt.Sprintf("hook guard (%v): the feeder never filled Check", hookGuard)
	st := waitPass(t, done, func() string {
		if fillGuard.Load() {
			return fillMsg
		}
		return ""
	})
	if fillGuard.Load() {
		t.Fatal(fillMsg)
	}
	if n := took.Load(); st.queued < 2 || uint64(n) != st.queued {
		t.Fatalf("the check workers took %d of the %d queued groups: Check not drained after the DB stop", n, st.queued)
	}
	if got := srv.Count("GROUP"); got != 0 || st.groupNotFound != 0 {
		t.Fatalf("a group checked after the DB stop reached the provider: %d GROUP, %d answered 411", got, st.groupNotFound)
	}
	if st.todo != 0 || st.downloaded != 0 {
		t.Errorf("pass after the DB stop: todo %d downloaded %d, want none", st.todo, st.downloaded)
	}
}
