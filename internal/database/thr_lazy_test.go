package database

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

// thr_lazy_test.go covers the lazy threader (thread_lazy.go, plan lazy-threader): articles a
// -no-threading intake stored are threaded later in chunks (recover-db -thread-pending,
// ThreadPendingGroup), and the batch writer with DBConfig.LazyThreadChunk threads the backlog
// instead of each batch. Both must leave the same threads rows, thread_cache rows and
// reply_count as inline threading of the same input. Stored rows only, no wall-clock asserts.

// thrLazyIDs are the message-ids of the fixture, shared by the databases a test compares.
type thrLazyIDs struct {
	root, r1, r2, r3, sib, foreign, orphan, toOrphan, trimmed, self, root2 string
}

func newThrLazyIDs() thrLazyIDs {
	return thrLazyIDs{
		root: thrIntakeMsgID("root"), r1: thrIntakeMsgID("r1"), r2: thrIntakeMsgID("r2"),
		r3: thrIntakeMsgID("r3"), sib: thrIntakeMsgID("sib"), foreign: thrIntakeMsgID("foreign"),
		orphan: thrIntakeMsgID("orphan"), toOrphan: thrIntakeMsgID("to-orphan"),
		trimmed: thrIntakeMsgID("trimmed"), self: thrIntakeMsgID("self"), root2: thrIntakeMsgID("root2"),
	}
}

// stored lists every message-id that is stored in the group (foreign never arrives).
func (ids thrLazyIDs) stored() []string {
	return []string{ids.root, ids.r1, ids.r2, ids.r3, ids.sib, ids.orphan, ids.toOrphan, ids.trimmed, ids.self, ids.root2}
}

// thrLazyIntake stores the fixture of TestThrIntakeRebuildParity in group of db, in three
// batches through the real batch writer (processNewsgroupBatch), so the articles are numbered
// 1-10 in every database.
func thrLazyIntake(t *testing.T, db *Database, group string, ids thrLazyIDs) {
	t.Helper()
	task := db.Batch.GetOrCreateTasksMapKey(group)
	thrIntakeRun(t, db, task,
		thrIntakeArticle(ids.root, 1, nil, task),
		thrIntakeArticle(ids.r1, 2, []string{ids.root}, task),
		thrIntakeArticle(ids.sib, 3, []string{ids.root}, task),
		thrIntakeArticle(ids.r2, 4, []string{ids.root, ids.r1}, task),
	)
	thrIntakeRun(t, db, task,
		thrIntakeArticle(ids.r3, 5, []string{ids.root, ids.r1, ids.r2}, task),
		thrIntakeArticle(ids.orphan, 6, []string{ids.foreign}, task),
		thrIntakeArticle(ids.toOrphan, 7, []string{ids.foreign, ids.orphan}, task),
		thrIntakeArticle(ids.root2, 8, nil, task),
	)
	thrIntakeRun(t, db, task,
		thrIntakeArticle(ids.trimmed, 9, []string{ids.root, ids.r3}, task),
		thrIntakeArticle(ids.self, 10, []string{ids.root2, ids.self}, task),
	)
}

// thrLazyState is what threading leaves in a group: threads rows, thread_cache rows (children
// in their stored order too) and reply_count per message-id.
type thrLazyState struct {
	rows   []thrRow
	cache  map[int64]thrCacheRow
	counts map[string]int
}

func thrLazySnapshot(t *testing.T, db *Database, group string, ids thrLazyIDs) thrLazyState {
	t.Helper()
	counts := make(map[string]int)
	for _, id := range ids.stored() {
		counts[id] = thrIntakeReplyCount(t, db, group, id)
	}
	return thrLazyState{rows: thrIntakeThreads(t, db, group), cache: thrIntakeCache(t, db, group), counts: counts}
}

func thrLazyWantSame(t *testing.T, what string, want, got thrLazyState) {
	t.Helper()
	if !reflect.DeepEqual(want.rows, got.rows) {
		t.Errorf("%s: threads rows differ from inline threading:\ninline: %v\n%s: %v", what, want.rows, what, got.rows)
	}
	if !reflect.DeepEqual(want.cache, got.cache) {
		t.Errorf("%s: thread_cache differs from inline threading:\ninline: %+v\n%s: %+v", what, want.cache, what, got.cache)
	}
	if !reflect.DeepEqual(want.counts, got.counts) {
		t.Errorf("%s: reply_count differs from inline threading:\ninline: %v\n%s: %v", what, want.counts, what, got.counts)
	}
}

// thrLazyInline is the reference: the fixture threaded inline by the batch writer.
func thrLazyInline(t *testing.T, ids thrLazyIDs) thrLazyState {
	t.Helper()
	db := fuBatchIsolatedDB(t)
	group := w0Name("thrlazy.inline")
	thrLazyIntake(t, db, group, ids)
	state := thrLazySnapshot(t, db, group, ids)
	if len(state.rows) != len(ids.stored()) {
		t.Fatalf("inline threading wrote %d threads rows, want %d: %v", len(state.rows), len(ids.stored()), state.rows)
	}
	return state
}

// thrLazyUnthreaded stores the fixture with DisableThreading (fetcher/importer -no-threading)
// and checks that nothing was threaded.
func thrLazyUnthreaded(t *testing.T, ids thrLazyIDs) (*Database, string) {
	t.Helper()
	db := fuBatchIsolatedDB(t)
	group := w0Name("thrlazy.pending")
	db.dbconfig.DisableThreading = true
	thrLazyIntake(t, db, group, ids)
	db.dbconfig.DisableThreading = false
	if rows := thrIntakeThreads(t, db, group); len(rows) != 0 {
		t.Fatalf("-no-threading intake wrote threads rows: %v", rows)
	}
	return db, group
}

// TestThrLazyThreadPendingMatchesInline: recover-db -thread-pending (ThreadPendingGroup) on a
// group a -no-threading intake filled threads it in chunks to exactly the state inline
// threading leaves, and a second run finds nothing left to do.
func TestThrLazyThreadPendingMatchesInline(t *testing.T) {
	ids := newThrLazyIDs()
	want := thrLazyInline(t, ids)
	db, group := thrLazyUnthreaded(t, ids)

	threaded, missing, err := db.ThreadPendingGroup(group, 4) // chunks 1-4, 5-8, 9-10
	if err != nil || missing {
		t.Fatalf("ThreadPendingGroup: threaded %d, missing %v, err %v", threaded, missing, err)
	}
	if threaded != int64(len(ids.stored())) {
		t.Errorf("ThreadPendingGroup threaded %d articles, want %d", threaded, len(ids.stored()))
	}
	thrLazyWantSame(t, "-thread-pending", want, thrLazySnapshot(t, db, group, ids))

	again, _, err := db.ThreadPendingGroup(group, 4)
	if err != nil || again != 0 {
		t.Errorf("second ThreadPendingGroup: threaded %d, err %v; want 0 and nil (threaded articles are never touched again)", again, err)
	}
	thrLazyWantSame(t, "-thread-pending twice", want, thrLazySnapshot(t, db, group, ids))
}

// TestThrLazyThreadPendingResumes: a run that stopped after its first chunk resumes at the
// first article without a threads row, with no stored mark, and ends in the inline state.
func TestThrLazyThreadPendingResumes(t *testing.T) {
	ids := newThrLazyIDs()
	want := thrLazyInline(t, ids)
	db, group := thrLazyUnthreaded(t, ids)

	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	n, _, err := db.threadPendingChunk(groupDB, 1, 3, LazyThreadDefaultChunk) // the run stops after this chunk
	groupDB.Return()
	if err != nil || n != 3 {
		t.Fatalf("first chunk: threaded %d, err %v; want 3", n, err)
	}
	if rows := thrIntakeThreads(t, db, group); len(rows) != 3 {
		t.Fatalf("after the first chunk: %d threads rows, want 3: %v", len(rows), rows)
	}

	rest, _, err := db.ThreadPendingGroup(group, 4)
	if err != nil || rest != int64(len(ids.stored())-3) {
		t.Fatalf("resumed run: threaded %d, err %v; want %d", rest, err, len(ids.stored())-3)
	}
	thrLazyWantSame(t, "resumed -thread-pending", want, thrLazySnapshot(t, db, group, ids))
}

// TestThrLazyChunkIsOneTransaction: when a write of a chunk fails, nothing of the chunk is
// left behind (no threads row without its cache row or reply count), and the next run threads
// the whole chunk.
func TestThrLazyChunkIsOneTransaction(t *testing.T) {
	ids := newThrLazyIDs()
	want := thrLazyInline(t, ids)
	db, group := thrLazyUnthreaded(t, ids)

	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	// The thread_cache UPDATE is the chunk's last-but-one write (after the threads rows and
	// the new roots' cache rows), so a failure there must roll those back too.
	if _, err := RetryableExec(groupDB.DB,
		"CREATE TRIGGER thr_lazy_block BEFORE UPDATE ON thread_cache BEGIN SELECT RAISE(ABORT, 'thr-lazy: thread_cache update blocked'); END"); err != nil {
		groupDB.Return()
		t.Fatalf("create trigger: %v", err)
	}
	groupDB.Return()

	threaded, _, err := db.ThreadPendingGroup(group, 100)
	if err == nil || !strings.Contains(err.Error(), "thread_cache update blocked") {
		t.Fatalf("ThreadPendingGroup with a blocked thread_cache update: threaded %d, err %v; want the injected abort", threaded, err)
	}
	if rows := thrIntakeThreads(t, db, group); len(rows) != 0 {
		t.Errorf("failed chunk left %d threads rows: %v", len(rows), rows)
	}
	if cache := thrIntakeCache(t, db, group); len(cache) != 0 {
		t.Errorf("failed chunk left %d thread_cache rows: %v", len(cache), cache)
	}
	if got := thrIntakeReplyCount(t, db, group, ids.root); got != 0 {
		t.Errorf("failed chunk left reply_count %d on the root", got)
	}

	groupDB, err = db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	_, err = RetryableExec(groupDB.DB, "DROP TRIGGER thr_lazy_block")
	groupDB.Return()
	if err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if _, _, err := db.ThreadPendingGroup(group, 100); err != nil {
		t.Fatalf("ThreadPendingGroup after dropping the trigger: %v", err)
	}
	thrLazyWantSame(t, "-thread-pending after a failed chunk", want, thrLazySnapshot(t, db, group, ids))
}

// TestThrLazyBatchWriterMode: with DBConfig.LazyThreadChunk the batch writer threads the
// group's backlog instead of each batch (here: every batch drains the queue, so the backlog is
// threaded after each one) and ends in the inline state.
func TestThrLazyBatchWriterMode(t *testing.T) {
	ids := newThrLazyIDs()
	want := thrLazyInline(t, ids)

	db := fuBatchIsolatedDB(t)
	db.dbconfig.LazyThreadChunk = 3
	group := w0Name("thrlazy.batch")
	thrLazyIntake(t, db, group, ids)
	thrLazyWantSame(t, "lazy batch writer", want, thrLazySnapshot(t, db, group, ids))
}

// TestThrLazyBatchWriterWaitsForChunk: while the group's queue is not empty, the lazy batch
// writer leaves a backlog smaller than a chunk alone and threads it once it reaches a chunk.
func TestThrLazyBatchWriterWaitsForChunk(t *testing.T) {
	ids := newThrLazyIDs()
	db, group := thrLazyUnthreaded(t, ids) // articles 1-10, none threaded
	db.dbconfig.LazyThreadChunk = 11

	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()
	db.Batch.lazyThreadBatch(groupDB, 10, false)
	if rows := thrIntakeThreads(t, db, group); len(rows) != 0 {
		t.Fatalf("backlog of 10 < chunk 11 with a non-empty queue: %d threads rows written, want none", len(rows))
	}
	db.dbconfig.LazyThreadChunk = 10
	db.Batch.lazyThreadBatch(groupDB, 10, false)
	if rows := thrIntakeThreads(t, db, group); len(rows) != len(ids.stored()) {
		t.Fatalf("backlog reached a chunk: %d threads rows, want %d", len(rows), len(ids.stored()))
	}
}

// TestThrLazyThreadPendingSkipsMissingGroup: a newsgroup without a database file is reported
// missing and not created.
func TestThrLazyThreadPendingSkipsMissingGroup(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	group := w0Name("thrlazy.missing")
	threaded, missing, err := db.ThreadPendingGroup(group, 0)
	if err != nil || !missing || threaded != 0 {
		t.Fatalf("ThreadPendingGroup on a group without a database: threaded %d, missing %v, err %v", threaded, missing, err)
	}
	if db.groupDBFileExists(group) {
		t.Errorf("ThreadPendingGroup created the database of '%s'", group)
	}
}

// thrLazyExec runs one statement on the group database of group.
func thrLazyExec(t *testing.T, db *Database, group, query string, args ...interface{}) {
	t.Helper()
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()
	if _, err := RetryableExec(groupDB.DB, query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// TestThrLazyReplyCountAfterRootExpiry (review r1 finding 1): expire-news deletes every threads
// row of a thread whose root expired, and the surviving replies keep their reply_count. When
// -thread-pending threads them again, B (a reply with one reply of its own) becomes a root
// with C under it: its reply_count must be 1, not the stale 1 plus a bump, also after a rerun.
func TestThrLazyReplyCountAfterRootExpiry(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	group := w0Name("thrlazy.expiry")
	task := db.Batch.GetOrCreateTasksMapKey(group)
	a, b, c := thrIntakeMsgID("a"), thrIntakeMsgID("b"), thrIntakeMsgID("c")
	thrIntakeRun(t, db, task,
		thrIntakeArticle(a, 1, nil, task),
		thrIntakeArticle(b, 2, []string{a}, task),
		thrIntakeArticle(c, 3, []string{a, b}, task),
	)
	numA, numB, numC := thrIntakeNum(t, db, group, a), thrIntakeNum(t, db, group, b), thrIntakeNum(t, db, group, c)
	if got := thrIntakeReplyCount(t, db, group, b); got != 1 {
		t.Fatalf("inline: reply_count of B = %d, want 1", got)
	}

	// What expire-news does when A expires (cmd/expire-news, deleteArticleBatch).
	thrLazyExec(t, db, group, "DELETE FROM articles WHERE article_num = ?", numA)
	thrLazyExec(t, db, group, "DELETE FROM threads WHERE root_article = ? OR child_article = ?", numA, numA)
	thrLazyExec(t, db, group, "DELETE FROM thread_cache WHERE thread_root = ?", numA)

	for run := 1; run <= 2; run++ {
		if _, _, err := db.ThreadPendingGroup(group, 0); err != nil {
			t.Fatalf("run %d: ThreadPendingGroup: %v", run, err)
		}
		wantRoot(t, db, group, numB, "B after its root expired")
		wantReply(t, db, group, numC, numB, numB, 1, "C under B")
		if got := thrIntakeReplyCount(t, db, group, b); got != 1 {
			t.Errorf("run %d: reply_count of B = %d, want 1 (its one reply C)", run, got)
		}
		if got := thrIntakeReplyCount(t, db, group, c); got != 0 {
			t.Errorf("run %d: reply_count of C = %d, want 0", run, got)
		}
	}
}

// TestThrLazyReferencesSplitLikeIntake (review r1 finding 2): the lazy threader splits the
// stored References header as intake does (every token, bare ones included), so the window of
// the nearest threadIntakeMaxRefs references holds the same tokens and the article lands where
// inline threading puts it. Here the parent is one token outside intake's window, behind a bare
// token: inline makes the reply a root, and so must -thread-pending.
func TestThrLazyReferencesSplitLikeIntake(t *testing.T) {
	parent := thrIntakeMsgID("parent")
	reply := thrIntakeMsgID("reply")
	refs := []string{parent}
	for i := 0; i < threadIntakeMaxRefs-1; i++ {
		refs = append(refs, thrIntakeMsgID("absent"))
	}
	refs = append(refs, "bare-token") // no angle brackets
	if len(refs) != threadIntakeMaxRefs+1 {
		t.Fatalf("fixture: %d references, want %d", len(refs), threadIntakeMaxRefs+1)
	}

	intake := func(db *Database, group string) {
		task := db.Batch.GetOrCreateTasksMapKey(group)
		thrIntakeRun(t, db, task, thrIntakeArticle(parent, 1, nil, task))
		thrIntakeRun(t, db, task, thrIntakeArticle(reply, 2, refs, task))
	}
	inlineDB := fuBatchIsolatedDB(t)
	inlineGroup := w0Name("thrlazy.refs.inline")
	intake(inlineDB, inlineGroup)
	replyNum := thrIntakeNum(t, inlineDB, inlineGroup, reply)
	wantRoot(t, inlineDB, inlineGroup, replyNum, "inline: parent outside the reference window")

	db := fuBatchIsolatedDB(t)
	group := w0Name("thrlazy.refs.pending")
	db.dbconfig.DisableThreading = true
	intake(db, group)
	db.dbconfig.DisableThreading = false
	if _, _, err := db.ThreadPendingGroup(group, 0); err != nil {
		t.Fatalf("ThreadPendingGroup: %v", err)
	}
	wantRoot(t, db, group, thrIntakeNum(t, db, group, reply), "-thread-pending: parent outside the reference window")
	if got := thrIntakeReplyCount(t, db, group, parent); got != 0 {
		t.Errorf("-thread-pending: reply_count of the parent = %d, want 0 as inline", got)
	}
}

// TestThrLazyCandidateKeepsReferenceWindow (review r2): a chunk holds at most
// threadIntakeMaxRefs references per article (the nearest ones, the only ones the placement
// rule reads), however long the stored header is, and threads as inline does: here the parent
// is exactly the threadIntakeMaxRefs-th nearest of 100 references, so the reply goes under it.
func TestThrLazyCandidateKeepsReferenceWindow(t *testing.T) {
	parent := thrIntakeMsgID("parent")
	reply := thrIntakeMsgID("reply")
	var refs []string
	for i := 0; i < 100-threadIntakeMaxRefs; i++ {
		refs = append(refs, thrIntakeMsgID("absent-far"))
	}
	refs = append(refs, parent)
	for i := 0; i < threadIntakeMaxRefs-1; i++ {
		refs = append(refs, "bare-"+strings.Repeat("x", i%3+1)) // bare tokens count too
	}
	if len(refs) != 100 {
		t.Fatalf("fixture: %d references, want 100", len(refs))
	}

	intake := func(db *Database, group string) {
		task := db.Batch.GetOrCreateTasksMapKey(group)
		thrIntakeRun(t, db, task, thrIntakeArticle(parent, 1, nil, task))
		thrIntakeRun(t, db, task, thrIntakeArticle(reply, 2, refs, task))
	}
	inlineDB := fuBatchIsolatedDB(t)
	inlineGroup := w0Name("thrlazy.window.inline")
	intake(inlineDB, inlineGroup)
	pNum := thrIntakeNum(t, inlineDB, inlineGroup, parent)
	wantReply(t, inlineDB, inlineGroup, thrIntakeNum(t, inlineDB, inlineGroup, reply), pNum, pNum, 1, "inline: parent at the edge of the window")

	db := fuBatchIsolatedDB(t)
	group := w0Name("thrlazy.window.pending")
	db.dbconfig.DisableThreading = true
	intake(db, group)
	db.dbconfig.DisableThreading = false

	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	tx, err := groupDB.DB.Begin()
	if err != nil {
		groupDB.Return()
		t.Fatalf("begin: %v", err)
	}
	candidates, err := db.threadPendingCandidates(tx, 1, 1<<40, LazyThreadDefaultChunk)
	if rbErr := tx.Rollback(); rbErr != nil {
		t.Errorf("rollback: %v", rbErr)
	}
	groupDB.Return()
	if err != nil {
		t.Fatalf("threadPendingCandidates: %v", err)
	}
	found := false
	for _, c := range candidates {
		if c.messageID != reply {
			continue
		}
		found = true
		if !reflect.DeepEqual(c.refs, refs[len(refs)-threadIntakeMaxRefs:]) {
			t.Errorf("candidate holds %d references %v, want the nearest %d: %v", len(c.refs), c.refs, threadIntakeMaxRefs, refs[len(refs)-threadIntakeMaxRefs:])
		}
	}
	if !found {
		t.Fatalf("threadPendingCandidates did not return the reply (%d candidates)", len(candidates))
	}

	if _, _, err := db.ThreadPendingGroup(group, 0); err != nil {
		t.Fatalf("ThreadPendingGroup: %v", err)
	}
	pNum = thrIntakeNum(t, db, group, parent)
	wantReply(t, db, group, thrIntakeNum(t, db, group, reply), pNum, pNum, 1, "-thread-pending: parent at the edge of the window")
	if got := thrIntakeReplyCount(t, db, group, parent); got != 1 {
		t.Errorf("-thread-pending: reply_count of the parent = %d, want 1", got)
	}
}

// TestThrLazyRefsDropOverlongToken (review lazy-thread-setting r1 finding 1): a reference token
// longer than a message-id can be (threadPendingMaxRefLen) is dropped, so a chunk keeps at most
// threadIntakeMaxRefs * threadPendingMaxRefLen bytes of references per article; a token of
// exactly the limit stays.
func TestThrLazyRefsDropOverlongToken(t *testing.T) {
	edge := "<" + strings.Repeat("e", threadPendingMaxRefLen-4) + "@x>"
	huge := "<" + strings.Repeat("h", 512*1024) + "@x>"
	got := threadPendingRefs("<a@x> " + huge + " " + edge + " <b@x>")
	want := []string{"<a@x>", edge, "<b@x>"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("threadPendingRefs kept %d tokens (lengths %v), want %v", len(got), thrLazyLens(got), thrLazyLens(want))
	}
}

func thrLazyLens(refs []string) []int {
	lens := make([]int, len(refs))
	for i, ref := range refs {
		lens[i] = len(ref)
	}
	return lens
}

// TestThrLazyUpperBoundLeavesRowsPending (review lazy-thread-setting r1 finding 2): the batch
// writer's pass threads only up to its batch's highest number; pending articles above the bound
// stay pending for a later pass, and an unbounded call (recover-db -thread-pending) takes them.
func TestThrLazyUpperBoundLeavesRowsPending(t *testing.T) {
	db, group := thrLazyUnthreaded(t, newThrLazyIDs()) // articles 1-10, none threaded
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()

	threaded, err := db.ThreadPendingArticles(groupDB, 0, 5, 3)
	if err != nil {
		t.Fatalf("ThreadPendingArticles up to 5: %v", err)
	}
	rows := thrIntakeThreads(t, db, group)
	for _, row := range rows {
		if row.child > 5 {
			t.Errorf("article %d above the bound 5 was threaded", row.child)
		}
	}
	if threaded != 5 || len(rows) != 5 {
		t.Fatalf("up to 5: threaded %d, %d threads rows, want 5 and 5: %v", threaded, len(rows), rows)
	}

	threaded, err = db.ThreadPendingArticles(groupDB, 0, 0, 3)
	if err != nil {
		t.Fatalf("ThreadPendingArticles unbounded: %v", err)
	}
	if rows := thrIntakeThreads(t, db, group); threaded != 5 || len(rows) != 10 {
		t.Errorf("unbounded: threaded %d, %d threads rows, want 5 and 10", threaded, len(rows))
	}
}

// thrLazyCandidates reads the pending candidates of group numbered lo..hi (at most limit) in a
// transaction that is rolled back.
func thrLazyCandidates(t *testing.T, db *Database, group string, lo, hi int64, limit int) []threadIntakeCandidate {
	t.Helper()
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer groupDB.Return()
	tx, err := groupDB.DB.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	candidates, err := db.threadPendingCandidates(tx, lo, hi, limit)
	if rbErr := tx.Rollback(); rbErr != nil {
		t.Errorf("rollback: %v", rbErr)
	}
	if err != nil {
		t.Fatalf("threadPendingCandidates: %v", err)
	}
	return candidates
}

// TestThrLazyChunkReadIsLimited (review lazy-thread-setting r2 finding 2): the read inside the
// chunk's transaction returns at most chunk rows even when more articles in the range are
// pending (as after expire-news removed a root's thread), and ThreadPendingArticles still
// threads them all, going on above the last article it read.
func TestThrLazyChunkReadIsLimited(t *testing.T) {
	db, group := thrLazyUnthreaded(t, newThrLazyIDs()) // articles 1-10, none threaded
	candidates := thrLazyCandidates(t, db, group, 1, 10, 3)
	if len(candidates) != 3 || candidates[0].articleNum != 1 || candidates[2].articleNum != 3 {
		t.Fatalf("read of 1-10 with limit 3: %d candidates %+v, want articles 1-3", len(candidates), candidates)
	}

	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	placed, last, err := db.threadPendingChunk(groupDB, 1, 10, 3)
	groupDB.Return()
	if err != nil || placed != 3 || last != 3 {
		t.Fatalf("chunk 1-10 limit 3: placed %d, last %d, err %v; want 3, 3", placed, last, err)
	}
	if rest, _, err := db.ThreadPendingGroup(group, 3); err != nil || rest != 7 {
		t.Fatalf("rest: threaded %d, err %v; want 7", rest, err)
	}
	if rows := thrIntakeThreads(t, db, group); len(rows) != 10 {
		t.Errorf("%d threads rows, want 10", len(rows))
	}
}

// TestThrLazyOversizedMessageIDNotKept (review lazy-thread-setting r2 finding 1): a pending
// article whose stored message_id is longer than threadPendingMaxRefLen reads with an empty id
// (a chunk never holds it), one of exactly the limit keeps its id, and both are threaded.
func TestThrLazyOversizedMessageIDNotKept(t *testing.T) {
	db, group := thrLazyUnthreaded(t, newThrLazyIDs()) // articles 1-10, none threaded
	edge := "<" + strings.Repeat("e", threadPendingMaxRefLen-4) + "@x>"
	huge := "<" + strings.Repeat("h", 512*1024) + "@x>"
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	for num, id := range map[int64]string{6: huge, 8: edge} {
		if _, err := RetryableExec(groupDB.DB, `UPDATE articles SET message_id = ? WHERE article_num = ?`, id, num); err != nil {
			groupDB.Return()
			t.Fatalf("set message_id of %d: %v", num, err)
		}
	}
	groupDB.Return()

	for _, c := range thrLazyCandidates(t, db, group, 1, 10, 10) {
		switch {
		case c.articleNum == 6 && c.messageID != "":
			t.Errorf("article 6: oversized message_id kept (%d bytes)", len(c.messageID))
		case c.articleNum == 8 && c.messageID != edge:
			t.Errorf("article 8: message_id of exactly %d bytes not kept (%d bytes)", threadPendingMaxRefLen, len(c.messageID))
		}
	}
	if threaded, _, err := db.ThreadPendingGroup(group, 0); err != nil || threaded != 10 {
		t.Fatalf("ThreadPendingGroup: threaded %d, err %v; want 10", threaded, err)
	}
}

// TestThrLazySubsecondDatesMatchInline (issues.md 14): Dates with a fraction of a second (the
// processor accepts them; articles.date_sent keeps whole seconds) leave the same threads and
// thread_cache rows inline and with -thread-pending. Two replies in one second are listed in
// article order, and a reference cycle in one second breaks at its lower-numbered article,
// although the later-numbered one carries the earlier fraction.
func TestThrLazySubsecondDatesMatchInline(t *testing.T) {
	root, c1, c2 := thrIntakeMsgID("sub-root"), thrIntakeMsgID("sub-c1"), thrIntakeMsgID("sub-c2")
	a, b := thrIntakeMsgID("sub-a"), thrIntakeMsgID("sub-b")
	intake := func(db *Database, group string) {
		task := db.Batch.GetOrCreateTasksMapKey(group)
		arts := []*models.Article{
			thrIntakeArticle(root, 1, nil, task),
			thrIntakeArticle(c1, 2, []string{root}, task),
			thrIntakeArticle(c2, 2, []string{root}, task),
			thrIntakeArticle(a, 3, []string{b}, task),
			thrIntakeArticle(b, 3, []string{a}, task),
		}
		// c1 and a at .900, c2 and b at .100 of their second.
		for i, ms := range []int{0, 900, 100, 900, 100} {
			arts[i].DateSent = arts[i].DateSent.Add(time.Duration(ms) * time.Millisecond)
		}
		thrIntakeRun(t, db, task, arts...) // numbered 1-5 in this order
	}

	inline := fuBatchIsolatedDB(t)
	inlineGroup := w0Name("thrsub.inline")
	intake(inline, inlineGroup)

	pending := fuBatchIsolatedDB(t)
	pendingGroup := w0Name("thrsub.pending")
	pending.dbconfig.DisableThreading = true
	intake(pending, pendingGroup)
	pending.dbconfig.DisableThreading = false
	if threaded, missing, err := pending.ThreadPendingGroup(pendingGroup, 0); err != nil || missing || threaded != 5 {
		t.Fatalf("ThreadPendingGroup: threaded %d, missing %v, err %v; want 5, false, nil", threaded, missing, err)
	}

	wantRows := []thrRow{
		{root: 1, parent: -1, child: 1, depth: 0},
		{root: 1, parent: 1, child: 2, depth: 1},
		{root: 1, parent: 1, child: 3, depth: 1},
		{root: 4, parent: -1, child: 4, depth: 0},
		{root: 4, parent: 4, child: 5, depth: 1},
	}
	for _, side := range []struct {
		what  string
		db    *Database
		group string
	}{{"inline", inline, inlineGroup}, {"-thread-pending", pending, pendingGroup}} {
		if got := thrIntakeThreads(t, side.db, side.group); !reflect.DeepEqual(got, wantRows) {
			t.Errorf("%s: threads rows %v, want %v", side.what, got, wantRows)
		}
		if got := thrIntakeCache(t, side.db, side.group)[1].childrenOrder; !reflect.DeepEqual(got, []int64{2, 3}) {
			t.Errorf("%s: thread_cache children of root 1 in order %v, want [2 3]", side.what, got)
		}
	}
	if want, got := thrIntakeCache(t, inline, inlineGroup), thrIntakeCache(t, pending, pendingGroup); !reflect.DeepEqual(want, got) {
		t.Errorf("thread_cache differs:\ninline: %+v\n-thread-pending: %+v", want, got)
	}
}
