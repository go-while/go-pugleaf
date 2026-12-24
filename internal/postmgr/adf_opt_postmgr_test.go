package postmgr

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
	testkit "github.com/go-while/nntp-testkit"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// adfOptDB is the database of this test binary (temp data root, no caches).
var adfOptDB *database.Database

// testWait is the hang guard of this package's tests: it only stops a hung test, a passing test
// never waits on it. Override with PUGLEAF_TEST_DEADLINE (a Go duration, e.g. 120s); default 60 s.
// Plan test-timing-hardening D3.
// It is testkit.Deadline(), so the kit's own hang guards (fakeserver, client, proc,
// testkit.WaitFor) use the same value.
var testWait = testDeadline()

// testDeadline hands PUGLEAF_TEST_DEADLINE to the kit, which reads only NNTP_TEST_DEADLINE
// (testkit.EnvDeadline), and returns the kit's hang guard. An NNTP_TEST_DEADLINE set by the
// caller wins. The mapping lives in this initialiser, not in TestMain, because testWait is a
// package variable: Go evaluates those before TestMain runs. Plan e2e-gap-tests wave 3.
func testDeadline() time.Duration {
	if os.Getenv(testkit.EnvDeadline) == "" {
		if v := os.Getenv("PUGLEAF_TEST_DEADLINE"); v != "" {
			if err := os.Setenv(testkit.EnvDeadline, v); err != nil {
				fmt.Fprintln(os.Stderr, "[POSTMGR-TEST] Setenv "+testkit.EnvDeadline+":", err)
			}
		}
	}
	return testkit.Deadline()
}

func TestPostQueueMissingOldestMakesProgress(t *testing.T) {
	gid := adfOptGroup(t, "flpq.postmgr.expired", true)
	old := adfOptQueue(t, gid, "<expired@flpq.invalid>")
	fake := flPqFakeNNTP(t, 240)
	pm := NewPosterManager(adfOptDB, []*nntp.Pool{flPqPool(t, "flpq-expired", fake.port())})
	process := func() {
		t.Helper()
		if n, err := pm.ProcessPendingPosts(1); err != nil || n != 1 {
			t.Fatalf("processed %d, %v, want 1, nil", n, err)
		}
	}
	process()
	if n, _ := flPqAttempts(t, old); n != 0 {
		t.Fatalf("fresh web post awaiting commit used %d attempts", n)
	}
	if _, err := adfOptDB.GetMainDB().Exec("UPDATE post_queue SET created = datetime('now', '-1 day') WHERE id = ?", old); err != nil {
		t.Fatal(err)
	}
	next := flPqQueuedArticle(t, "flpq.postmgr.next", "<next@flpq.invalid>")
	limit := adfOptDB.PostQueueMaxAttempts()
	for i := 0; i < limit; i++ {
		process()
	}
	if n, _ := flPqAttempts(t, old); n != limit {
		t.Fatalf("missing article used %d attempts, want %d", n, limit)
	}
	process()
	if posted, active := adfOptFlags(t, next); !posted || active || fake.posts.Load() != 1 {
		t.Fatalf("next post blocked: posted=%v active=%v requests=%d", posted, active, fake.posts.Load())
	}
}

func TestMain(m *testing.M) {
	if runtime.GOOS != "windows" && os.Geteuid() < 1000 {
		fmt.Println("postmgr: skipped: OpenDatabase refuses to run with euid < 1000")
		os.Exit(0)
	}
	database.NO_CACHE_BOOT = true
	dir, err := os.MkdirTemp("", "pugleaf-postmgr-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dir
	cfg.BackupDir = filepath.Join(dir, "backups")
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "OpenDatabase:", err)
		os.Exit(2)
	}
	adfOptDB = db
	code := m.Run()
	close(db.StopChan)
	db.WG.Wait()
	if err := db.Shutdown(); err != nil {
		fmt.Fprintln(os.Stderr, "Shutdown:", err)
		if code == 0 {
			code = 1
		}
	}
	if code == 0 {
		_ = os.RemoveAll(dir)
	} else {
		fmt.Fprintln(os.Stderr, "test data kept in", dir)
	}
	os.Exit(code)
}

// adfOptGroup creates newsgroup name (active or not) and returns its id; its post_queue rows
// are removed when the test ends.
func adfOptGroup(t *testing.T, name string, active bool) int64 {
	t.Helper()
	g := &models.Newsgroup{Name: name, Active: active, Status: "y", LowWater: 1}
	if err := adfOptDB.InsertNewsgroup(g); err != nil {
		t.Fatalf("InsertNewsgroup %s: %v", name, err)
	}
	var id int64
	if err := database.RetryableQueryRowScan(adfOptDB.GetMainDB(),
		"SELECT id FROM newsgroups WHERE name = ?", []interface{}{name}, &id); err != nil {
		t.Fatalf("id of %s: %v", name, err)
	}
	t.Cleanup(func() {
		if _, err := database.RetryableExec(adfOptDB.GetMainDB(), "DELETE FROM post_queue WHERE newsgroup_id = ?", id); err != nil {
			t.Errorf("cleanup post_queue of %s: %v", name, err)
		}
		// Remove the group row too, so the test binary can run with -count>1 (TestMain shares one DB).
		if _, err := database.RetryableExec(adfOptDB.GetMainDB(), "DELETE FROM newsgroups WHERE id = ?", id); err != nil {
			t.Errorf("cleanup newsgroup %s: %v", name, err)
		}
	})
	return id
}

// adfOptQueue queues msgID for groupID and returns the row id.
func adfOptQueue(t *testing.T, groupID int64, msgID string) int64 {
	t.Helper()
	if err := adfOptDB.InsertPostQueueEntry(groupID, msgID); err != nil {
		t.Fatalf("InsertPostQueueEntry %s: %v", msgID, err)
	}
	var id int64
	if err := database.RetryableQueryRowScan(adfOptDB.GetMainDB(),
		"SELECT id FROM post_queue WHERE message_id = ?", []interface{}{msgID}, &id); err != nil {
		t.Fatalf("id of %s: %v", msgID, err)
	}
	return id
}

// adfOptFlags returns posted_to_remote and in_processing of row id.
func adfOptFlags(t *testing.T, id int64) (posted, inProcessing bool) {
	t.Helper()
	if err := database.RetryableQueryRowScan(adfOptDB.GetMainDB(),
		"SELECT posted_to_remote, in_processing FROM post_queue WHERE id = ?", []interface{}{id}, &posted, &inProcessing); err != nil {
		t.Fatalf("flags of post_queue row %d: %v", id, err)
	}
	return posted, inProcessing
}

// TestAdfOptPostmgrStopResetsRemainder: with the stop already requested, ProcessPendingPosts
// selects the batch, returns every selected row to pending (A-intake-10) and reports ErrStopped
// (cmd/post-queue exits 130 only then). Stop is idempotent.
func TestAdfOptPostmgrStopResetsRemainder(t *testing.T) {
	gid := adfOptGroup(t, "adfopt.postmgr.stop", true)
	var ids []int64
	for i := 0; i < 3; i++ {
		ids = append(ids, adfOptQueue(t, gid, fmt.Sprintf("<stop.%d@adfopt.invalid>", i)))
	}

	pm := NewPosterManager(adfOptDB, nil)
	pm.Stop()
	pm.Stop() // second Stop must not panic (once-guarded close)

	n, err := pm.ProcessPendingPosts(10)
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("ProcessPendingPosts after stop: err = %v, want ErrStopped", err)
	}
	if n != 0 {
		t.Errorf("ProcessPendingPosts after stop = %d, want 0", n)
	}
	for _, id := range ids {
		if posted, inProc := adfOptFlags(t, id); posted || inProc {
			t.Errorf("entry %d after stop: posted=%v in_processing=%v, want false, false", id, posted, inProc)
		}
	}
}

// TestAdfOptPostmgrFailedAndInactive: a row whose article is missing goes back to pending, a row
// of an inactive group is marked posted (dropped), and nothing stays in_processing.
func TestAdfOptPostmgrFailedAndInactive(t *testing.T) {
	activeID := adfOptGroup(t, "adfopt.postmgr.active", true)
	inactiveID := adfOptGroup(t, "adfopt.postmgr.inactive", false)
	missing := adfOptQueue(t, activeID, "<missing@adfopt.invalid>")
	dropped := adfOptQueue(t, inactiveID, "<inactive@adfopt.invalid>")

	pm := NewPosterManager(adfOptDB, nil)
	n, err := pm.ProcessPendingPosts(10)
	if err != nil {
		t.Fatalf("ProcessPendingPosts: %v", err)
	}
	if n != 2 {
		t.Errorf("ProcessPendingPosts = %d, want 2", n)
	}
	if posted, inProc := adfOptFlags(t, missing); posted || inProc {
		t.Errorf("failed entry %d: posted=%v in_processing=%v, want false, false", missing, posted, inProc)
	}
	if posted, inProc := adfOptFlags(t, dropped); !posted || inProc {
		t.Errorf("inactive-group entry %d: posted=%v in_processing=%v, want true, false", dropped, posted, inProc)
	}
}

// adfOptInSleep reports whether a goroutine is inside PosterManager.sleep (Run's pause between
// batches). Only TestAdfOptPostmgrRunStopsOnShutdown runs Run, one instance at a time.
func adfOptInSleep() bool {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Contains(string(buf[:n]), "postmgr.(*PosterManager).sleep(")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// TestAdfOptPostmgrRunStopsOnShutdown: Run returns after shutdownChan is closed, also while it
// sleeps between batches (the idle pause is interruptible); Stop afterwards is safe. Structural:
// the test waits until Run is inside its pause, and with a pause longer than the hang guard a
// return proves the pause was interrupted. No duration is asserted.
func TestAdfOptPostmgrRunStopsOnShutdown(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pause time.Duration
	}{
		{"long-pause-interrupted", max(time.Hour, 2*testWait)},
		{"short-pause-loop", time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pm := NewPosterManager(adfOptDB, nil)
			pm.idlePause = tc.pause
			shutdownChan := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go pm.Run(10, shutdownChan, &wg)
			done := make(chan struct{})
			go func() {
				wg.Wait()
				close(done)
			}()

			// Run is in its pause (empty queue: done < limit, so the pause is idlePause)
			deadline := time.Now().Add(testWait)
			for !adfOptInSleep() {
				select {
				case <-done:
					t.Fatal("Run returned before shutdown")
				default:
				}
				if time.Now().After(deadline) {
					t.Fatalf("Run never reached its pause within %v", testWait)
				}
				time.Sleep(time.Millisecond)
			}
			close(shutdownChan)
			select {
			case <-done:
			case <-time.After(testWait):
				t.Fatalf("Run did not return within %v after shutdown (pause %v)", testWait, tc.pause)
			}
			pm.Stop() // stopCh already closed by Run: must not panic
		})
	}
}

// flPqFake is a loopback NNTP server that accepts MODE READER and POST and answers every posted
// article with code (240 or 441). No external network is used. In hang mode (flPqFakeHang) it
// never answers the article: it closes received once the article is read, then reads and
// discards until the connection is closed.
//
// The listener, the accept loop and the connection bookkeeping are the kit's
// (fakeserver.Server). The three commands are a fakeserver.LineHandler and not a
// fakeserver.Script, because a script step reads its dot block before it writes its reply, so
// POST's 340 would arrive after the article.
type flPqFake struct {
	srv   *fakeserver.Server
	code  int
	posts atomic.Int64 // articles received

	hang         bool
	received     chan struct{} // hang mode: closed when the first article was read
	receivedOnce sync.Once
}

// flPqFakeNNTP starts a flPqFake on 127.0.0.1; it stops when the test ends.
func flPqFakeNNTP(t *testing.T, code int) *flPqFake {
	t.Helper()
	return flPqFakeStart(t, &flPqFake{code: code})
}

// flPqFakeHang starts a flPqFake in hang mode: it answers 340 to POST, reads the article, closes
// received and then never answers, until the client closes the connection.
func flPqFakeHang(t *testing.T) *flPqFake {
	t.Helper()
	return flPqFakeStart(t, &flPqFake{hang: true, received: make(chan struct{})})
}

// flPqFakeStart serves f on 127.0.0.1; the kit closes the listener and every connection when
// the test ends.
func flPqFakeStart(t *testing.T, f *flPqFake) *flPqFake {
	t.Helper()
	f.srv = fakeserver.New(t, fakeserver.Options{
		Greeting: "200 flpq fake ready",
		Handler:  fakeserver.LineHandler(f.line),
		Deadline: testWait,
	})
	return f
}

func (f *flPqFake) port() int { return f.srv.Port() }

// line answers one client line.
func (f *flPqFake) line(c *fakeserver.Conn, line string) (reply []string, closeConn bool) {
	switch strings.ToUpper(strings.TrimSpace(line)) {
	case "MODE READER":
		return []string{"200 reader mode"}, false
	case "POST":
		if err := c.WriteLines("340 send article"); err != nil {
			return nil, true
		}
		if _, err := c.ReadDotBlock(); err != nil {
			return nil, true
		}
		f.posts.Add(1)
		if f.hang {
			f.receivedOnce.Do(func() { close(f.received) })
			// never answer: read and discard until the client (or the kit's Close) ends it
			for {
				if _, err := c.ReadLine(); err != nil {
					return nil, true
				}
			}
		}
		return []string{fmt.Sprintf("%d flpq fake answer", f.code)}, false
	case "QUIT":
		return []string{"205 bye"}, true
	default:
		return []string{"500 unknown command"}, false
	}
}

// flPqPool returns a posting pool for 127.0.0.1:port, closed when the test ends.
func flPqPool(t *testing.T, name string, port int) *nntp.Pool {
	t.Helper()
	return flPqPoolTimeouts(t, name, port, 0)
}

// flPqPoolTimeouts is flPqPool with idle read/write timeouts per Read/Write after connect
// (BackendConfig.ReadTimeout/WriteTimeout: 0 = default 2 min, < 0 = no deadline at all).
func flPqPoolTimeouts(t *testing.T, name string, port int, idle time.Duration) *nntp.Pool {
	t.Helper()
	pool := nntp.NewPool(&nntp.BackendConfig{
		Host:         "127.0.0.1",
		Port:         port,
		MaxConns:     1,
		ReadTimeout:  idle,
		WriteTimeout: idle,
		Provider:     &config.Provider{Name: name, Host: "127.0.0.1", Port: port, MaxConns: 1, Enabled: true, Posting: true},
	})
	t.Cleanup(func() {
		if err := pool.ClosePool(); err != nil {
			t.Errorf("ClosePool %s: %v", name, err)
		}
	})
	return pool
}

// flPqQueuedArticle creates the active group name with one article msgID in its group DB and
// queues it; it returns the post_queue row id.
func flPqQueuedArticle(t *testing.T, name, msgID string) int64 {
	t.Helper()
	gid := adfOptGroup(t, name, true)
	groupDB, err := adfOptDB.GetGroupDB(name)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", name, err)
	}
	defer groupDB.Return()
	if _, err := database.RetryableExec(groupDB.DB,
		`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string,
		"references", bytes, lines, reply_count, path, headers_json, body_text, downloaded)
		VALUES (1, ?, 'flpq subject', 'poster <poster@test.invalid>', ?, 'Thu, 15 Oct 2026 10:00:00 +0000',
		'', 60, 1, 0, '.POSTED!not-for-mail', ?, 'flpq body', 1)`,
		msgID, time.Now().UTC().Format("2006-01-02 15:04:05"), "Newsgroups: "+name); err != nil {
		t.Fatalf("insert article %s: %v", msgID, err)
	}
	// The group DB file outlives the newsgroup row: remove the article (and any thread row) so
	// the test binary can run with -count>1.
	t.Cleanup(func() {
		gdb, err := adfOptDB.GetGroupDB(name)
		if err != nil {
			t.Errorf("cleanup GetGroupDB %s: %v", name, err)
			return
		}
		defer gdb.Return()
		for _, q := range []string{
			"DELETE FROM threads WHERE root_article = 1 OR child_article = 1",
			"DELETE FROM articles WHERE article_num = 1",
		} {
			if _, err := database.RetryableExec(gdb.DB, q); err != nil {
				t.Errorf("cleanup %s in %s: %v", q, name, err)
			}
		}
	})
	return adfOptQueue(t, gid, msgID)
}

// flPqProcess runs pm.ProcessPendingPosts(10) with a hang guard: a hung pool or fake server
// fails the test after testWait instead of waiting for go test's timeout.
func flPqProcess(t *testing.T, pm *PosterManager) (int, error) {
	t.Helper()
	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		n, err := pm.ProcessPendingPosts(10)
		ch <- result{n, err}
	}()
	select {
	case r := <-ch:
		return r.n, r.err
	case <-time.After(testWait):
		t.Fatalf("ProcessPendingPosts did not return within %v", testWait)
		return 0, nil
	}
}

// flPqAttempts returns attempts and last_error of post_queue row id.
func flPqAttempts(t *testing.T, id int64) (attempts int, lastError string) {
	t.Helper()
	if err := database.RetryableQueryRowScan(adfOptDB.GetMainDB(),
		"SELECT attempts, COALESCE(last_error, '') FROM post_queue WHERE id = ?", []interface{}{id}, &attempts, &lastError); err != nil {
		t.Fatalf("attempts of post_queue row %d: %v", id, err)
	}
	return attempts, lastError
}

// TestFlPqPostmgrRejectedParks: a 441 from the only provider counts one attempt per run and
// returns the row to pending with last_error; after PostQueueMaxAttempts (5) runs the row is
// parked and no longer posted.
func TestFlPqPostmgrRejectedParks(t *testing.T) {
	if got := adfOptDB.PostQueueMaxAttempts(); got != 5 {
		t.Fatalf("precondition: PostQueueMaxAttempts = %d, want 5", got)
	}
	fake := flPqFakeNNTP(t, 441)
	id := flPqQueuedArticle(t, "flpq.postmgr.rejected", "<rejected@flpq.invalid>")
	pm := NewPosterManager(adfOptDB, []*nntp.Pool{flPqPool(t, "flpq-441", fake.port())})

	for i := 1; i <= 5; i++ {
		n, err := flPqProcess(t, pm)
		if err != nil || n != 1 {
			t.Fatalf("run %d: ProcessPendingPosts = %d, %v; want 1, nil", i, n, err)
		}
		attempts, lastErr := flPqAttempts(t, id)
		if attempts != i || !strings.Contains(lastErr, "441") {
			t.Errorf("run %d: attempts=%d last_error=%q, want %d and a 441 error", i, attempts, lastErr, i)
		}
		if posted, inProc := adfOptFlags(t, id); posted || inProc {
			t.Errorf("run %d: posted=%v in_processing=%v, want false, false", i, posted, inProc)
		}
	}
	if n, err := flPqProcess(t, pm); err != nil || n != 0 {
		t.Errorf("run 6 (parked): ProcessPendingPosts = %d, %v; want 0, nil", n, err)
	}
	if got := fake.posts.Load(); got != 5 {
		t.Errorf("provider received %d articles, want 5", got)
	}
}

// TestFlPqPostmgrTransientNotCounted: a connection error stores last_error but counts no
// attempt, also when another provider answered 441 (not every provider rejected the article).
func TestFlPqPostmgrTransientNotCounted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pools func(t *testing.T) []*nntp.Pool
		want  string // in last_error
	}{
		{"refused", func(t *testing.T) []*nntp.Pool {
			return []*nntp.Pool{flPqPool(t, "flpq-refused", testkit.FreePort(t))}
		}, "failed to get connection"},
		{"441-and-refused", func(t *testing.T) []*nntp.Pool {
			fake := flPqFakeNNTP(t, 441)
			// refused first, 441 last: last_error must name the refusal, not the last pool's 441
			return []*nntp.Pool{flPqPool(t, "flpq-refused", testkit.FreePort(t)), flPqPool(t, "flpq-441", fake.port())}
		}, "1 of 2 rejected): failed to get connection"}, // the non-441 reason, not the 441 text
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := flPqQueuedArticle(t, "flpq.postmgr.transient."+strings.ReplaceAll(tc.name, "-", ""), "<transient."+tc.name+"@flpq.invalid>")
			pm := NewPosterManager(adfOptDB, tc.pools(t))
			n, err := flPqProcess(t, pm)
			if err != nil || n != 1 {
				t.Fatalf("ProcessPendingPosts = %d, %v; want 1, nil", n, err)
			}
			attempts, lastErr := flPqAttempts(t, id)
			if attempts != 0 || !strings.Contains(lastErr, tc.want) {
				t.Errorf("attempts=%d last_error=%q, want 0 and %q", attempts, lastErr, tc.want)
			}
			if posted, inProc := adfOptFlags(t, id); posted || inProc {
				t.Errorf("posted=%v in_processing=%v, want false, false", posted, inProc)
			}
		})
	}
}

// TestFlPqPostmgrPosted: a 240 marks the row posted and counts nothing.
func TestFlPqPostmgrPosted(t *testing.T) {
	fake := flPqFakeNNTP(t, 240)
	id := flPqQueuedArticle(t, "flpq.postmgr.posted", "<posted@flpq.invalid>")
	pm := NewPosterManager(adfOptDB, []*nntp.Pool{flPqPool(t, "flpq-240", fake.port())})
	n, err := flPqProcess(t, pm)
	if err != nil || n != 1 {
		t.Fatalf("ProcessPendingPosts = %d, %v; want 1, nil", n, err)
	}
	if posted, inProc := adfOptFlags(t, id); !posted || inProc {
		t.Errorf("posted=%v in_processing=%v, want true, false", posted, inProc)
	}
	if attempts, lastErr := flPqAttempts(t, id); attempts != 0 || lastErr != "" {
		t.Errorf("attempts=%d last_error=%q, want 0, \"\"", attempts, lastErr)
	}
	if got := fake.posts.Load(); got != 1 {
		t.Errorf("provider received %d articles, want 1", got)
	}
}

// flPqWaitReceived waits until the hang fake has read the whole article; a result on done first
// (ProcessPendingPosts or Run returned early) fails the test.
func flPqWaitReceived(t *testing.T, fake *flPqFake, done <-chan struct{}) {
	t.Helper()
	select {
	case <-fake.received:
	case <-done:
		t.Fatal("returned before the provider received the article")
	case <-time.After(testWait):
		t.Fatalf("provider did not receive the article within %v", testWait)
	}
}

// flPqAssertInterrupted checks that row id is back to pending untouched (not posted, not in
// processing, no attempt, no last_error) and that the pool freed its slot (the interrupted
// connection was closed and handed back, not leaked).
func flPqAssertInterrupted(t *testing.T, id int64, pool *nntp.Pool, fake *flPqFake) {
	t.Helper()
	if posted, inProc := adfOptFlags(t, id); posted || inProc {
		t.Errorf("posted=%v in_processing=%v, want false, false", posted, inProc)
	}
	if attempts, lastErr := flPqAttempts(t, id); attempts != 0 || lastErr != "" {
		t.Errorf("attempts=%d last_error=%q, want 0, \"\"", attempts, lastErr)
	}
	if got := fake.posts.Load(); got != 1 {
		t.Errorf("provider received %d articles, want 1", got)
	}
	deadline := time.Now().Add(testWait)
	for pool.Stats().ActiveConnections != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("pool still has %d active connections %v after the stop", pool.Stats().ActiveConnections, testWait)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestFlPqPostmgrStopInterruptsPost: a Stop while the provider holds back its answer to a posted
// article interrupts the POST (the connection is closed) instead of waiting for the peer. The
// pool has no read/write deadline at all, so a return proves the interrupt, not a timeout. The
// row goes back to pending without an attempt.
func TestFlPqPostmgrStopInterruptsPost(t *testing.T) {
	fake := flPqFakeHang(t)
	id := flPqQueuedArticle(t, "flpq.postmgr.stoppost", "<stoppost@flpq.invalid>")
	pool := flPqPoolTimeouts(t, "flpq-hang", fake.port(), -1)
	pm := NewPosterManager(adfOptDB, []*nntp.Pool{pool})

	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	done := make(chan struct{})
	go func() {
		n, err := pm.ProcessPendingPosts(10)
		ch <- result{n, err}
		close(done)
	}()
	flPqWaitReceived(t, fake, done)
	pm.Stop()
	select {
	case r := <-ch:
		if !errors.Is(r.err, ErrStopped) || r.n != 0 {
			t.Fatalf("ProcessPendingPosts = %d, %v; want 0, ErrStopped", r.n, r.err)
		}
	case <-time.After(testWait):
		t.Fatalf("ProcessPendingPosts did not return within %v after Stop", testWait)
	}
	flPqAssertInterrupted(t, id, pool, fake)
}

// TestFlPqPostmgrRunShutdownInterruptsPost: the same through Run, stopped by its shutdownChan.
func TestFlPqPostmgrRunShutdownInterruptsPost(t *testing.T) {
	fake := flPqFakeHang(t)
	id := flPqQueuedArticle(t, "flpq.postmgr.runstoppost", "<runstoppost@flpq.invalid>")
	pool := flPqPoolTimeouts(t, "flpq-hang", fake.port(), -1)
	pm := NewPosterManager(adfOptDB, []*nntp.Pool{pool})
	pm.idlePause = max(time.Hour, 2*testWait) // a second batch would only start after the hang guard

	shutdownChan := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go pm.Run(10, shutdownChan, &wg)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	flPqWaitReceived(t, fake, done)
	close(shutdownChan)
	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatalf("Run did not return within %v after shutdown", testWait)
	}
	pm.Stop() // already stopped by Run: must not panic
	flPqAssertInterrupted(t, id, pool, fake)
}
