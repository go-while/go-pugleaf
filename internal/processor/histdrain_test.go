package processor

// issues.md #6: Processor.Close must not close the history index while a capture that
// ProcessArticle registered (NoteCaptured) has not reached the batch writer yet: the article
// would be committed later and its history add dropped by the closed index. The capture is held
// in its goroutine (testBeforeCapture) until Close has checked the batch system once
// (testBatchPoll), then released; after a reopen the article and its Message-ID lookup must
// both be there. Hooks and channels only; testWait is a hang guard, never an assertion.

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// histDrainOpen opens the database in dir (a new one, or the one a previous call left).
func histDrainOpen(t *testing.T, dir string) *database.Database {
	t.Helper()
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dir
	cfg.BackupDir = filepath.Join(dir, "backups")
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	return db
}

// histDrainShutdown stops the database in the order of cmd/rslight-importer's shutdown.
func histDrainShutdown(t *testing.T, db *database.Database) {
	t.Helper()
	close(db.StopChan)
	db.WG.Wait()
	if err := db.Shutdown(); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
}

// histDrainRecv fails unless ch delivers within testWait (hang guard).
func histDrainRecv[T any](t *testing.T, ch chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testWait):
		t.Fatalf("%s: nothing within %v", what, testWait)
		var zero T
		return zero
	}
}

func TestHistDrainCloseWaitsForHeldCapture(t *testing.T) {
	if runtime.GOOS != "windows" {
		if euid := os.Geteuid(); euid >= 0 && euid < 1000 {
			t.Skipf("skipping: OpenDatabase refuses euid %d (< 1000)", euid)
		}
	}
	oldHist := history.ENABLE_HISTORY
	history.ENABLE_HISTORY = true
	t.Cleanup(func() { history.ENABLE_HISTORY = oldHist })

	dir := t.TempDir()
	db := histDrainOpen(t, dir)
	group := fmt.Sprintf("histdrain.close.t%d", time.Now().UnixNano())
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: group, Description: "histdrain test", Active: true, Status: "y", LowWater: 1}); err != nil {
		t.Fatalf("InsertNewsgroup %s: %v", group, err)
	}
	hist, err := history.NewHistory(HistoryConfigFor(dir, 7, db), db.WG)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	// the wiring of NewProcessorE, without its hostname checks
	proc := &Processor{DB: db, History: hist, MsgIdCache: history.NewMsgIdItemCache(), ThreadCounter: NewCounter(), LegacyCounter: NewCounter()}
	db.Batch.SetProcessor(proc)
	hist.SetDatabaseWorkChecker(db.Batch)

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCapture := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseCapture) // never leave the capture goroutine parked
	hold := func() { close(entered); <-release }
	testBeforeCapture.Store(&hold)
	t.Cleanup(func() { testBeforeCapture.Store(nil) })
	polls := make(chan bool, 1)
	poll := func(idle bool) {
		select {
		case polls <- idle: // the first result only
		default:
		}
	}
	testBatchPoll.Store(&poll)
	t.Cleanup(func() { testBatchPoll.Store(nil) })

	msgid := fmt.Sprintf("<histdrain-%d@test.invalid>", time.Now().UnixNano())
	art, err := nntp.ParseLegacyArticleLines(msgid, flNntpdbArticleLines(group, msgid, 1), true)
	if err != nil {
		t.Fatalf("ParseLegacyArticleLines: %v", err)
	}
	if resp, err := proc.ProcessArticle(art, group, true); err != nil || resp != history.CasePass {
		t.Fatalf("ProcessArticle = %d, %v; want CasePass", resp, err)
	}
	histDrainRecv(t, entered, "capture goroutine at the hook")

	closeDone := make(chan error, 1)
	go func() { closeDone <- proc.Close() }()
	if histDrainRecv(t, polls, "first idle check of Close") {
		t.Errorf("Close saw the batch system idle while a registered capture was held")
	}
	releaseCapture()
	if err := histDrainRecv(t, closeDone, "Close after the release"); err != nil {
		t.Errorf("Close: %v", err)
	}
	histDrainShutdown(t, db)

	// reopen: the article is stored and history finds it
	db2 := histDrainOpen(t, dir)
	defer histDrainShutdown(t, db2)
	groupDB, err := db2.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB(%s): %v", group, err)
	}
	stored, err := groupDB.LookupMsgIdInArticlesDB(msgid)
	groupDB.Return()
	if err != nil || !stored {
		t.Fatalf("article %s stored = %v, %v; want true", msgid, stored, err)
	}
	var wg2 sync.WaitGroup
	hist2, err := history.NewHistory(HistoryConfigFor(dir, 7, db2), &wg2)
	if err != nil {
		t.Fatalf("NewHistory (reopen): %v", err)
	}
	defer func() {
		_ = hist2.Close()
		wg2.Wait()
	}()
	locs, err := hist2.LookupLocations(msgid)
	if err != nil {
		t.Fatalf("LookupLocations: %v", err)
	}
	if len(locs) != 1 || locs[0].ArticleNum <= 0 {
		t.Fatalf("history locations of the stored article %s = %+v, want one with an article number", msgid, locs)
	}
}

func TestProcessorCloseStopsCacheCleanup(t *testing.T) {
	stop := history.NewMsgIdItemCache().StartCleanupRoutine()
	defer stop()
	stopped := false
	proc := &Processor{stopCacheCleanup: func() {
		stop()
		stopped = true
	}}
	if err := proc.Close(); err != nil {
		t.Fatal(err)
	}
	if !stopped {
		t.Fatal("Close returned without stopping cache cleanup")
	}
}
