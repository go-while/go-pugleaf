package database

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

// db_batch_wait_test.go covers the per-group write rule of the batch writer (BatchInterval):
// a group is written when (a) it alone has maxDBbatch articles, (b) its oldest pending article
// waited the batch wait, (c) a commit-barrier waiter asked for it, or (d) on shutdown; never
// because of the total queued over all groups. The decisions take explicit times, so no test
// here depends on wall-clock timing.

// bwFresh queues n articles for a new group (fuBatchTask) and marks them as just routed, as
// BatchDivider does.
func bwFresh(t *testing.T, sq *SQ3batch, prefix string, n int) (string, *BatchTasks) {
	t.Helper()
	name := w0Name(prefix)
	task := fuBatchTask(t, sq, name, n)
	task.Mux.Lock()
	task.pendingSince = time.Now()
	task.Mux.Unlock()
	return name, task
}

// bwPending returns how many articles the task holds in its BATCHchan.
func bwPending(task *BatchTasks) int {
	task.Mux.RLock()
	defer task.Mux.RUnlock()
	return len(task.BATCHchan)
}

// bwWaitIdle waits until the writer of task finished (BATCHprocessing false; its queued count
// is already subtracted then). Hang guard testWait.
func bwWaitIdle(t *testing.T, task *BatchTasks) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		task.Mux.RLock()
		busy := task.BATCHprocessing
		task.Mux.RUnlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the batch of '%s' did not finish within %v", *task.Newsgroup, testWait)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// bwStubTask is a TasksMap entry with n placeholder articles routed at since (dueGroups only
// counts them; nothing writes them).
func bwStubTask(name string, n int, since time.Time) *BatchTasks {
	ch := make(chan *models.Article, n)
	for i := 0; i < n; i++ {
		ch <- nil
	}
	return &BatchTasks{Newsgroup: &name, BATCHchan: ch, pendingSince: since}
}

// TestBatchWaitGroupFlushDue: the decision for one group, with explicit times.
func TestBatchWaitGroupFlushDue(t *testing.T) {
	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	wait := 120 * time.Second
	for _, tc := range []struct {
		name      string
		pending   int
		since     time.Time
		now       time.Time
		requested bool
		want      bool
	}{
		{"empty", 0, t0, t0.Add(time.Hour), true, false},
		{"young", 999, t0, t0.Add(wait - time.Second), false, false},
		{"aged", 1, t0, t0.Add(wait), false, true},
		{"requested", 1, t0, t0, true, true},
		{"unknown age", 3, time.Time{}, t0, false, true},
	} {
		if got := groupFlushDue(tc.pending, tc.since, tc.now, wait, tc.requested); got != tc.want {
			t.Errorf("%s: groupFlushDue(%d, %v, %v, %v, %v) = %v, want %v", tc.name, tc.pending, tc.since, tc.now, wait, tc.requested, got, tc.want)
		}
	}
}

// TestBatchWaitManyGroupsBelowBatch: many groups each below maxDBbatch and a total far above
// it, MaxQueued and every brake point: no group is due until its own age or a request.
func TestBatchWaitManyGroupsBelowBatch(t *testing.T) {
	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	sq := &SQ3batch{TasksMap: make(map[string]*BatchTasks), maxDBbatch: 1000, maxQueued: 1280, batchWait: 120 * time.Second}
	const groups = 50
	for i := 0; i < groups; i++ {
		name := fmt.Sprintf("bw.many.%02d", i)
		sq.TasksMap[name] = bwStubTask(name, 999, t0.Add(time.Duration(i)*time.Second))
	}
	sq.queued = groups * 999 // ~39 x MaxQueued: must not matter
	if due := sq.dueGroups(t0.Add(119*time.Second), nil); len(due) != 0 {
		t.Fatalf("%d groups due before any reached the batch wait, want 0", len(due))
	}
	// a waiter's request: only that group
	due := sq.dueGroups(t0, map[string]struct{}{"bw.many.07": {}})
	if len(due) != 1 || *due[0].Newsgroup != "bw.many.07" {
		t.Fatalf("requested bw.many.07: due %d groups (%v), want only it", len(due), bwNames(due))
	}
	// the age rule: exactly the groups whose own oldest article waited 120 s
	due = sq.dueGroups(t0.Add(122*time.Second), nil)
	if got := bwNames(due); len(got) != 3 || !got["bw.many.00"] || !got["bw.many.01"] || !got["bw.many.02"] {
		t.Fatalf("at t0+122s due %v, want bw.many.00-02", got)
	}
	// a group being written is never picked twice
	sq.TasksMap["bw.many.00"].BATCHprocessing = true
	if got := bwNames(sq.dueGroups(t0.Add(122*time.Second), nil)); got["bw.many.00"] || len(got) != 2 {
		t.Errorf("due %v while bw.many.00 is being written, want bw.many.01-02", got)
	}
}

func bwNames(tasks []*BatchTasks) map[string]bool {
	names := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		names[*task.Newsgroup] = true
	}
	return names
}

// TestBatchWaitFullGroupOnly: one group at maxDBbatch is written by orchestrator 2, the other
// groups below it stay pending however large the total is; a waiter's request then writes only
// its group, the age rule the rest.
func TestBatchWaitFullGroupOnly(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	sq := db.Batch
	sq.maxDBbatch = 100
	sq.batchWait = time.Hour // nothing ages during the test, however slow the machine
	full, fullTask := bwFresh(t, sq, "bw.full", sq.maxDBbatch)
	flNntpdbNote(sq, fullTask, sq.maxDBbatch)
	mark := sq.CommitMark(full)
	small := make([]*BatchTasks, 5)
	smallNames := make([]string, len(small))
	for i := range small {
		smallNames[i], small[i] = bwFresh(t, sq, "bw.small", sq.maxDBbatch-1)
	}

	if !sq.orchestrator.checkThresholds() {
		t.Fatal("checkThresholds found no full group")
	}
	if err := sq.WaitCommitted(mark, nil, testWait); err != nil {
		t.Fatalf("WaitCommitted for the full group: %v", err)
	}
	bwWaitIdle(t, fullTask)
	sq.takeFlushRequests() // the waiter's own request, nothing pending for it any more
	if got := len(adfBatchNums(t, db, full)); got != sq.maxDBbatch {
		t.Errorf("full group: %d stored, want %d", got, sq.maxDBbatch)
	}
	for i, task := range small {
		if got := bwPending(task); got != sq.maxDBbatch-1 {
			t.Errorf("small group %d holds %d after the full group was written, want %d", i, got, sq.maxDBbatch-1)
		}
	}
	var wg sync.WaitGroup
	if n := sq.flushDueGroups(&wg, time.Now()); n != 0 {
		t.Errorf("flushDueGroups wrote %d young groups, want 0", n)
	}

	// (c) a request writes only its group
	sq.requestFlush(smallNames[2])
	if n := sq.flushDueGroups(&wg, time.Now()); n != 1 {
		t.Fatalf("flushDueGroups with one request wrote %d groups, want 1", n)
	}
	for i, task := range small {
		want := sq.maxDBbatch - 1
		if i == 2 {
			want = 0
		}
		if got := bwPending(task); got != want {
			t.Errorf("small group %d holds %d after the request for group 2, want %d", i, got, want)
		}
	}
	small[2].Mux.RLock()
	since := small[2].pendingSince
	small[2].Mux.RUnlock()
	if !since.IsZero() {
		t.Errorf("pendingSince of the written group = %v, want zero (channel empty)", since)
	}

	// (b) the age rule writes the rest
	if n := sq.flushDueGroups(&wg, time.Now().Add(sq.groupWait())); n != len(small)-1 {
		t.Fatalf("flushDueGroups after the batch wait wrote %d groups, want %d", n, len(small)-1)
	}
	for i, name := range smallNames {
		if got := len(adfBatchNums(t, db, name)); got != sq.maxDBbatch-1 {
			t.Errorf("small group %d: %d stored, want %d", i, got, sq.maxDBbatch-1)
		}
	}
	if q := adfBatchQueued(sq); q != 0 {
		t.Errorf("queued = %d after all groups were written, want 0", q)
	}
}

// TestBatchWaitShutdownFlushesAll: on shutdown orchestrator 1 writes every pending group
// (processAllPendingBatches with the full limit), young ones included.
func TestBatchWaitShutdownFlushesAll(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	sq := db.Batch
	sq.batchWait = time.Hour
	names := make([]string, 3)
	for i := range names {
		names[i], _ = bwFresh(t, sq, "bw.shutdown", 2+i)
	}
	var wg sync.WaitGroup
	for sq.processAllPendingBatches(&wg, sq.maxDBbatch) {
	}
	for i, name := range names {
		if got := len(adfBatchNums(t, db, name)); got != 2+i {
			t.Errorf("group %d: %d stored, want %d", i, got, 2+i)
		}
	}
}

// TestBatchWaitBrakeReleasedByAge: the MaxQueued brake only throttles the producers. With three
// groups each far below maxDBbatch the divider brakes on the total; nothing is written for that
// total, and the age flush of the groups releases the brake, so the held articles go through.
//
// Three groups of 4 braked articles: while any one group's batch is still unfinished, its 4
// articles keep the count above the release point (3), so the brake opens only after every
// writer of the age flush drained and finished, and none of them can take a released article.
func TestBatchWaitBrakeReleasedByAge(t *testing.T) {
	logs := fuBatchCaptureLog(t)
	s := adfBatchNewStopDB(t)
	sq := s.db.Batch
	sq.maxQueued = 16 // brake at 12, release at 3; set before the divider starts
	sq.batchWait = time.Hour
	s.start(sq.BatchDivider)

	const groups, perGroup = 3, 6 // 12 braked (4 per group), 6 held back (2 per group)
	names := make([]string, groups)
	ptrs := make([]*string, groups)
	for i := range names {
		names[i] = w0Name("bw.brake")
		ptrs[i] = sq.GetNewsgroupPointer(names[i])
	}
	s.start(func() {
		for j := 0; j < perGroup; j++ {
			for _, ptr := range ptrs {
				a := adfBatchArticle(&BatchTasks{Newsgroup: ptr}, adfBatchMsgID())
				a.NewsgroupsPtr = nil
				a.ProcessQueue = make(chan *string, 16)
				sq.BatchCaptureOverviewForLater(ptr, a)
			}
		}
	})
	inChans := func() int {
		n := 0
		for _, name := range names {
			n += bwPending(sq.GetOrCreateTasksMapKey(name))
		}
		return n
	}
	waitFor := func(want int, what string) {
		t.Helper()
		deadline := time.Now().Add(testWait)
		for inChans() != want {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the channels hold %d articles, want %d. Last log lines:\n%s", what, inChans(), want, logs.tail(12))
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor(12, "braked")
	var wg sync.WaitGroup
	if n := sq.flushDueGroups(&wg, time.Now()); n != 0 {
		t.Fatalf("flushDueGroups wrote %d groups because of the total, want 0", n)
	}
	if got := inChans(); got != 12 {
		t.Fatalf("the channels hold %d while braked, want 12", got)
	}
	// the age flush writes every group and releases the brake
	if n := sq.flushDueGroups(&wg, time.Now().Add(sq.groupWait())); n != groups {
		t.Fatalf("age flush wrote %d groups, want %d", n, groups)
	}
	waitFor(groups*perGroup-12, "after the age flush")
	if n := sq.flushDueGroups(&wg, time.Now().Add(sq.groupWait())); n != groups {
		t.Fatalf("second age flush wrote %d groups, want %d", n, groups)
	}
	stored := 0
	for _, name := range names {
		stored += len(adfBatchNums(t, s.db, name))
	}
	if stored != groups*perGroup {
		t.Errorf("%d articles stored, want %d", stored, groups*perGroup)
	}
	if q := adfBatchQueued(sq); q != 0 {
		t.Errorf("queued = %d at the end, want 0", q)
	}
}

// TestBatchWaitConfig: DBConfig.BatchWait sets the batch wait, 0 keeps BatchInterval, and the
// batch size is clamped to MinDBbatch..MaxDBbatchCap (also by SetProcessor).
func TestBatchWaitConfig(t *testing.T) {
	var zero SQ3batch
	if got := zero.groupWait(); got != BatchInterval {
		t.Errorf("zero SQ3batch groupWait = %v, want BatchInterval %v", got, BatchInterval)
	}
	for _, tc := range []struct {
		wait, wantWait time.Duration
		batch, want    int
	}{
		{0, BatchInterval, 1000, 1000},
		{-time.Second, BatchInterval, 50, MinDBbatch},
		{120 * time.Second, 120 * time.Second, 20000, MaxDBbatchCap},
		{time.Minute, time.Minute, MaxDBbatchCap, MaxDBbatchCap},
	} {
		cfg := DefaultDBConfig()
		cfg.BatchWait = tc.wait
		cfg.MaxDBbatch = tc.batch
		sq := NewSQ3batch(&Database{dbconfig: cfg})
		if got := sq.groupWait(); got != tc.wantWait {
			t.Errorf("BatchWait %v: groupWait = %v, want %v", tc.wait, got, tc.wantWait)
		}
		if sq.maxDBbatch != tc.want {
			t.Errorf("MaxDBbatch %d: maxDBbatch = %d, want %d", tc.batch, sq.maxDBbatch, tc.want)
		}
	}
	sq := &SQ3batch{maxDBbatch: 3 * MaxDBbatchCap}
	sq.SetProcessor(nil)
	if sq.maxDBbatch != MaxDBbatchCap {
		t.Errorf("SetProcessor left maxDBbatch %d, want %d", sq.maxDBbatch, MaxDBbatchCap)
	}
	// the widest statement of a batch: the reply-count UPDATE, 3 per parent, 1 parent per article
	if 3*MaxDBbatchCap > sqliteMaxVariables {
		t.Errorf("MaxDBbatchCap %d needs %d bound parameters, SQLite allows %d", MaxDBbatchCap, 3*MaxDBbatchCap, sqliteMaxVariables)
	}
}

// TestBatchWaitTenThousand: a group with MaxDBbatchCap articles is written in one batch (one
// article-number SELECT with that many parameters), a group one short of it stays pending, and
// the reply-count UPDATE takes MaxDBbatchCap parents (3 parameters each) in one statement.
func TestBatchWaitTenThousand(t *testing.T) {
	logs := fuBatchCaptureLog(t)
	db := fuBatchIsolatedDB(t)
	sq := db.Batch
	sq.maxDBbatch = MaxDBbatchCap
	sq.batchWait = time.Hour
	big, bigTask := bwFresh(t, sq, "bw.tenk", MaxDBbatchCap)
	flNntpdbNote(sq, bigTask, MaxDBbatchCap)
	mark := sq.CommitMark(big)
	_, shortTask := bwFresh(t, sq, "bw.tenk.short", MaxDBbatchCap-1)

	if !sq.orchestrator.checkThresholds() {
		t.Fatal("checkThresholds found no full group")
	}
	if err := sq.WaitCommitted(mark, nil, testWait); err != nil {
		t.Fatalf("WaitCommitted: %v. Last log lines:\n%s", err, logs.tail(12))
	}
	bwWaitIdle(t, bigTask)
	if got := len(adfBatchNums(t, db, big)); got != MaxDBbatchCap {
		t.Errorf("%d stored, want %d", got, MaxDBbatchCap)
	}
	if n := strings.Count(logs.String(), fmt.Sprintf("'%s' with %d articles", big, MaxDBbatchCap)); n != 1 {
		t.Errorf("%d batches of %d articles logged for the group, want 1. Last log lines:\n%s", n, MaxDBbatchCap, logs.tail(12))
	}
	if got := bwPending(shortTask); got != MaxDBbatchCap-1 {
		t.Errorf("the group one short of a batch holds %d, want %d (not written)", got, MaxDBbatchCap-1)
	}

	groupDB, err := db.GetGroupDB(big)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()
	parents := make(map[string]int, MaxDBbatchCap)
	for i := 0; i < MaxDBbatchCap; i++ {
		parents[fmt.Sprintf("<bw-parent-%d@test.invalid>", i)] = 1
	}
	if err := sq.batchUpdateReplyCounts(groupDB, parents); err != nil {
		t.Errorf("reply-count UPDATE for %d parents: %v", len(parents), err)
	}
}
