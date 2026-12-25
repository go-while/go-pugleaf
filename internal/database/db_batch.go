package database

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// BatchInterval is the default batch wait: how long the oldest pending article of a group waits
// before orchestrator 1 writes the group's batch (DBConfig.BatchWait <= 0 uses it).
//
// A group's pending articles are written, each group on its own, when
//
//	(a) the group alone has maxDBbatch articles (orchestrator 2, checkThresholds),
//	(b) its oldest pending article has waited the batch wait (orchestrator 1, flushDueGroups),
//	(c) a commit-barrier waiter asked for that group (WaitCommitted -> requestFlush, orchestrator 1),
//	(d) the database shuts down (orchestrator 1 writes everything).
//
// No write is ever triggered by the total queued over all groups. MaxQueued only throttles
// the producers (the BatchDivider brake); the age rule (b) writes every group that holds
// articles within the batch wait, so a braked divider is always released.
//
// The age of a group is that of its oldest pending article, tracked per group, not per
// article: the articles left in the channel after a full batch (a) start a new batch wait, so
// they can wait up to about twice the batch wait.
var BatchInterval = 3 * time.Second

// minFlushInterval is orchestrator 1's tick: how often it looks for groups that are due.
const minFlushInterval = time.Second / 8

// MinDBbatch and MaxDBbatchCap bound DBConfig.MaxDBbatch, the articles of one group written in
// one batch. The cap keeps every statement built from a batch under SQLite's 32766 bound
// parameters (sqliteMaxVariables): the article-number SELECT binds one per article, the
// reply-count UPDATE three per parent (at most one parent per article); every other statement
// of the batch writer is prepared per row.
const (
	MinDBbatch    = 100
	MaxDBbatchCap = 10000
)

// MinQueued and MaxQueuedCap bound DBConfig.MaxQueued (NewSQ3batch clamps it).
const (
	MinQueued    = 16
	MaxQueuedCap = 100000
)

// sqliteMaxVariables is SQLITE_MAX_VARIABLE_NUMBER of the bundled SQLite (3.32 and later).
const sqliteMaxVariables = 32766

// batchChanBatches is how many batches (maxDBbatch articles each) a group's BATCHchan holds.
// BatchDivider is one goroutine for all groups and waits while a group's channel is full, so
// every other group waits behind it; with room for two batches the next batch fills while
// the writer drains the current one. The batch writer still drains at most maxDBbatch
// per batch, and MaxQueued still brakes the total over all groups.
const batchChanBatches = 2

// kick wakes the orchestrator waiting on ch without ever blocking the sender: ch has room for
// one wake-up, and a pending one already covers this one.
func kick(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Cache for placeholder strings to avoid rebuilding them repeatedly
var placeholderCache sync.Map // map[int]string

// DefaultShutDownCounter is how many consecutive idle checks (125ms apart) the orchestrators
// wait after db.StopChan is closed before they exit: about 2 seconds. Any work resets it.
const DefaultShutDownCounter = 16

// getPlaceholders returns a comma-separated string of SQL placeholders (?) for the given count
func (sq *SQ3batch) getPlaceholders(count int) string {
	if count <= 0 {
		return ""
	}

	if count == sq.maxDBbatch {
		if v, ok := placeholderCache.Load(count); ok {
			return v.(string)
		}
	}

	var s string

	if count == 1 {
		s = "?"
	} else {
		s = strings.Repeat("?, ", count-1) + "?"
	}

	if count == sq.maxDBbatch {
		placeholderCache.Store(count, s)
	}
	return s
}

// MsgIdTmpCacheItem represents a cached message ID item - matches processor definition
type MsgIdTmpCacheItem struct {
	MessageId    string
	ArtNum       int64
	RootArticle  int64 // Thread root article number (0 if this IS the root)
	IsThreadRoot bool  // True if this article is a thread root
}

// ThreadCacheBatch represents a staged thread cache initialization waiting for batch processing
type ThreadCacheBatch struct {
	Newsgroup  string
	ThreadRoot int64
	Article    *models.Article
}

type ProcessorInterface interface {
	//MsgIdExists(group *string, messageID string) bool
	// Add methods for history and cache operations
	// Add method for finding thread roots - matches proc_MsgIDtmpCache.go signature (updated to use pointer)
	//FindThreadRootInCache(groupName *string, refs []string) *MsgIdTmpCacheItem
	// Add method for checking if there is no more work in history
	CheckNoMoreWorkInHistory() bool
	// AddArticleToHistory records a committed article (message-id -> main-DB newsgroup ID and the
	// article number in that group; 0 = unknown) in the history index
	AddArticleToHistory(messageID string, groupID, articleNum int64)
	// Add method for force closing group databases
	ForceCloseGroupDB(groupsDB *GroupDB) error
}

// SetProcessor sets the threading processor callback interface
func (sq *SQ3batch) SetProcessor(proc ProcessorInterface) {
	sq.proc = proc
	if sq.maxDBbatch > MaxDBbatchCap {
		sq.maxDBbatch = MaxDBbatchCap
	}
}

type SQ3batch struct {
	db           *Database          // Reference to the main database
	proc         ProcessorInterface // processor interface for various callbacks
	orchestrator *BatchOrchestrator // Smart orchestrator for batch processing
	maxDBbatch   int                // limits db batches to avoid mem and sqlite limits
	maxDBthreads int                // limits number of concurrent db batch threads
	maxQueued    int                // limits number of queued articles for batch processing
	batchWait    time.Duration      // how long a group's oldest pending article waits (rule (b)); 0: BatchInterval
	retryGrace   time.Duration      // grace of the retry loops of processNewsgroupBatch; 0: batchShutdownGrace

	GMux               sync.RWMutex           // Mutex for TasksMap to ensure thread safety
	TasksMap           map[string]*BatchTasks // Map which holds newsgroup cron taskspointers
	TmpTasksChans      chan chan *BatchTasks  // holds temporary batchTasks channels
	TmpArticleSlices   chan []*models.Article // holds temporary article slices
	TmpStringSlices    chan []string          // holds temporary string slices for valuesClauses, messageIDs etc
	TmpInterfaceSlices chan []interface{}     // holds temporary interface slices for args in threading operations
	queued             int                    // articles routed into a BATCHchan and not yet batched (GMux); counted per article by BatchDivider
	LimitChan          chan struct{}          // limits number of concurrent db batch threads
	LPending           chan struct{}          // limits number of pending db batch threads

	// dividerChan carries captured articles to BatchDivider. It belongs to this SQ3batch
	// (it was a package global shared by every Database, OPS-1d).
	dividerChan     chan *models.Article
	captureDropOnce sync.Once // logs the first capture dropped after Shutdown
	negativeOnce    sync.Once // logs the first time queued went negative (A-db-9)
	// groupNames interns the newsgroup name pointers (GMux). It is never expired (one string
	// per group ever seen): a task that ExpireCache removed and that is created again carries
	// the same *string, so in-flight articles' NewsgroupsPtr, GroupDB.NewsgroupPtr and
	// ArticleNums keys stay valid across an expiry (A-db-5, A-db-2).
	groupNames map[string]*string

	// Commit barrier (db_batch_commit.go, A-tools-5b): per-group captured/settled/dropped
	// counters under the leaf lock commitMu, never expired (like groupNames). flushGroups
	// (commitMu) holds the groups a WaitCommitted caller asked for (rule (c)): StartOrch
	// writes exactly those groups at its next 125 ms tick instead of waiting for the batch wait.
	commitMu    sync.Mutex
	commits     map[string]*commitCounters
	flushGroups map[string]struct{}

	// Wake-up of orchestrator 2 (cap 1, sent without blocking by BatchDivider) when a group
	// holds a full batch or its BATCHchan is full: orchestrator 2 writes it now instead of
	// after its adaptive sleep (while the channel is full the divider, and every producer
	// behind it, waits).
	kickFull chan struct{}

	// testAfterInsertCommit, when set (tests only), runs in processOverviewBatch after the
	// insert transaction committed and before the article numbers are selected; an error it
	// returns takes the path of a failed SELECT (retry1 with the inserted rows remembered).
	testAfterInsertCommit func() error
}

type BatchTasks struct {
	Newsgroup *string

	// Single unified batch processing
	Mux             sync.RWMutex
	BATCHchan       chan *models.Article // Single channel for all batch items
	BATCHprocessing bool                 // Flag to indicate if batch processing is ongoing
	Expires         time.Time
	// pendingSince is when the oldest article now in BATCHchan was routed there (zero: none
	// known). BatchDivider sets it when it is zero, processNewsgroupBatch clears it once the
	// channel is empty after a drain or restarts it for what is left (rule (b) of BatchInterval).
	pendingSince time.Time
}

func NewSQ3batch(db *Database) *SQ3batch {
	if db.dbconfig.MaxDBbatch < MinDBbatch {
		db.dbconfig.MaxDBbatch = MinDBbatch // hardcoded lower limit
	} else if db.dbconfig.MaxDBbatch > MaxDBbatchCap {
		db.dbconfig.MaxDBbatch = MaxDBbatchCap // hardcoded upper limit
	}
	if db.dbconfig.MaxDBthreads < 1 {
		db.dbconfig.MaxDBthreads = 1 // hardcoded lower limit
	} else if db.dbconfig.MaxDBthreads > 256 {
		db.dbconfig.MaxDBthreads = 256 // hardcoded upper limit
	}
	if db.dbconfig.MaxQueued < MinQueued {
		db.dbconfig.MaxQueued = MinQueued // hardcoded lower limit
	} else if db.dbconfig.MaxQueued > MaxQueuedCap {
		db.dbconfig.MaxQueued = MaxQueuedCap // hardcoded upper limit
	}
	batchWait := db.dbconfig.BatchWait
	if batchWait <= 0 {
		batchWait = BatchInterval
	}
	batch := &SQ3batch{
		db:                 db,
		maxDBbatch:         db.dbconfig.MaxDBbatch,
		maxDBthreads:       db.dbconfig.MaxDBthreads,
		maxQueued:          db.dbconfig.MaxQueued,
		batchWait:          batchWait,
		TasksMap:           make(map[string]*BatchTasks, 128), // Initialize TasksMap
		TmpTasksChans:      make(chan chan *BatchTasks, 128),
		TmpArticleSlices:   make(chan []*models.Article, 128),
		TmpStringSlices:    make(chan []string, 128),
		TmpInterfaceSlices: make(chan []interface{}, 128),
		LimitChan:          make(chan struct{}, db.dbconfig.MaxDBthreads),
		LPending:           make(chan struct{}, 1),
		dividerChan:        make(chan *models.Article, 128),
		kickFull:           make(chan struct{}, 1),
		groupNames:         make(map[string]*string, 128),
	}
	batch.orchestrator = NewBatchOrchestrator(batch)
	return batch
}

// #1 Entry Point for capturing articles / overview data for batched processing
func (sq *SQ3batch) BatchCaptureOverviewForLater(newsgroupPtr *string, article *models.Article) {
	article.Mux.Lock()
	if !slices.Contains(article.NewsgroupsPtr, newsgroupPtr) {
		article.NewsgroupsPtr = append(article.NewsgroupsPtr, newsgroupPtr)
	}
	article.Mux.Unlock()
	article.ProcessQueue <- newsgroupPtr // Add to process queue for later processing
	// After Shutdown nobody reads dividerChan any more (BatchDivider returned): drop the
	// capture instead of parking this goroutine for good.
	select {
	case sq.dividerChan <- article:
	case <-sq.db.backgroundStop():
		sq.captureDropOnce.Do(func() {
			log.Printf("[BATCH] capture after Shutdown dropped")
		})
		cancelHistoryReservations([]*models.Article{article})
		sq.settleArticles(newsgroupPtr, []*models.Article{article}, true) // commit barrier: never stored
	}
}

// expireCacheEvery is how often ExpireCache looks for idle per-group batch state.
const expireCacheEvery = 15 * time.Second

// ExpireCache periodically removes idle per-group batch state from TasksMap (keeps memory
// bounded during scans). It returns when the Database's background stop channel is closed
// (Shutdown); a Database without one (tests) keeps it running.
func (sq *SQ3batch) ExpireCache() {
	stop := sq.db.backgroundStop()
	for {
		select {
		case <-stop:
			return
		case <-time.After(expireCacheEvery):
		}
		sq.expireIdleTasks(time.Now())
	}
}

// expireIdleTasks removes the tasks whose Expires is before now and that have no work: a task
// still processing or with articles in its BATCHchan is kept (A-db-5). A removed task that is
// needed again is created with the same interned name pointer (groupNames). It returns how
// many it removed.
func (sq *SQ3batch) expireIdleTasks(now time.Time) (expired int) {
	sq.GMux.Lock()
	defer sq.GMux.Unlock()
	for k, task := range sq.TasksMap {
		task.Mux.Lock()
		if task.BATCHprocessing || len(task.BATCHchan) > 0 || !task.Expires.Before(now) {
			task.Mux.Unlock()
			continue
		}
		delete(sq.TasksMap, k)
		task.Mux.Unlock()
		expired++
	}
	return expired
}

// internNewsgroupLocked returns the interned pointer of newsgroup, creating it on first use.
// The caller holds sq.GMux for writing.
func (sq *SQ3batch) internNewsgroupLocked(newsgroup string) *string {
	if ptr, ok := sq.groupNames[newsgroup]; ok {
		return ptr
	}
	if sq.groupNames == nil {
		sq.groupNames = make(map[string]*string)
	}
	ptr := &newsgroup
	sq.groupNames[newsgroup] = ptr
	return ptr
}

// GetNewsgroupPointer returns the interned pointer to the newsgroup name (the Newsgroup of its
// task in TasksMap): the same *string for the life of this SQ3batch, also after the task
// expired. A hit renews the task's expiry (A-db-5).
func (sq *SQ3batch) GetNewsgroupPointer(newsgroup string) *string {
	sq.GMux.RLock() // Lock the mutex to ensure thread safety
	if ptr, exists := sq.TasksMap[newsgroup]; exists {
		ptr.Mux.Lock()
		ptr.Expires = time.Now().Add(120 * time.Second)
		ptr.Mux.Unlock()
		sq.GMux.RUnlock()
		return ptr.Newsgroup
	}
	sq.GMux.RUnlock()
	// Create a new key and add it to the map
	sq.GMux.Lock()
	if ptr, exists := sq.TasksMap[newsgroup]; exists {
		sq.GMux.Unlock()
		return ptr.Newsgroup
	}
	batchTasks := &BatchTasks{
		Newsgroup: sq.internNewsgroupLocked(newsgroup),
		// BATCHchan will be created lazily on first enqueue to reduce memory during scan-only paths
		BATCHchan: nil,
		Expires:   time.Now().Add(120 * time.Second), // Set initial expiration time
	}
	sq.TasksMap[newsgroup] = batchTasks
	ptr := sq.TasksMap[newsgroup]
	sq.GMux.Unlock()
	return ptr.Newsgroup
}

// GetChan returns the channel for a specific newsgroup
func (sq *SQ3batch) GetChan(newsgroup *string) chan *models.Article {
	sq.GMux.RLock()
	defer sq.GMux.RUnlock()
	if ptr, exists := sq.TasksMap[*newsgroup]; exists {
		return ptr.BATCHchan
	}
	return nil
}

// GetOrCreateTasksMapKey returns a pointer to the BatchTasks for a specific newsgroup (a new
// task gets the interned name pointer, see GetNewsgroupPointer)
func (sq *SQ3batch) GetOrCreateTasksMapKey(newsgroup string) *BatchTasks {
	// Check if the group already exists in the map
	sq.GMux.RLock() // Lock the mutex to ensure thread safety
	if bt, exists := sq.TasksMap[newsgroup]; exists {
		sq.GMux.RUnlock()
		return bt // Return existing ptr
	}
	sq.GMux.RUnlock()
	// Create a new key and add it to the map
	sq.GMux.Lock()
	if batchTasks, exists := sq.TasksMap[newsgroup]; exists {
		sq.GMux.Unlock()
		return batchTasks
	}
	batchTasks := &BatchTasks{
		Newsgroup: sq.internNewsgroupLocked(newsgroup),
		// BATCHchan will be created lazily on first enqueue to reduce memory during scan-only paths
		BATCHchan: nil,
		Expires:   time.Now().Add(120 * time.Second), // Set initial expiration time
	}
	sq.TasksMap[newsgroup] = batchTasks
	sq.GMux.Unlock()
	return batchTasks
}

// shutdownLogInterval limits how often CheckNoMoreWorkInMaps logs the same kind of message
const shutdownLogInterval = 5 * time.Second

// logRateLimiter allows one log line per key per interval
type logRateLimiter struct {
	mux  sync.Mutex
	last map[string]time.Time
}

var shutdownLogLimiter = &logRateLimiter{last: make(map[string]time.Time)}

// allow reports whether a message of this kind may be logged now
func (l *logRateLimiter) allow(key string) bool {
	return l.allowAt(key, time.Now())
}

// allowAt is allow at the time now (explicit for the tests).
func (l *logRateLimiter) allowAt(key string, now time.Time) bool {
	l.mux.Lock()
	defer l.mux.Unlock()
	if last, ok := l.last[key]; ok && now.Sub(last) < shutdownLogInterval {
		return false
	}
	l.last[key] = now
	return true
}

// CheckNoMoreWorkInMaps checks if all batch channels are empty and not processing
func (sq *SQ3batch) CheckNoMoreWorkInMaps() bool {
	if len(sq.dividerChan) > 0 {
		return false
	}
	if sq.proc == nil {
		// tools without a processor (expire-news, history-rebuild, ...)
		if shutdownLogLimiter.allow("proc-not-set") {
			log.Printf("CheckNoMoreWorkInMaps sq.proc not set")
		}
		return true
	}
	if !sq.proc.CheckNoMoreWorkInHistory() {
		if shutdownLogLimiter.allow("history") {
			log.Printf("[CRON-SHUTDOWN] History still has work")
		}
		return false
	}
	// issues.md #6: a capture counted by NoteCaptured may still be on its way to a BATCHchan
	// (capture goroutine, BatchDivider) while every queue looks empty. Checked before the
	// tasks: a batch settles while BATCHprocessing is set and clears it only after its
	// history adds, so all settled plus no task processing means every history add is queued.
	if group, ok := sq.unsettledCapture(); ok {
		if shutdownLogLimiter.allow("captures") {
			log.Printf("[CRON-SHUTDOWN] Captured articles of '%s' not yet written", group)
		}
		return false
	}
	sq.GMux.RLock()         // Lock the mutex to ensure thread safety
	defer sq.GMux.RUnlock() // Ensure we unlock the mutex when done
	// Check if all maps are empty and not processing
	//log.Printf("[CRON-SHUTDOWN] do CheckNoMoreWorkInMaps...")

	// Iterate through all tasks to check channels
	for newsgroup, tasks := range sq.TasksMap {
		tasks.Mux.RLock()
		isEmpty := len(tasks.BATCHchan) == 0 && !tasks.BATCHprocessing
		batchChan, batchProc := len(tasks.BATCHchan), tasks.BATCHprocessing
		tasks.Mux.RUnlock()

		if !isEmpty {
			if shutdownLogLimiter.allow("groups") {
				log.Printf("[CRON-SHUTDOWN] Work remaining in group '%s': BATCH(chan:%d,proc:%v)",
					newsgroup, batchChan, batchProc)
			}
			return false // If any channel has work or is processing, return false
		}
	}

	//log.Printf("[CRON-SHUTDOWN] All clear! No more work!")
	return true
}

// unsettledCapture returns a group with an article counted by NoteCaptured whose batch has not
// been committed or dropped yet (commit barrier counters, db_batch_commit.go).
func (sq *SQ3batch) unsettledCapture() (string, bool) {
	sq.commitMu.Lock()
	defer sq.commitMu.Unlock()
	for group, c := range sq.commits {
		if c.settled < c.captured {
			return group, true
		}
	}
	return "", false
}

const LockLimitBlocking = true

func (sq *SQ3batch) LockLimitChan() bool {
	if !LockLimitBlocking {
		select {
		case sq.LimitChan <- struct{}{}:
			// Successfully locked
			return true
		default:
			// pass
		}
	} else {
		sq.LimitChan <- struct{}{}
		return true
	}
	return false
}

func (sq *SQ3batch) ReturnLimitChan() {
	<-sq.LimitChan
}

func (sq *SQ3batch) LockPending() bool {
	select {
	case sq.LPending <- struct{}{}:
		// Successfully locked
	default:
		return false
	}
	return true
}

func (sq *SQ3batch) ReturnPending() {
	<-sq.LPending
}

func (sq *SQ3batch) returnTmpTasksChan(tasksChan chan *BatchTasks) {
	select {
	case sq.TmpTasksChans <- tasksChan:
		// Successfully returned to pool
	default:
		// Pool is full, discard the channel
	}
}

func (sq *SQ3batch) getOrCreateTmpTasksChan() (tasksChan chan *BatchTasks) {
	select {
	case tasksChan = <-sq.TmpTasksChans:
		return tasksChan
	default:
		return make(chan *BatchTasks, 128)
	}
}

// processAllPendingBatches processes all pending batches in the correct sequential order
func (sq *SQ3batch) processAllPendingBatches(wgProcessAllBatches *sync.WaitGroup, limit int) (moreWork bool) {
	if !sq.LockPending() {
		log.Printf("[BATCH] processAllPendingBatches: LockPending failed")
		return
	}
	defer sq.ReturnPending()

	// Get a snapshot of tasks to avoid holding the lock too long
	//log.Printf("[BATCH-DEBUG] processAllPendingBatches: acquiring GMux.RLock to get tasks snapshot")
	sq.GMux.RLock()
	tasksToProcess := sq.getOrCreateTmpTasksChan()
	defer sq.returnTmpTasksChan(tasksToProcess)
	queued := 0
fill:
	for _, task := range sq.TasksMap {
		task.Mux.RLock()
		if task.BATCHchan == nil || task.BATCHprocessing {
			task.Mux.RUnlock()
			continue
		}
		task.Mux.RUnlock()
		if len(task.BATCHchan) > 0 && len(task.BATCHchan) <= limit {
			select {
			case tasksToProcess <- task: // Send the task to the channel
			default:
				moreWork = true
				break fill
			}
		}
		queued += len(task.BATCHchan)
	}
	sq.GMux.RUnlock()
	if len(tasksToProcess) == 0 {
		return
	}

	//log.Printf("[BATCH-DEBUG] processAllPendingBatches: released GMux.RLock, found %d tasks with work (%d total queued items)", len(tasksToProcess), queuedItems)

	//start := time.Now()

	log.Printf("[BATCH] processAllPendingBatches! %d newsgroups toProcess: total %d articles queued", len(tasksToProcess), queued)
	sq.runPendingTasks(tasksToProcess, wgProcessAllBatches)
	return
}

// runPendingTasks writes the batch of every task in tasksToProcess (skipping empty and busy
// ones), at most maxDBthreads at once, and returns when they are done. The caller holds LPending.
func (sq *SQ3batch) runPendingTasks(tasksToProcess chan *BatchTasks, wgProcessAllBatches *sync.WaitGroup) {
	//doWork:
	//log.Printf("[BATCH-DEBUG] processAllPendingBatches: entering doWork loop, toProcess=%d", toProcess)
	//startLoop := time.Now() // Reset start time for each iteration
process:
	for {
		select {
		default:
			// No more tasks
			break process
		case task := <-tasksToProcess:
			if len(task.BATCHchan) == 0 {
				//log.Printf("[BATCH-DEBUG] processAllPendingBatches: task '%s' has empty channel, marking as done", *task.Newsgroup)
				continue process
			}

			// Check if this newsgroup is already processing
			//log.Printf("[BATCH-DEBUG] processAllPendingBatches: checking if task '%s' is already processing", *task.Newsgroup)
			task.Mux.Lock()
			if task.BATCHprocessing {
				task.Mux.Unlock()
				//log.Printf("[BATCH-DEBUG] processAllPendingBatches: task '%s' already processing, skipping", *task.Newsgroup)
				continue process
			}
			//log.Printf("[BATCH-DEBUG] processAllPendingBatches: setting task '%s' processing flag to true", *task.Newsgroup)
			task.BATCHprocessing = true
			task.Mux.Unlock()

			if !sq.LockLimitChan() {
				//log.Printf("[BATCH-DEBUG] processAllPendingBatches: LimitChan acquisition failed for task '%s', resetting processing flag", *task.Newsgroup)
				task.Mux.Lock()
				task.BATCHprocessing = false
				task.Mux.Unlock()
				time.Sleep(100 * time.Millisecond)
				continue process
			}

			//log.Printf("[BATCH-DEBUG] processAllPendingBatches: LimitChan acquired for task '%s', launching goroutine", *task.Newsgroup)
			wgProcessAllBatches.Add(1)

			go func(task *BatchTasks, wgProcessAllBatches *sync.WaitGroup) {
				defer wgProcessAllBatches.Done()
				//log.Printf("[BATCH] RUN processAllPendingBatches: processNewsgroupBatch task='%s'", *task.Newsgroup)
				gostart := time.Now()
				sq.processNewsgroupBatch(task)
				log.Printf("[BATCH] END processAllPendingBatches: processNewsgroupBatch task='%s' took %v", *task.Newsgroup, time.Since(gostart))
			}(task, wgProcessAllBatches) // Pass the task and wait group
		}
	} // end for tasksToProcess
	//log.Printf("[BATCH] processAllPendingBatches: launched %d goroutines, remaining tasks %d / %d, done %d", launched, len(tasksToProcess)-toProcess, len(tasksToProcess), len(doneProcessing))
	wgProcessAllBatches.Wait() // Wait for all goroutines to finish
}

// groupFlushDue reports whether orchestrator 1 writes a group's pending articles now (rules
// (b) and (c) of BatchInterval): the group has pending articles and a commit-barrier waiter
// asked for it, or its oldest pending article (since) has waited wait at now. A zero since
// with pending articles counts as due: the age is unknown (BatchDivider sets it around every
// send, so this is at most a moment), and an unknown age must never strand the articles.
// The total queued over all groups plays no part.
func groupFlushDue(pending int, since, now time.Time, wait time.Duration, requested bool) bool {
	if pending <= 0 {
		return false
	}
	if requested || since.IsZero() {
		return true
	}
	return now.Sub(since) >= wait
}

// dueGroups returns the tasks that orchestrator 1 writes at now: every group not being written
// whose groupFlushDue holds, with requested the groups commit-barrier waiters asked for.
func (sq *SQ3batch) dueGroups(now time.Time, requested map[string]struct{}) []*BatchTasks {
	var due []*BatchTasks
	sq.GMux.RLock()
	defer sq.GMux.RUnlock()
	for name, task := range sq.TasksMap {
		_, req := requested[name]
		task.Mux.RLock()
		ok := !task.BATCHprocessing && groupFlushDue(len(task.BATCHchan), task.pendingSince, now, sq.groupWait(), req)
		task.Mux.RUnlock()
		if ok {
			due = append(due, task)
		}
	}
	return due
}

// groupWait is the batch wait of rule (b): DBConfig.BatchWait, or BatchInterval when unset.
func (sq *SQ3batch) groupWait() time.Duration {
	if sq.batchWait > 0 {
		return sq.batchWait
	}
	return BatchInterval
}

// flushDueGroups is orchestrator 1's tick outside shutdown: it takes the groups requested by
// commit-barrier waiters and writes every group that is due (dueGroups), each on its own, and
// returns how many groups it handed to the writer. Groups that are not due stay pending,
// however many articles are queued over all groups.
func (sq *SQ3batch) flushDueGroups(wg *sync.WaitGroup, now time.Time) int {
	requested := sq.takeFlushRequests()
	due := sq.dueGroups(now, requested)
	if len(due) == 0 {
		return 0
	}
	if !sq.LockPending() {
		log.Printf("[BATCH] flushDueGroups: LockPending failed")
		return 0 // a waiter asks again at its next tick, the age rule holds on
	}
	defer sq.ReturnPending()
	tasksToProcess := make(chan *BatchTasks, len(due))
	for _, task := range due {
		tasksToProcess <- task
	}
	log.Printf("[BATCH] flushDueGroups: %d newsgroups due (%d requested)", len(due), len(requested))
	sq.runPendingTasks(tasksToProcess, wg)
	return len(due)
}

func (sq *SQ3batch) returnModelsArticleSlice(batches []*models.Article) {
	for i := range batches {
		batches[i] = nil
	}
	select {
	case sq.TmpArticleSlices <- batches:
	default:
		log.Printf("[BATCH] returnModelsArticleSlice: TmpArticleSlices full, discarding slice of len %d", len(batches))
	}
}

func (sq *SQ3batch) getOrCreateModelsArticleSlice() []*models.Article {
	select {
	case retchan := <-sq.TmpArticleSlices:
		return retchan
	default:
	}
	return make([]*models.Article, 0, sq.maxDBbatch)
}

func (sq *SQ3batch) getOrCreateStringSlice() []string {
	select {
	case retslice := <-sq.TmpStringSlices:
		return retslice
	default:
	}
	return make([]string, 0, sq.maxDBbatch)
}

func (sq *SQ3batch) returnStringSlice(slice []string) {
	// Clear the slice contents
	for i := range slice {
		slice[i] = ""
	}
	slice = slice[:0]
	select {
	case sq.TmpStringSlices <- slice:
	default:
		// Pool is full, discard the slice
	}
}

func (sq *SQ3batch) returnInterfaceSlice(slice []interface{}) {
	// Clear the slice contents
	for i := range slice {
		slice[i] = nil
	}
	slice = slice[:0]
	select {
	case sq.TmpInterfaceSlices <- slice:
	default:
		// Pool is full, discard the slice
	}
}

func (sq *SQ3batch) getOrCreateInterfaceSlice() []interface{} {
	select {
	case retslice := <-sq.TmpInterfaceSlices:
		return retslice
	default:
	}
	return make([]interface{}, 0, sq.maxDBbatch*3) // up to 3x for reply count updates
}

// query_updateNewsgroupsStats adds a batch's newly inserted articles to an existing newsgroups
// row. It never inserts: a row created here would have a NULL hierarchy (A-db-1) and would
// resurrect deleted or unknown groups (SEC-2). Arguments: inserted count, max article number
// (twice, for last_article), max article number (twice, for high_water), the latest article
// date as "2006-01-02 15:04:05" (three times; "" keeps updated_at, and an older date never
// moves it backwards, A-db-4, except on the group's first articles: a new row's updated_at is
// its creation time, which an import of older articles must replace), newsgroup name. last_article and high_water only ever grow: a
// smaller batch maximum never lowers them. SQLite evaluates every SET expression against the
// row as it was before the UPDATE, so the CASEs compare with the stored values.
const query_updateNewsgroupsStats = `
				UPDATE newsgroups SET
					message_count = COALESCE(message_count, 0) + ?,
					last_article = CASE WHEN ? > COALESCE(last_article, 0) THEN ? ELSE last_article END,
					high_water = CASE WHEN ? > COALESCE(high_water, 0) THEN ? ELSE high_water END,
					updated_at = CASE WHEN ? = '' THEN updated_at
					                  WHEN updated_at IS NULL OR COALESCE(message_count, 0) = 0 OR ? > updated_at THEN ? ELSE updated_at END
				WHERE name = ?`

// batchGroupDBAttempts is how often processNewsgroupBatch opens a group database that
// fails to initialize before it drops the drained articles.
const batchGroupDBAttempts = 8

// batchStatsRetryEvery is the pause between two rounds of the newsgroup stats update
// while the main database is busy.
const batchStatsRetryEvery = 5 * time.Second

// batchShutdownGrace is how much wall-clock time a retry loop of the batch writer gets
// after shutdown has begun before it abandons its batch. Every tool closes StopChan,
// waits for db.WG and only then closes the databases; processNewsgroupBatch runs inside
// db.WG (StartOrch -> processAllPendingBatches), so a loop that keeps retrying here
// blocks db.WG.Wait() and the process has to be killed.
//
// It is wall-clock on purpose: counting attempts or rounds hides how long each attempt
// takes. One GetGroupDB attempt can sit in its own 60s wait, and one stats round runs a
// RetryableTransactionExec that retries busy errors for GetSQLiteMaxRetryWait (5 minutes
// by default, more when a tool raised it) before it returns.
const batchShutdownGrace = 2 * time.Minute

// retryShutdownGrace returns how long the retry loops of processNewsgroupBatch may keep going
// once shutdown has begun. It comes from a field so a test can pass a short grace instead of
// waiting out batchShutdownGrace, the same reason updateNewsgroupStatsWithRetry takes it as a
// parameter. The zero value means the default, so every SQ3batch that does not set it - every
// one in production - keeps batchShutdownGrace.
func (sq *SQ3batch) retryShutdownGrace() time.Duration {
	if sq.retryGrace > 0 {
		return sq.retryGrace
	}
	return batchShutdownGrace
}

// batchShutdownClock bounds one retry loop once shutdown has begun. The zero value has
// not started; the clock starts on the first check that reports shutdown, so a loop that
// began while the database was live keeps its full grace.
type batchShutdownClock struct {
	grace    time.Duration
	deadline time.Time
}

// expired reports whether the loop must stop now. While isShutdown is nil or reports a
// live database it never expires, which keeps the unbounded retry the batch writer needs
// in normal operation.
func (c *batchShutdownClock) expired(isShutdown func() bool) bool {
	if isShutdown == nil || !isShutdown() {
		return false
	}
	if c.deadline.IsZero() {
		c.deadline = time.Now().Add(c.grace)
		return false
	}
	return !time.Now().Before(c.deadline)
}

// batchGroupDBRetry decides whether processNewsgroupBatch tries GetGroupDB again after
// err on attempt (0-based), and how long it waits first:
//   - errGroupDBClosed: never, the group databases are shut down.
//   - errGroupDBInitTimeout: every second without a limit, the initialization of that
//     group is still running and the articles are only held in memory.
//   - SQLITE_BUSY/LOCKED: every second without a limit, another process holds the file
//     (e.g. converts its page size).
//   - anything else: min(2^attempt s, 30 s), for batchGroupDBAttempts attempts.
func batchGroupDBRetry(err error, attempt int) (retry bool, delay time.Duration) {
	switch {
	case err == nil:
		return false, 0
	case errors.Is(err, errGroupDBClosed):
		return false, 0
	case errors.Is(err, errGroupDBInitTimeout), isSQLiteBusy(err):
		return true, time.Second
	}
	if attempt >= batchGroupDBAttempts-1 {
		return false, 0
	}
	delay = time.Duration(1<<uint(attempt)) * time.Second
	if delay > 30*time.Second {
		delay = 30 * time.Second
	}
	return true, delay
}

// getBatchGroupDB opens the group database for a batch that is already drained out of
// BATCHchan. It returns an error only once batchGroupDBRetry gives up, or once the grace from
// sq.retryShutdownGrace() (batchShutdownGrace in production) has passed since shutdown began:
// this loop runs inside db.WG, which every tool waits for before it closes the databases, so a
// wedged initialization must not pin the process. giveUp, when set, is called with the first
// and the last error before the error is returned; the two call sites word the consequence
// differently.
func (sq *SQ3batch) getBatchGroupDB(newsgroup *string, articles int, giveUp func(firstErr, lastErr error)) (*GroupDB, error) {
	var firstErr error
	clock := batchShutdownClock{grace: sq.retryShutdownGrace()}
	for attempt := 0; ; attempt++ {
		groupDB, err := sq.db.GetGroupDB(*newsgroup)
		if err == nil {
			return groupDB, nil
		}
		if firstErr == nil {
			firstErr = err
		}
		retry, delay := batchGroupDBRetry(err, attempt)
		if retry && clock.expired(sq.db.IsDBshutdown) {
			log.Printf("[BATCH] group database '%s' still unavailable %v into shutdown, giving up: %v",
				*newsgroup, clock.grace, err)
			retry = false
		}
		if !retry {
			if giveUp != nil {
				giveUp(firstErr, err)
			}
			return nil, err
		}
		if attempt == 0 || (attempt+1)%100 == 0 {
			log.Printf("[BATCH] waiting for group database '%s' holding %d articles (attempt %d, retry in %v): %v",
				*newsgroup, articles, attempt+1, delay, err)
		}
		time.Sleep(delay)
	}
}

// forceCloseGroupDB returns the worker and closes the group database handle after a
// failed batch phase. It goes through the processor when one is set: sq.proc stays nil
// until SetProcessor runs (tools and tests drive the batch writer without a processor),
// and calling through the nil interface would panic in a path that is now entered more
// often than before.
func (sq *SQ3batch) forceCloseGroupDB(groupDB *GroupDB) {
	if groupDB == nil {
		return
	}
	var err error
	if sq.proc != nil {
		err = sq.proc.ForceCloseGroupDB(groupDB)
	} else {
		err = sq.db.ForceCloseGroupDB(groupDB)
	}
	if err != nil {
		log.Printf("[BATCH] ForceCloseGroupDB '%s': %v", groupDB.Newsgroup, err)
	}
}

// updateNewsgroupStatsWithRetry repeats exec while it fails with a busy/locked SQLite
// error, waiting every between rounds. The articles are already committed to the group
// database at this point, so giving up would lose the message_count/last_article
// increment for good (F17). Any other error is returned at once, as before.
//
// isShutdown, when set, bounds the retry to grace wall-clock time once shutdown has
// begun. The caller runs inside db.WG and every tool closes StopChan, waits for db.WG
// and only then closes the databases, so an unbounded retry here would keep a process
// that hit a long-held write lock on the main database alive for good. grace is a
// parameter so the test can use a short one; the caller passes the grace from
// sq.retryShutdownGrace() (batchShutdownGrace in production).
func updateNewsgroupStatsWithRetry(exec func() error, every time.Duration, what string, isShutdown func() bool, grace time.Duration) error {
	clock := batchShutdownClock{grace: grace}
	for round := 1; ; round++ {
		err := exec()
		if err == nil || !isRetryableSQLiteError(err) {
			return err
		}
		if clock.expired(isShutdown) {
			log.Printf("[BATCH] newsgroup stats for %s still busy %v into shutdown, giving up (counters miss this batch): %v",
				what, grace, err)
			return err
		}
		if round == 1 || round%100 == 0 {
			log.Printf("[BATCH] newsgroup stats still busy for %s (round %d, retry in %v): %v", what, round, every, err)
		}
		time.Sleep(every)
	}
}

func cancelHistoryReservations(articles []*models.Article) {
	for _, article := range articles {
		if article == nil {
			continue
		}
		article.Mux.Lock()
		slot := article.HistoryReservation
		article.HistoryReservation = nil
		article.Mux.Unlock()
		slot.Cancel()
	}
}

// processNewsgroupBatch processes a single newsgroup's batch in the correct sequential order:
// 1. Complete article insertion (unified overview + article data)
// 2. Threading processing (relationships)
// 3. History, msgid cache and newsgroup stats updates
func (sq *SQ3batch) processNewsgroupBatch(task *BatchTasks) {
	startTime := time.Now()
	task.Mux.Lock()
	task.Expires = time.Now().Add(120 * time.Second) // extend expiration time
	task.Mux.Unlock()
	defer func(task *BatchTasks, startTime time.Time) {
		task.Mux.Lock()
		task.BATCHprocessing = false
		task.Expires = time.Now().Add(120 * time.Second) // extend expiration time
		task.Mux.Unlock()
		//totalDuration := time.Since(startTime)
		//log.Printf("[BATCH] processNewsgroupBatch newsgroup '%s' took %v: now Return LimitChan", *task.Newsgroup, totalDuration)
		sq.ReturnLimitChan()
		//log.Printf("[BATCH] processNewsgroupBatch newsgroup '%s' returned LimitChan", *task.Newsgroup)
	}(task, startTime)

	// Collect all batches for this newsgroup
	batches := sq.getOrCreateModelsArticleSlice()
	defer sq.returnModelsArticleSlice(batches)
	// Drain the channel
drainChannel:
	for len(batches) < sq.maxDBbatch {
		select {
		case article := <-task.BATCHchan:
			batches = append(batches, article)
		default:
			break drainChannel // Channel empty
		}
	}
	// rule (b): an empty channel has no age; what is left after a full batch (or arrived during
	// the drain) starts a new batch wait now
	task.Mux.Lock()
	if len(task.BATCHchan) == 0 {
		task.pendingSince = time.Time{}
	} else {
		task.pendingSince = time.Now()
	}
	task.Mux.Unlock()

	if len(batches) == 0 {
		return
	}
	defer func(batched int) {
		sq.GMux.Lock()
		sq.queued -= batched
		queued := sq.queued
		sq.GMux.Unlock()
		if queued < 0 {
			// BatchDivider counts every article before it enters a BATCHchan, so this
			// means something put articles there without counting them (A-db-9).
			sq.negativeOnce.Do(func() {
				log.Printf("[BATCH] WARNING: queued counter went negative (%d) after a batch of %d for '%s'", queued, batched, *task.Newsgroup)
			})
		}
	}(len(batches))
	log.Printf("[BATCH] processNewsgroupBatch: ng: '%s' with %d articles (more queued: %d)", *task.Newsgroup, len(batches), len(task.BATCHchan))

	// The retry1 loop below is unbounded while the database is live (an insert that keeps
	// failing, e.g. a full filesystem, must not lose the drained articles), but it runs
	// inside db.WG: once shutdown has begun it gets sq.retryShutdownGrace()
	// (batchShutdownGrace in production) and then drops the
	// batch, so db.WG.Wait() cannot block on it.
	insertGrace := sq.retryShutdownGrace()
	insertClock := batchShutdownClock{grace: insertGrace}
	insertAttempts := 0
	// inserted collects the articles whose row PHASE 1 actually inserted (A-db-3). It lives
	// outside retry1, so a retry after a commit whose follow-up SELECT failed still knows
	// which rows it inserted: their INSERT OR IGNORE is a no-op the second time.
	inserted := make(map[*models.Article]struct{}, len(batches))
retry1:
	// Get database connection for this newsgroup. The articles are already drained out
	// of BATCHchan, so giving up here loses them: wait while the group database is only
	// still initializing and drop them only after batchGroupDBRetry gives up (F16).
	groupDB, err := sq.getBatchGroupDB(task.Newsgroup, len(batches), func(firstErr, lastErr error) {
		if firstErr != nil && firstErr != lastErr {
			log.Printf("[BATCH] dropping %d articles for '%s' (first %s): %v", len(batches), *task.Newsgroup, firstErr, lastErr)
			return
		}
		log.Printf("[BATCH] dropping %d articles for '%s': %v", len(batches), *task.Newsgroup, lastErr)
	})
	if err != nil {
		cancelHistoryReservations(batches)
		sq.settleArticles(task.Newsgroup, batches, true) // commit barrier: dropped
		return
	}

	// PHASE 1: Insert complete articles (overview + article data unified) and set article numbers directly on batches
	if err := sq.batchInsertOverviews(*task.Newsgroup, batches, groupDB, task.Newsgroup, inserted); err != nil {
		if groupDB != nil {
			sq.forceCloseGroupDB(groupDB)
			log.Printf("[BATCH] processNewsgroupBatch Failed1 to process batch for group '%s': %v groupDB='%#v'", *task.Newsgroup, err, groupDB)
			groupDB = nil
		}
		insertAttempts++
		if insertClock.expired(sq.db.IsDBshutdown) {
			log.Printf("[BATCH] dropping %d articles for '%s': insert still failing %v into shutdown (%d attempts): %v",
				len(batches), *task.Newsgroup, insertGrace, insertAttempts, err)
			cancelHistoryReservations(batches)
			sq.settleArticles(task.Newsgroup, batches, true) // commit barrier: dropped
			return
		}
		time.Sleep(time.Second)
		goto retry1
	}
	// The batch is committed (inserted or ignored as stored duplicates): release the waiters
	// of the commit barrier before the threading and stats phases.
	sq.settleArticles(task.Newsgroup, batches, false)

	// Compute max article number for newsgroup stats. Only inserted articles got a number;
	// ignored duplicates (message-id already in the group, or twice in this batch) keep 0.
	var maxArticleNum int64 = 0
	duplicates := 0
	for _, article := range batches {
		if article == nil {
			continue
		}
		if _, ok := inserted[article]; !ok {
			duplicates++
		}
		article.Mux.RLock()
		if article.ArticleNums[task.Newsgroup] > maxArticleNum {
			maxArticleNum = article.ArticleNums[task.Newsgroup]
		}
		article.Mux.RUnlock()
	}
	if duplicates > 0 {
		log.Printf("[OVB-BATCH] group '%s': %d duplicate message-ids ignored", *task.Newsgroup, duplicates)
	}

	// PHASE 2: Process threading for all articles (reusing the same DB connection)
	//log.Printf("[BATCH] processNewsgroupBatch Starting threading phase for %d articles in group '%s'", len(batches), *task.Newsgroup)
	//start := time.Now()
	// There is no retry loop here, by decision (E6). batchProcessThreading logs the failures of
	// its own phases (the threads rows, the thread caches, the reply counts) and returns nil on
	// every path, so the retry2 loop this line used to carry
	// - its own shutdown clock, its attempt counter and a group database reacquire - could
	// never be entered, and the "committed without threading/history/stats (rebuild needed)"
	// it logged promised a state that cannot occur: control falls straight through into
	// PHASE 3, so the history adds and the newsgroup stats update below both still run and a
	// threading failure costs only threading.
	//
	// Keeping that swallow is deliberate: threading is derived data a rescan rebuilds, while
	// propagating the failure would retry and eventually abandon a batch whose articles are
	// already committed, throwing away the history entries and counters that do succeed. The
	// error is still checked, so the day batchProcessThreading starts propagating shows up in
	// the log instead of being dropped on the floor - and that is the day this call site needs
	// a bounded loop like retry1's, with the test retry1 has.
	insertTook := time.Since(startTime)
	if sq.db.dbconfig.DisableThreading {
		// Standalone NNTP server: nothing reads the threading tables (DBConfig.DisableThreading).
	} else if sq.db.dbconfig.LazyThreadChunk > 0 {
		// Lazy threading (thread_lazy.go): the group's backlog is threaded in chunks.
		sq.lazyThreadBatch(groupDB, maxArticleNum, len(task.BATCHchan) == 0)
	} else if err := sq.batchProcessThreading(task.Newsgroup, batches, groupDB); err != nil {
		// Deliberately promises only what is guaranteed: the article rows, their history
		// entries and the newsgroup counters do survive, but the threading phase also writes
		// articles.reply_count (batchUpdateReplyCounts) and NOTHING recomputes that column -
		// no rescan path touches it - so a parent's reply count can stay stale for good.
		log.Printf("[BATCH] threading failed for %d articles in '%s' (the article rows, their history entries and the newsgroup counters are unaffected; a rescan rebuilds threads, but parent reply_count is not rebuilt): %v",
			len(batches), *task.Newsgroup, err)
	}
	threadingTook := time.Since(startTime) - insertTook
	defer groupDB.Return()
	//threadingDuration := time.Since(start)
	//log.Printf("[BATCH] processNewsgroupBatch Completed threading phase for group '%s' in %v", *task.Newsgroup, threadingDuration)

	// PHASE 3: Handle history and processor cache updates
	//log.Printf("[BATCH] processNewsgroupBatch Starting history/cache updates for %d articles in group '%s'", len(batches), *task.Newsgroup)
	//start = time.Now()
	// The articles are committed and numbered now: record them in the history index.
	// The group's main-DB ID is resolved once per batch.
	// GetIntakeGroup scans NULL-safe, so a row with a NULL hierarchy still resolves (INT-6).
	var historyGroupID int64
	historyOK := false
	if sq.proc != nil {
		if ng, ngErr := sq.db.GetIntakeGroup(*task.Newsgroup); ngErr != nil || ng == nil {
			log.Printf("[BATCH] processNewsgroupBatch cannot resolve newsgroup ID for '%s', skipping history adds for %d articles: %v", *task.Newsgroup, len(batches), ngErr)
		} else {
			historyGroupID = ng.ID
			historyOK = true
		}
	}
	var latestDate time.Time
	// Outgoing transit feed (plan nntp-peering, slice feed-queue): one atomic load per
	// batch, nil unless a server runs an outgoing feed. The snapshots are taken below,
	// where the article's last group copy is done and before its fields are cleared, and
	// handed over after the loop so no article mutex is held while the hook runs.
	onCommitted := loadFeedHook()
	onPath := sq.db.committedPathHook.Load()
	var feedSnaps []FeedArticle
	var paths []struct{ path, crosspostID string }
	for _, article := range batches {
		if article == nil {
			continue
		}
		// read under the article lock and release it before touching the item or history (AddArticle may block)
		article.Mux.RLock()
		messageID := article.MessageID
		articleNum := article.ArticleNums[task.Newsgroup]
		committed := articleNum > 0
		msgIdItem := article.MsgIdItem
		dateSent := article.DateSent
		slot := article.HistoryReservation
		article.Mux.RUnlock()
		if messageID != "" {
			// Committed or ignored as a duplicate, the article is stored in this group either
			// way: the msgid item must leave CaseLock even when the history add cannot run
			// (INT-6, A-db-3).
			if msgIdItem != nil {
				msgIdItem.Mux.Lock()
				msgIdItem.Response = history.CaseDupes
				msgIdItem.CachedEntryExpires = time.Now().Add(history.CachedEntryTTL)
				msgIdItem.Mux.Unlock()
			}
			// An ignored duplicate is already in history (or was added by the batch that
			// stored it): no re-add (A-db-3).
		}
		if slot != nil {
			if _, wroteArticle := inserted[article]; wroteArticle {
				slot.Publish(messageID, historyGroupID, articleNum)
			} else {
				slot.Cancel()
			}
		} else if messageID != "" && historyOK && committed {
			sq.proc.AddArticleToHistory(messageID, historyGroupID, articleNum)
		}
		// Every committed article counts for updated_at, also one still referenced by other
		// groups (A-db-4: a batch of crossposts used to leave latestDate zero).
		if committed && dateSent.After(latestDate) {
			latestDate = dateSent
		}
		article.Mux.Lock()
		// Outgoing feed: remember that THIS group's batch really inserted the row, not
		// that the article was ignored as a stored duplicate. It is a per-article flag
		// because the last group copy (the one that takes the snapshot below) may well
		// be a duplicate while an earlier group's batch inserted it; both write it
		// under article.Mux, so the batches of a crosspost see each other's answer.
		if _, ok := inserted[article]; ok {
			if onPath != nil && !article.FeedStored && !article.PathFromLocalCopy && article.Path != "" {
				observation := struct{ path, crosspostID string }{path: article.Path}
				if article.PathCrossposted {
					observation.crosspostID = messageID
				}
				paths = append(paths, observation)
			}
			article.FeedStored = true
		}
		if len(article.NewsgroupsPtr) > 0 {
			index := -1
			for j, ptr := range article.NewsgroupsPtr {
				if ptr != task.Newsgroup {
					continue
				}
				index = j
			}
			if index > -1 {
				article.NewsgroupsPtr = slices.Delete(article.NewsgroupsPtr, index, index+1)
			}
			if len(article.NewsgroupsPtr) > 0 {
				article.Mux.Unlock()
				// Still referenced by other groups; skip clearing and continue
				continue
			}
		}
		// The last group copy of this article is done: take the feed snapshot before the
		// fields below are cleared. Once per article, so a crossposted one is offered to
		// a peer once, and only when some group's batch really inserted it (FeedStored):
		// an article every group already stored is new to nobody and must not be fed.
		if onCommitted != nil && article.FeedOut && article.FeedStored && messageID != "" {
			feedSnaps = append(feedSnaps, feedSnapshot(article, *task.Newsgroup))
		}
		// clear values and unlink pointers to free memory
		article.MessageID = ""
		article.Subject = ""
		article.FromHeader = ""
		article.DateSent = time.Time{}
		article.DateString = ""
		article.References = ""
		article.HeadersJSON = ""
		article.BodyText = ""
		article.Path = ""
		article.ArticleNums = nil
		article.HistoryReservation = nil
		article.NewsgroupsPtr = nil
		article.NNTPhead = nil
		article.NNTPbody = nil
		article.MsgIdItem = nil
		article.ProcessQueue = nil
		article.RefSlice = nil
		article.Mux.Unlock()
		article = nil
	}
	// Outgoing feed: handed over with no article mutex held. The hook never blocks.
	for _, snap := range feedSnaps {
		onCommitted(snap)
	}
	for _, path := range paths {
		(*onPath)(path.path, path.crosspostID)
	}
	//historyDuration := time.Since(start)
	//log.Printf("[BATCH] processNewsgroupBatch Completed history/cache updates for group '%s' in %v", *task.Newsgroup, historyDuration)
	if sq.db == nil || sq.db.mainDB == nil {
		log.Printf("[BATCH] processNewsgroupBatch Main database connection is nil, cannot update newsgroup stats for '%s'", *task.Newsgroup)
		err = fmt.Errorf("processNewsgroupBatch main database connection is nil")
	} else {
		if latestDate.After(time.Now().UTC()) {
			latestDate = time.Now().UTC()
		}
		// Only newly inserted rows count (A-db-3). Nothing inserted means nothing changed.
		if len(inserted) > 0 {
			// "" keeps updated_at (A-db-4: a zero latestDate must never write 0001-01-01).
			latestStr := ""
			if !latestDate.IsZero() {
				latestStr = latestDate.UTC().Format("2006-01-02 15:04:05")
			}
			var statsRows int64
			statsWhat := fmt.Sprintf("'%s' (+%d articles, max_article=%d)", *task.Newsgroup, len(inserted), maxArticleNum)
			err = updateNewsgroupStatsWithRetry(func() error {
				return RetryableTransactionExec(sq.db.mainDB, func(tx *sql.Tx) error {
					res, txErr := tx.Exec(query_updateNewsgroupsStats,
						len(inserted), maxArticleNum, maxArticleNum, maxArticleNum, maxArticleNum,
						latestStr, latestStr, latestStr, *task.Newsgroup)
					if txErr != nil {
						return txErr
					}
					n, raErr := res.RowsAffected()
					if raErr != nil {
						return raErr
					}
					statsRows = n
					return nil
				})
			}, batchStatsRetryEvery, statsWhat, sq.db.IsDBshutdown, sq.retryShutdownGrace())

			if err != nil {
				log.Printf("[BATCH] processNewsgroupBatch Failed to update newsgroup stats for '%s': %v", *task.Newsgroup, err)
				return
			}
			if statsRows == 0 {
				log.Printf("[BATCH] processNewsgroupBatch newsgroup '%s' has no newsgroups row: %d stored articles not counted (rows are never created by the batch writer)", *task.Newsgroup, len(inserted))
			} else if sq.db.HierarchyCache != nil {
				// Update hierarchy cache with new stats instead of invalidating
				sq.db.HierarchyCache.UpdateNewsgroupStats(*task.Newsgroup, len(inserted), maxArticleNum, latestDate)
				// A top level missing from the Usenet page's list (new hierarchy whose
				// groups had no articles yet) is listed once its first batch is stored.
				if top := ExtractHierarchyFromGroupName(*task.Newsgroup); !sq.db.HierarchyCache.hasHierarchy(top) {
					sq.db.HierarchyCache.refreshHierarchyRow(sq.db, top)
				}
			}
		}
	}
	if err != nil {
		log.Printf("[BATCH] processNewsgroupBatch Failed to update newsgroup stats for '%s': %v", *task.Newsgroup, err)
	}
	log.Printf("[BATCH-END] newsgroup '%s' processed articles: %d (took %v: insert %v, threading %v)", *task.Newsgroup, len(batches), time.Since(startTime), insertTook, threadingTook)
}

// batchInsertOverviews - now sets ArticleNum directly on each batch's Article and reuses the GroupDB connection
func (sq *SQ3batch) batchInsertOverviews(newsgroup string, batches []*models.Article, groupDB *GroupDB, taskNewsgroup *string, inserted map[*models.Article]struct{}) error {
	if len(batches) == 0 {
		return fmt.Errorf("no batches to process for group '%s'", newsgroup)
	}

	if len(batches) <= sq.maxDBbatch {
		// Small batch - process directly
		if err := sq.processOverviewBatch(groupDB, batches, taskNewsgroup, inserted); err != nil {
			log.Printf("[OVB-BATCH] Failed to process small batch for group '%s': %v", newsgroup, err)
			return fmt.Errorf("failed to process small batch for group '%s': %w", newsgroup, err)
		}
		return nil
	}

	// Large batch - split into chunks
	for i := 0; i < len(batches); i += sq.maxDBbatch {
		end := i + sq.maxDBbatch
		if end > len(batches) {
			end = len(batches)
		}

		if err := sq.processOverviewBatch(groupDB, batches[i:end], taskNewsgroup, inserted); err != nil {
			log.Printf("[OVB-BATCH] Failed to process chunk %d-%d for group '%s': %v", i, end, newsgroup, err)
			return fmt.Errorf("failed to process chunk %d-%d for group '%s': %w", i, end, newsgroup, err)
		}
	}
	return nil
}

// query_processOverviewBatch assigns article_num from the group's article_num_seq high-water
// mark (migration 0010, INT-5): numbers of deleted articles are never handed out again. Each
// insert of the batch transaction sees the trigger's update of the previous one, so numbers stay
// consecutive; an ignored duplicate fires no trigger and consumes no number. The MAX with the
// highest stored number (one rowid seek) keeps a lagging last_num from colliding with an
// existing row, which INSERT OR IGNORE would drop silently; COALESCE keeps an empty table from
// turning the multi-argument max() into NULL. Without the seq row (before the migration ran)
// the subquery is NULL and SQLite falls back to max(rowid)+1.
const query_processOverviewBatch = `INSERT OR IGNORE INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, reply_count, path, headers_json, body_text, downloaded, imported_at) VALUES ((SELECT MAX(last_num, COALESCE((SELECT MAX(article_num) FROM articles), 0)) + 1 FROM article_num_seq WHERE id = 1), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
const query_processOverviewBatch2 = `SELECT message_id, article_num FROM articles WHERE message_id IN (`

// processSingleUnifiedArticleBatch handles a single batch that's within SQLite limits
func (sq *SQ3batch) processOverviewBatch(groupDB *GroupDB, batches []*models.Article, taskNewsgroup *string, inserted map[*models.Article]struct{}) error {
	// Get timestamp once for the entire batch instead of per article
	importedAt := time.Now()

	// Use a transaction for the batch insert
	tx, err := groupDB.DB.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback()

	// Prepare the INSERT statement once
	stmt, err := tx.Prepare(query_processOverviewBatch)
	if err != nil {
		return fmt.Errorf("failed to prepare statement: %w", err)
	}
	defer stmt.Close()

	// Execute the prepared statement for each batch item. INSERT OR IGNORE skips a message-id
	// that is already stored (or appeared earlier in this batch): only rows that were really
	// inserted are recorded, and only those get an article number below (A-db-3).
	newRows := make([]*models.Article, 0, len(batches))
	for _, article := range batches {
		// Format DateSent as UTC string to avoid timezone encoding issues

		res, err := stmt.Exec(
			article.MessageID,  // message_id
			article.Subject,    // subject
			article.FromHeader, // from_header
			article.DateSent.UTC().Format("2006-01-02 15:04:05"), // date_sent (formatted as UTC string)
			article.DateString,  // date_string
			article.References,  // references
			article.Bytes,       // bytes
			article.Lines,       // lines
			article.ReplyCount,  // reply_count
			article.Path,        // path
			article.HeadersJSON, // headers_json
			article.BodyText,    // body_text
			1,                   // downloaded (set to 1 since we have the article)
			importedAt,          // imported_at - shared timestamp for batch
		)
		if err != nil {
			return fmt.Errorf("failed to execute insert for message_id %s: %w", article.MessageID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to read rows affected for message_id %s: %w", article.MessageID, err)
		}
		if affected == 1 {
			newRows = append(newRows, article)
		}
	}

	// Commit the transaction
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	// Recorded only after the commit: a rolled-back insert must not count as inserted.
	for _, article := range newRows {
		inserted[article] = struct{}{}
	}
	if sq.testAfterInsertCommit != nil {
		if err := sq.testAfterInsertCommit(); err != nil {
			return fmt.Errorf("failed to execute batch select for group '%s': %w", groupDB.Newsgroup, err)
		}
	}

	// Single batch SELECT query to get all article numbers at once
	args := make([]any, 0, len(batches))
	for _, article := range batches {
		args = append(args, article.MessageID)
	}
	// ORDER BY not needed; we map by message_id
	query := query_processOverviewBatch2 + sq.getPlaceholders(len(args)) + `)`
	log.Printf("[OVB-BATCH] group '%s': Selecting article numbers for %d articles queryLen=%d", groupDB.Newsgroup, len(batches), len(query))
	rows, err := RetryableQuery(groupDB.DB, query, args...)
	if err != nil {
		log.Printf("[OVB-BATCH] group '%s': Failed to execute batch select: %v", groupDB.Newsgroup, err)
		return fmt.Errorf("failed to execute batch select for group '%s': %w", groupDB.Newsgroup, err)
	}
	defer rows.Close()

	var messageID string
	var articleNum, idToArticleNum, timeSpent, spentms, loops int64
	start := time.Now()
	// Index the inserted articles by message-id once (linear; the nested scan it replaces was
	// quadratic: 500,500 rounds per 1000-article batch, 50 million at 10,000). Only an inserted
	// article gets a number: a matching article that was not inserted (an ignored duplicate)
	// keeps number 0, so a later inserted copy with the same message-id gets it (A-db-3). The
	// first inserted article per message-id wins, as the scan's batch order did.
	byMsgID := make(map[string]*models.Article, len(inserted))
	for _, article := range batches {
		loops++
		if _, ok := inserted[article]; !ok {
			continue
		}
		article.Mux.RLock()
		id := article.MessageID
		article.Mux.RUnlock()
		if _, seen := byMsgID[id]; !seen {
			byMsgID[id] = article
		}
	}
	timeSpent += time.Since(start).Microseconds()
	// Iterate through the results and map article numbers back to batches
	for rows.Next() {
		if err := rows.Scan(&messageID, &articleNum); err != nil {
			// An unscanned row would leave an inserted article without its number while
			// it is still counted: fail the batch, retry1 re-runs it (inserted survives).
			log.Printf("[OVB-BATCH] group '%s': Failed to scan article number: %v", groupDB.Newsgroup, err)
			return fmt.Errorf("failed to scan article number for group '%s': %w", groupDB.Newsgroup, err)
		}
		startN := time.Now()
		loops++
		if article := byMsgID[messageID]; article != nil {
			article.Mux.Lock()
			if article.ArticleNums[taskNewsgroup] == 0 {
				article.ArticleNums[taskNewsgroup] = articleNum
			} else {
				log.Printf("[OVB-BATCH] group '%s': Article with message_id %s already assigned article number %d, did not reassign from db: %d", groupDB.Newsgroup, messageID, article.ArticleNums[taskNewsgroup], articleNum)
			}
			article.Mux.Unlock()
			timeSpent += time.Since(startN).Microseconds()
		}
		idToArticleNum++
	}
	if err := rows.Err(); err != nil {
		log.Printf("[OVB-BATCH] group '%s': batch select iteration failed: %v", groupDB.Newsgroup, err)
		return fmt.Errorf("batch select iteration failed for group '%s': %w", groupDB.Newsgroup, err)
	}
	took := time.Since(start).Milliseconds()
	if timeSpent > 1000 {
		spentms = timeSpent / 1000
	}
	log.Printf("[OVB-BATCH] group '%s': assigned %d/%d articles (took %d ms, spent %d microsec (%d ms) loops: %d)", groupDB.Newsgroup, idToArticleNum, len(batches), took, timeSpent, spentms, loops)
	return nil
}

// threadIntakeCandidate is one article of a batch that really got an article number in this
// group, with the fields the per-group threading rule needs. They are read once, under the
// article lock, so the rule itself runs without holding any article mutex (a database lookup
// per reference may sit in RetryableStmtQueryRowScan's backoff).
type threadIntakeCandidate struct {
	articleNum int64
	messageID  string
	refs       []string
	dateSent   time.Time
}

// threadIntakeRow is the threads row one candidate turns into: a root of this group
// (parent == 0, root == articleNum, depth 0) or a reply (parent > 0, depth = parent's + 1).
// It is the row shape the rebuild writes too (db_rescan.go), so in-order intake and a rebuild
// produce the same threads table.
type threadIntakeRow struct {
	articleNum int64
	root       int64
	parent     int64 // 0: this article is a thread root in this group
	depth      int
	dateSent   time.Time
}

// threadIntakePlacement is where an article already stored in this group sits in one of its
// threads: its number, its thread root and its own depth.
type threadIntakePlacement struct {
	articleNum int64
	root       int64
	depth      int
}

// threadIntakeLink is what the reference walk found for one candidate: its parent, either an
// article of this same batch (batchParent, an index into the candidates) or one already stored
// and threaded in the group (dbParent). messageID is that parent's message-id, which is what
// articles.reply_count is keyed by. No parent: batchParent -1, dbParent zero, messageID "".
type threadIntakeLink struct {
	batchParent int
	dbParent    threadIntakePlacement
	messageID   string
}

// threadIntakePlan is a batch's threading work: the threads rows to write and, per parent
// message-id, how many direct replies this batch adds to it.
type threadIntakePlan struct {
	roots        []threadIntakeRow
	replies      []threadIntakeRow
	parentCounts map[string]int
}

// threadIntakeMaxRefs is how many references, nearest first, the intake walk looks up.
const threadIntakeMaxRefs = 64

// query_threadIntakeLookup answers "which thread of THIS group is the article with this
// message-id in, and at what depth?". A root's own row is (root, NULL, root, 0), so the join on
// child_article covers roots and replies alike; idx_threads_child (migration 0001) serves it.
// An article of this group that is in no thread (stored before this rule existed, or its
// batch's threading write failed) has no row and counts as not found, exactly like a message-id
// this group never carried.
const query_threadIntakeLookup = `SELECT t.root_article, t.depth, a.article_num FROM articles a JOIN threads t ON t.child_article = a.article_num WHERE a.message_id = ? LIMIT 1`

// batchProcessThreading threads a committed batch inside its group, using the existing GroupDB
// connection.
//
// The rule is per group, not per article (plan thread-orphan-followups): an article whose
// References name no article of THIS group that is in a thread is a thread root here, with or
// without a References header; otherwise it joins the thread of the nearest referenced article
// (refs walked last to first, the batch's own articles first, then the group database). That is
// what newsreaders show for a follow-up whose thread lives in another group, for an
// out-of-order import and for trimmed References (RFC 5537 3.4.4), and it is the rule the
// rebuild applies.
//
// models.Article.IsThrRoot/IsReply stay header facts ("has a References header"): they are set
// once per article by the processor and cannot express a per-group answer for a crosspost, so
// the decision here is local to the batch.
//
// No re-parenting: an article placed as a root stays a root when its parent arrives in a later
// batch (pinned decision; recover-db -rebuild-threads merges them).
//
// It returns nil on every path, by decision (E6): see the PHASE 2 call site in
// processNewsgroupBatch. Threading is derived data a rescan rebuilds, so a failure here must
// not cost the batch its history entries and newsgroup counters.
func (sq *SQ3batch) batchProcessThreading(taskNewsgroup *string, batches []*models.Article, groupDB *GroupDB) error {
	if len(batches) == 0 {
		return nil
	}
	//log.Printf("[THR-BATCH] group '%s': %d articles to process", *taskNewsgroup, len(batches))
	candidates := make([]threadIntakeCandidate, 0, len(batches))
	for _, article := range batches {
		if article == nil {
			continue
		}
		article.Mux.RLock()
		articleNum := article.ArticleNums[taskNewsgroup]
		if articleNum <= 0 {
			// when reaching here, we got a duplicate in remote servers overview and we already processed the article earlier...
			log.Printf("[THR-BATCH] INFO: Did not insert into '%s' skipping msgId='%s'", *taskNewsgroup, article.MessageID)
			article.Mux.RUnlock()
			continue
		}
		candidates = append(candidates, threadIntakeCandidate{
			articleNum: articleNum,
			messageID:  article.MessageID,
			refs:       article.RefSlice,
			dateSent:   article.DateSent,
		})
		article.Mux.RUnlock()
	}
	if len(candidates) == 0 {
		return nil
	}

	sortThreadIntakeCandidates(candidates)

	plan, err := threadPlacements(groupDB.Newsgroup, groupDB.DB, candidates)
	if err != nil {
		log.Printf("[THR-BATCH] group '%s': Failed to place %d articles in their threads: %v", *taskNewsgroup, len(candidates), err)
		return nil
	}

	// One transaction for the batch's threads rows, roots and replies together: a reply row
	// whose root row was rolled back would name a thread that does not exist.
	if err := sq.batchInsertThreadRows(groupDB, plan.roots, plan.replies); err != nil {
		// Logged per kind so the line names what is missing from the threads table. The caller
		// swallows this (see above); a rescan rebuilds it.
		if len(plan.roots) > 0 {
			log.Printf("[THR-BATCH] group '%s': Failed to batch process thread roots: %v", *taskNewsgroup, err)
		}
		if len(plan.replies) > 0 {
			log.Printf("[THR-BATCH] group '%s': Failed to batch process replies: %v", *taskNewsgroup, err)
		}
		return nil
	}

	// Caches after the commit, roots before replies: batchUpdateThreadCache appends a reply to
	// its root's row and would otherwise create that row from the reply's own date.
	sq.batchInitRootThreadCaches(groupDB, plan.roots)
	sq.batchProcessReplies(groupDB, plan.replies, plan.parentCounts)

	return nil
}

// sortThreadIntakeCandidates puts candidates oldest first, article number breaking the tie.
// This is the order the threads rows are written in and the order the thread caches list a
// thread's children in; placement itself does NOT depend on it (threadPlacements sees the whole
// batch at once), because a poster's clock or an importer's missing Date can put a parent
// behind its own reply. The lazy threader (thread_lazy.go) sorts its chunks the same way.
//
// Dates compare in whole seconds, the precision articles.date_sent stores: the lazy threader
// reads the stored date, the batch writer has the parsed Date with any fraction, and both must
// visit a reference cycle in the same order, or they break it at different articles.
func sortThreadIntakeCandidates(candidates []threadIntakeCandidate) {
	slices.SortStableFunc(candidates, func(a, b threadIntakeCandidate) int {
		as, bs := a.dateSent.Unix(), b.dateSent.Unix()
		if as < bs {
			return -1
		}
		if as > bs {
			return 1
		}
		if a.articleNum < b.articleNum {
			return -1
		}
		if a.articleNum > b.articleNum {
			return 1
		}
		return 0
	})
}

// threadStmtPreparer is what threadPlacements prepares its lookup on: the group's *sql.DB for
// the batch writer, the chunk's *sql.Tx for the lazy threader (thread_lazy.go), which must see
// its own uncommitted rows and hold no second connection.
type threadStmtPreparer interface {
	Prepare(query string) (*sql.Stmt, error)
}

// threadPlacements applies the per-group rule to the whole batch at once and returns its
// threads rows. plan.parentCounts counts the direct replies this batch adds per parent
// message-id, and only for parents that really are in this group: it is what
// articles.reply_count is bumped by.
//
// The result does not depend on the order of candidates: the batch's own articles are indexed
// by message-id before anything is placed, so a parent whose Date (or article number) puts it
// behind its own reply is still found. Only the order of the returned rows is the caller's sort
// order. That independence is what makes an in-order intake and a rebuild agree.
//
// The lookup statement is prepared at most once per batch, on the first reference neither the
// batch nor the negative cache can answer, and closed before returning: a batch of articles
// without References (or one whose parents all arrived with it) needs no statement at all.
func threadPlacements(newsgroup string, prep threadStmtPreparer, candidates []threadIntakeCandidate) (threadIntakePlan, error) {
	plan := threadIntakePlan{
		roots:        make([]threadIntakeRow, 0, len(candidates)),
		replies:      make([]threadIntakeRow, 0, len(candidates)),
		parentCounts: make(map[string]int, len(candidates)),
	}
	n := len(candidates)

	// Every article of this batch is visible to every other one, whatever order they are
	// written in. First wins: a message-id cannot be in one batch twice (the second copy is an
	// ignored duplicate with no article number), but first-wins keeps the index in step with
	// the rows that are written.
	index := make(map[string]int, n)
	for i := range candidates {
		if _, dup := index[candidates[i].messageID]; !dup {
			index[candidates[i].messageID] = i
		}
	}

	// Pass 1: each candidate's parent is the nearest reference that names an article of this
	// group - one of this batch, or one already stored and threaded here. Only the parent: the
	// thread root and the depth follow from it in pass 2, because an in-batch parent may itself
	// be unplaced at this point.
	links := make([]threadIntakeLink, n)
	// Refs this group does not carry, remembered for the rest of the batch: the articles of one
	// batch share their ancestry, so the same dead reference would otherwise be looked up again
	// for every one of them.
	missing := make(map[string]struct{}, n)
	var lookup *sql.Stmt
	defer func() {
		if lookup != nil {
			lookup.Close()
		}
	}()
	for i := range candidates {
		links[i].batchParent = -1
		candidate := &candidates[i]
		// Nearest reference first: the last reference is the article this one answers. Only the
		// nearest threadIntakeMaxRefs: a header with thousands of references must not cost a
		// lookup each.
		for r := len(candidate.refs) - 1; r >= 0 && r >= len(candidate.refs)-threadIntakeMaxRefs; r-- {
			ref := candidate.refs[r]
			if ref == candidate.messageID {
				continue // a self-reference is no parent (the rebuild makes such an article a root too)
			}
			if parent, ok := index[ref]; ok {
				links[i].batchParent = parent
				links[i].messageID = ref
				break
			}
			// Checked after the batch, so a reference the batch carries is never taken for a
			// dead one, whatever order the two candidates are in.
			if _, dead := missing[ref]; dead {
				continue
			}
			if lookup == nil {
				stmt, err := prep.Prepare(query_threadIntakeLookup)
				if err != nil {
					return plan, fmt.Errorf("failed to prepare thread lookup statement: %w", err)
				}
				lookup = stmt
			}
			var rootArticle, parentNum int64
			var parentDepth int
			err := RetryableStmtQueryRowScan(lookup, []interface{}{ref}, &rootArticle, &parentDepth, &parentNum)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					// This group does not carry that reference, or it is in no thread.
					missing[ref] = struct{}{}
					continue
				}
				// Not a missing row, and no retry left: the walk cannot tell a root from a reply
				// any more, and guessing would file the article under a thread it may not belong
				// to. Fail the batch's threading instead - the articles are committed and a
				// rescan rebuilds the threads.
				return plan, fmt.Errorf("thread lookup for reference '%s' of msgId='%s' failed: %w", ref, candidate.messageID, err)
			}
			if parentNum <= 0 || rootArticle <= 0 {
				// A threads row that points at nothing (a hand-repaired database): ignore it
				// rather than write a reply row hanging off article 0.
				log.Printf("[THR-BATCH] group '%s': reference '%s' of msgId='%s' resolves to article %d in thread %d, ignoring it",
					newsgroup, ref, candidate.messageID, parentNum, rootArticle)
				missing[ref] = struct{}{}
				continue
			}
			links[i].dbParent = threadIntakePlacement{articleNum: parentNum, root: rootArticle, depth: parentDepth}
			links[i].messageID = ref
			break
		}
	}

	// Pass 2: the thread root and the depth, by following the in-batch parent chain with a memo
	// (state) and the chain itself as the visited set (path). A chain that leads back into
	// itself - a reference cycle an importer or a forged header produced - makes the article
	// where the cycle is detected a root, as the rebuild does; without that guard the walk
	// would not terminate. A chain that reaches a parent from the group database, or an article
	// without a parent, ends there.
	const (
		threadIntakeUnresolved uint8 = iota
		threadIntakeOnPath
		threadIntakeResolved
	)
	state := make([]uint8, n)
	parent := make([]int64, n)
	root := make([]int64, n)
	depth := make([]int, n)
	path := make([]int, 0, n)
	cycles := 0
	for i := range candidates {
		if state[i] == threadIntakeResolved {
			continue
		}
		path = path[:0]
		for node := i; ; node = links[node].batchParent {
			if state[node] == threadIntakeResolved {
				break // an earlier chain ended here
			}
			if state[node] == threadIntakeOnPath {
				// The chain leads back to an article of this same walk: break it here, this one
				// is a root. Its link is cleared so it is not counted as somebody's reply.
				links[node] = threadIntakeLink{batchParent: -1}
				parent[node], root[node], depth[node] = 0, candidates[node].articleNum, 0
				state[node] = threadIntakeResolved
				cycles++
				break
			}
			state[node] = threadIntakeOnPath
			path = append(path, node)
			if links[node].dbParent.articleNum > 0 || links[node].batchParent < 0 {
				break // the chain ends here: a parent of the group database, or no parent at all
			}
		}
		// Deepest ancestor first, so every node's parent is resolved when the node is reached.
		for k := len(path) - 1; k >= 0; k-- {
			node := path[k]
			if state[node] == threadIntakeResolved {
				continue // the cycle breaker above already made it a root
			}
			switch {
			case links[node].dbParent.articleNum > 0:
				parent[node] = links[node].dbParent.articleNum
				root[node] = links[node].dbParent.root
				depth[node] = links[node].dbParent.depth + 1
			case links[node].batchParent >= 0:
				above := links[node].batchParent
				parent[node] = candidates[above].articleNum
				root[node] = root[above]
				depth[node] = depth[above] + 1
			default:
				parent[node], root[node], depth[node] = 0, candidates[node].articleNum, 0
			}
			state[node] = threadIntakeResolved
		}
	}
	if cycles > 0 {
		log.Printf("[THR-BATCH] group '%s': %d article(s) of this batch reference themselves or close a reference cycle, each of them is a thread root", newsgroup, cycles)
	}

	for i := range candidates {
		row := threadIntakeRow{
			articleNum: candidates[i].articleNum,
			root:       root[i],
			parent:     parent[i],
			depth:      depth[i],
			dateSent:   candidates[i].dateSent,
		}
		if row.parent > 0 {
			plan.replies = append(plan.replies, row)
			plan.parentCounts[links[i].messageID]++
		} else {
			plan.roots = append(plan.roots, row)
		}
	}
	return plan, nil
}

const query_batchProcessThreadRoots = "INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (?, ?, ?, 0, 0)"
const query_batchInsertThreadReplies = "INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (?, ?, ?, ?, 0)"

// batchInsertThreadRows writes the batch's threads rows in one retryable transaction: the roots
// first (they are the rows every later lookup and the thread cache key on), then the replies.
// A busy database makes RetryableTransactionExec roll the whole batch back and run the closure
// again, so a retry never doubles a row.
func (sq *SQ3batch) batchInsertThreadRows(groupDB *GroupDB, roots, replies []threadIntakeRow) error {
	if len(roots) == 0 && len(replies) == 0 {
		return nil
	}
	err := RetryableTransactionExec(groupDB.DB, func(tx *sql.Tx) error {
		return insertThreadIntakeRows(tx, roots, replies)
	})
	if err != nil {
		return fmt.Errorf("failed to execute threads batch transaction: %w", err)
	}
	return nil
}

// insertThreadIntakeRows writes roots, then replies, inside tx (batchInsertThreadRows' and the
// lazy threader's transaction).
func insertThreadIntakeRows(tx *sql.Tx, roots, replies []threadIntakeRow) error {
	if len(roots) > 0 {
		stmt, err := tx.Prepare(query_batchProcessThreadRoots)
		if err != nil {
			return fmt.Errorf("failed to prepare root statement: %w", err)
		}
		defer stmt.Close()
		for _, row := range roots {
			// For thread roots, parent_article is NULL and depth is 0
			if _, err := stmt.Exec(row.articleNum, nil, row.articleNum); err != nil {
				return fmt.Errorf("failed to execute thread insert for root %d: %w", row.articleNum, err)
			}
		}
	}
	if len(replies) > 0 {
		stmt, err := tx.Prepare(query_batchInsertThreadReplies)
		if err != nil {
			return fmt.Errorf("failed to prepare reply statement: %w", err)
		}
		defer stmt.Close()
		for _, row := range replies {
			if _, err := stmt.Exec(row.root, row.parent, row.articleNum, row.depth); err != nil {
				return fmt.Errorf("failed to execute thread insert for reply %d: %w", row.articleNum, err)
			}
		}
	}
	return nil
}

// batchInitRootThreadCaches initializes the thread cache of the batch's new roots. It runs
// after the threads transaction has committed, to avoid SQLite lock conflicts, and a cache
// error never fails the batch: a rescan rebuilds the cache.
//
// InitializeThreadCache reads the root's DateSent, nothing else, so it gets the snapshot the
// placement was computed from instead of the live article: the batch holds no article mutex
// across a database write, and the row cannot change under it either.
func (sq *SQ3batch) batchInitRootThreadCaches(groupDB *GroupDB, roots []threadIntakeRow) {
	for _, row := range roots {
		snapshot := &models.Article{DateSent: row.dateSent}
		if err := sq.db.InitializeThreadCache(groupDB, row.articleNum, snapshot); err != nil {
			log.Printf("[P-BATCH] group '%s': Failed to initialize thread cache for root %d: %v", groupDB.Newsgroup, row.articleNum, err)
			// Don't fail the whole operation for cache errors
		}
	}
}

// batchProcessReplies bumps articles.reply_count of the parents this batch found in the group
// and appends the batch's replies to the thread cache of their roots. The threads rows are
// committed by then; this is the derived state a rescan rebuilds, so a failure is logged, not
// propagated.
func (sq *SQ3batch) batchProcessReplies(groupDB *GroupDB, replies []threadIntakeRow, parentCounts map[string]int) {
	if len(replies) == 0 {
		return
	}

	// Batch update reply counts for articles table (single call since overview is unified)
	if len(parentCounts) > 0 {
		if err := sq.batchUpdateReplyCounts(groupDB, parentCounts); err != nil {
			log.Printf("[P-BATCH] group '%s': Failed to batch update article reply counts: %v", groupDB.Newsgroup, err)
		}
	}

	threadUpdates := make(map[int64][]threadCacheUpdateData, len(replies))
	for _, row := range replies {
		threadUpdates[row.root] = append(threadUpdates[row.root], threadCacheUpdateData{
			childArticleNum: row.articleNum,
			childDate:       row.dateSent,
		})
	}

	// Execute ALL thread cache updates in a single transaction
	if len(threadUpdates) > 0 {
		// batchUpdateReplyCounts above has already committed on its own connection, so a
		// failure here leaves articles.reply_count counting these replies while
		// thread_cache does not list them. Say so: it names what the operator has to
		// rebuild, and the only other log that mentioned the hazard sat on the
		// batchProcessThreading error branch, which never fires (E6).
		if err := sq.batchUpdateThreadCache(groupDB, threadUpdates); err != nil {
			log.Printf("[P-BATCH] group '%s': Failed to batch update thread cache for %d thread roots, articles.reply_count is already bumped for these replies and is not rebuilt by this path (a rescan repairs both): %v",
				groupDB.Newsgroup, len(threadUpdates), err)
		} else {
			log.Printf("[P-BATCH] group '%s': Updated thread cache for %d thread roots", groupDB.Newsgroup, len(threadUpdates))
		}
	}
}

var query_batchUpdateReplyCounts1 string = "WHEN message_id = ? THEN reply_count + ? "
var query_batchUpdateReplyCounts2 string = "UPDATE articles SET reply_count = CASE %s END WHERE message_id IN (%s)"

// batchUpdateReplyCounts performs batch update of reply counts using CASE WHEN.
//
// parentCounts is keyed by the parent's message-id STRING. Keyed by a *string into each reply's
// RefSlice it held one entry per reply, so two replies to one parent in a batch produced two
// "WHEN message_id = ?" arms for the same id, of which SQLite's CASE applies only the first
// (+1 instead of +2). Its parents are the ones the per-group walk really found in this group,
// so the column counts the direct replies stored here.
func (sq *SQ3batch) batchUpdateReplyCounts(groupDB *GroupDB, parentCounts map[string]int) error {
	if len(parentCounts) == 0 {
		return nil
	}

	// Get pooled slices to avoid repeated memory allocations
	messageIDs := sq.getOrCreateStringSlice()
	args := sq.getOrCreateInterfaceSlice()

	defer func() {
		// Reset and return all to pools
		sq.returnStringSlice(messageIDs)
		sq.returnInterfaceSlice(args)
	}()

	// Build args efficiently - no string copying needed
	for messageID, count := range parentCounts {
		messageIDs = append(messageIDs, messageID)
		args = append(args, messageID, count) // CASE WHEN args
	}

	// Add message IDs for WHERE IN clause
	for _, messageID := range messageIDs {
		args = append(args, messageID) // WHERE IN args
	}

	// Build the complete batch UPDATE statement with a single sprintf
	// Use strings.Repeat for efficient SQL building - zero string copies
	// Execute the batch UPDATE
	//log.Printf("[P-BATCH] group '%s': update batch reply count for %d articles (queryLen=%d)", groupDB.Newsgroup, len(messageIDs), len(sql))
	_, err := RetryableExec(groupDB.DB, fmt.Sprintf(query_batchUpdateReplyCounts2, strings.Repeat(query_batchUpdateReplyCounts1, len(messageIDs)), sq.getPlaceholders(len(messageIDs))), args...)
	if err != nil {
		log.Printf("[P-BATCH] group '%s': Failed to execute batch reply count update: %v", groupDB.Newsgroup, err)
	}
	return err
}

// findThreadRoot was deleted with the per-group rule: it asked "is this reference a thread ROOT
// of this group?" (threads WHERE root_article = <the reference's number>), so a reply whose refs
// named only local replies got no thread at all, and a reply to an orphan was lost as well.
// batchThreadPlacements asks "is this reference in a thread of this group?" instead, which
// covers roots and replies alike.

// query_batchUpdateThreadCacheSelect reads the row this batch adds children to. It also reads
// last_child_number and last_activity, because both are maxed with the batch's own values
// instead of being overwritten by them (see below): they are nullable, and last_activity is a
// DATETIME this writer stores as "2006-01-02 15:04:05" while older repairs left RFC3339, so
// both are scanned NULL-safe and parsed with either layout.
const query_batchUpdateThreadCacheSelect = `SELECT child_articles, message_count, last_child_number, last_activity FROM thread_cache WHERE thread_root = ?`
const query_batchUpdateThreadCacheUpdate = `UPDATE thread_cache SET child_articles = ?, message_count = ?, last_child_number = ?, last_activity = ? WHERE thread_root = ?`
const query_batchUpdateThreadCacheInsert = `INSERT INTO thread_cache (thread_root, root_date, message_count, child_articles, last_child_number, last_activity) VALUES (?, ?, 1, '', ?, ?) ON CONFLICT(thread_root) DO UPDATE SET root_date = excluded.root_date, last_child_number = excluded.last_child_number, last_activity = excluded.last_activity`

// threadCacheParseActivity reads a stored thread_cache.last_activity. The zero time stands for
// "no usable value" (NULL, or a string no layout matches), which makes the caller's max() fall
// back to this batch's own newest child - the behaviour before last_activity was maxed at all.
// The layouts are the two this schema has seen, in the order web_admin_newsgroups.go tries them.
func threadCacheParseActivity(stored sql.NullString) time.Time {
	if !stored.Valid {
		return time.Time{}
	}
	if parsed, err := time.Parse(time.RFC3339, stored.String); err == nil {
		return parsed
	}
	if parsed, err := time.Parse("2006-01-02 15:04:05", stored.String); err == nil {
		return parsed.UTC()
	}
	return time.Time{}
}

// batchUpdateThreadCache performs TRUE batch update of thread cache entries in a single transaction with retry logic
func (sq *SQ3batch) batchUpdateThreadCache(groupDB *GroupDB, threadUpdates map[int64][]threadCacheUpdateData) error {
	if len(threadUpdates) == 0 {
		return nil
	}
	// memUpdates holds what the memory thread cache should learn, applied only once the
	// transaction has committed. Pushing a root into MemThreadCache from inside the closure
	// published children that a later root's failure then rolled back off the disk, and the
	// group listing reads exactly that pushed string
	// (GetCachedThreadsFromMemory -> threadCacheReplyCount(meta.ChildArticles)), so the
	// listing served more replies than the thread page could paginate off the disk row - the
	// disagreement E2 was raised to kill, from the writer's side, and invisible to the
	// message_count mismatch warning because the disk row stays self-consistent.
	var memUpdates []memThreadCacheUpdate

	// Use RetryableTransactionExec for SQLite lock safety
	err := RetryableTransactionExec(groupDB.DB, func(tx *sql.Tx) error {
		// The collected memory updates start over with every attempt: this closure is re-run
		// from the top on a retryable failure, including one in the commit itself.
		var txErr error
		memUpdates, txErr = applyThreadCacheUpdatesTx(tx, groupDB.Newsgroup, threadUpdates, sq.db.MemThreadCache != nil)
		return txErr
	})

	if err != nil {
		return fmt.Errorf("failed to execute thread cache batch transaction: %w", err)
	}

	// Committed: now the memory cache may be told, and only about rows that really are on disk.
	if sq.db.MemThreadCache != nil {
		for _, mem := range memUpdates {
			sq.db.MemThreadCache.UpdateThreadMetadata(groupDB.Newsgroup, mem.threadRoot, mem.messageCount, mem.lastActivity, mem.children)
		}
	}
	return nil
}

// applyThreadCacheUpdatesTx appends threadUpdates (children per thread root) to the roots'
// thread_cache rows inside tx and returns, when collectMem is set, what the memory thread cache
// should learn once tx has committed. Callers: batchUpdateThreadCache (its own transaction) and
// the lazy threader (thread_lazy.go, the chunk's transaction).
func applyThreadCacheUpdatesTx(tx *sql.Tx, newsgroup string, threadUpdates map[int64][]threadCacheUpdateData, collectMem bool) ([]memThreadCacheUpdate, error) {
	var memUpdates []memThreadCacheUpdate

	// Prepare statements for batch operations
	selectStmt, err := tx.Prepare(query_batchUpdateThreadCacheSelect)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare select statement: %w", err)
	}
	defer selectStmt.Close()

	updateStmt, err := tx.Prepare(query_batchUpdateThreadCacheUpdate)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare update statement: %w", err)
	}
	defer updateStmt.Close()

	initStmt, err := tx.Prepare(query_batchUpdateThreadCacheInsert)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare init statement: %w", err)
	}
	defer initStmt.Close()

	// Process each thread root and its accumulated updates
	for threadRoot, updates := range threadUpdates {
		// Get current cache state - NO retry needed, outer transaction handles it
		var currentChildren string
		var currentCount int
		var storedLastChild sql.NullInt64
		var storedActivity sql.NullString

		row := selectStmt.QueryRow(threadRoot)
		err := row.Scan(&currentChildren, &currentCount, &storedLastChild, &storedActivity)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			// The row exists and could not be read, so the fallback below must not run on
			// it: its upsert leaves child_articles alone and the UPDATE then overwrites
			// the column with only this batch's children, losing the ones already listed
			// until a rescan (E7). What to do instead depends on whether waiting helps.
			if isRetryableSQLiteError(err) {
				// A write lock. Returning is exactly right: RetryableTransactionExec rolls
				// this round back and runs the whole closure again, and if the lock
				// outlives the retry cap the caller logs a batch that needs a rescan.
				return nil, fmt.Errorf("failed to read thread_cache for root %d: %w", threadRoot, err)
			}
			// No retry can fix this row: the value itself is unreadable (message_count
			// holding text, or a NULL child_articles that an old manual repair left in a
			// nullable TEXT column). Returning here would roll back every other thread
			// root in the batch, and the next batch would do the same, so one corrupt row
			// would stop the whole group's thread cache from advancing. Skip this root
			// alone - its children stay as they are, which is what a rescan repairs.
			log.Printf("[BATCH-CACHE] group '%s': thread_cache row for root %d cannot be read and no retry can fix it, skipping its %d update(s), the other roots of this batch are unaffected (its children stay as they are until a rescan rebuilds the row): %v",
				newsgroup, threadRoot, len(updates), err)
			continue
		}
		if err != nil {
			// Thread cache entry doesn't exist, initialize it with the first update
			//firstUpdate := updates[0]
			// Format dates as UTC strings to avoid timezone encoding issues
			firstUpdateDateUTC := updates[0].childDate.UTC().Format("2006-01-02 15:04:05")
			_, err = initStmt.Exec(threadRoot, firstUpdateDateUTC, updates[0].childArticleNum, firstUpdateDateUTC)
			if err != nil {
				log.Printf("[BATCH-CACHE] Failed to initialize thread cache for root %d: %v", threadRoot, err)
				return nil, fmt.Errorf("failed to initialize thread cache for root %d: %w", threadRoot, err)
			}
			// initStmt inserted message_count = 1 (the root) with no children, so the
			// accumulated updates below are counted on top of that 1. Seeding 0 wrote
			// newCount = len(updates) for a row that listed len(updates) children, one
			// short of the message_count == 1 + len(child_articles) invariant every other
			// writer keeps -- permanently, because nothing recomputes message_count
			// outside a rescan (E5).
			currentChildren = ""
			currentCount = 1
			// initStmt wrote the first update's values, which the max below covers anyway.
			storedLastChild = sql.NullInt64{}
			storedActivity = sql.NullString{}
		}

		// Calculate new state by applying all updates for this thread. last_child_number and
		// last_activity are the maximum over the row and this batch, not this batch's own
		// values: a reply that is backfilled (an archive import, a peer offering an old
		// article, a group whose articles arrive by Date) is older and lower-numbered than
		// what the thread already holds, and overwriting moved the thread down the group
		// listing (which orders by last_activity DESC) and lowered the cache invalidation
		// mark. The rebuild writes both maxed as well, so a rebuild no longer changes them.
		newChildren := currentChildren
		lastChildNum := storedLastChild.Int64
		lastActivity := threadCacheParseActivity(storedActivity)

		for _, update := range updates {
			// Add child to the list
			if newChildren == "" {
				newChildren = fmt.Sprintf("%d", update.childArticleNum)
			} else {
				newChildren = newChildren + "," + fmt.Sprintf("%d", update.childArticleNum)
			}
			if update.childArticleNum > lastChildNum {
				lastChildNum = update.childArticleNum
			}
			if update.childDate.After(lastActivity) {
				lastActivity = update.childDate
			}
		}

		newCount := currentCount + len(updates)

		// Execute the batch update for this thread - NO retry needed, outer transaction handles it
		// Format lastActivity as UTC string to avoid timezone encoding issues
		lastActivityUTC := lastActivity.UTC().Format("2006-01-02 15:04:05")
		_, err = updateStmt.Exec(newChildren, newCount, lastChildNum, lastActivityUTC, threadRoot)

		if err != nil {
			log.Printf("[BATCH-CACHE] Failed to update thread cache for root %d: %v", threadRoot, err)
			return nil, fmt.Errorf("failed to update thread cache for root %d: %w", threadRoot, err)
		}

		// Collect the memory cache update; it is applied after the commit (see memUpdates).
		if collectMem {
			memUpdates = append(memUpdates, memThreadCacheUpdate{
				threadRoot:   threadRoot,
				messageCount: newCount,
				lastActivity: lastActivity,
				children:     newChildren,
			})
		}
	}

	return memUpdates, nil
}

// memThreadCacheUpdate is one row's worth of memory thread cache state, held back by
// batchUpdateThreadCache until its transaction has committed.
type memThreadCacheUpdate struct {
	threadRoot   int64
	messageCount int
	lastActivity time.Time
	children     string
}

type threadCacheUpdateData struct {
	childArticleNum int64
	childDate       time.Time
}

type BatchOrchestrator struct {
	mux sync.RWMutex
	// Control
	batch *SQ3batch
}

func NewBatchOrchestrator(batch *SQ3batch) *BatchOrchestrator {
	return &BatchOrchestrator{
		batch: batch,
	}
}

// Start is a convenience method that calls StartOrchestrator
func (o *BatchOrchestrator) StartOrch() {
	go o.StartOrchestrator()
	go o.batch.BatchDivider()
	defer o.batch.db.WG.Done() // (defer MainWG)
	defer log.Printf("[ORCHESTRATOR1] Exiting timer goroutine (defer MainWG)")
	var wgProcessAllBatches sync.WaitGroup
	ShutDownCounter := DefaultShutDownCounter
	wantShutdown := false
	var shutdownSeen time.Time // when the shutdown was first seen (for the wait log)
	tick := time.NewTimer(minFlushInterval)
	defer tick.Stop()
wait:
	for {
		tick.Reset(minFlushInterval) // 125 ms
		<-tick.C
	nosleep:
		if o.batch.db.IsDBshutdown() {
			if !wantShutdown {
				wantShutdown = true
				shutdownSeen = time.Now()
				log.Printf("[ORCHESTRATOR1] Database shutdown detected: writing pending batches before exit")
			}
			if o.batch.processAllPendingBatches(&wgProcessAllBatches, o.batch.maxDBbatch) {
				goto nosleep
			}
			if !o.batch.CheckNoMoreWorkInMaps() {
				ShutDownCounter = DefaultShutDownCounter
				// once per shutdownLogInterval; CheckNoMoreWorkInMaps names the work (rate-limited too)
				if shutdownLogLimiter.allow("orchestrator1-wait") {
					log.Printf("[ORCHESTRATOR1] Shutdown still waiting for pending work (%v since shutdown detected)", time.Since(shutdownSeen).Round(time.Second))
				}
				continue wait
			} else {
				ShutDownCounter--
			}
			if ShutDownCounter <= 0 {
				return
			}
		}
		if !wantShutdown {
			// each group on its own: the groups commit-barrier waiters asked for and the
			// groups whose oldest pending article has waited the batch wait (flushDueGroups)
			o.batch.flushDueGroups(&wgProcessAllBatches, time.Now())
		}
	}
}

// StartOrchestrator runs the main orchestrator loop that monitors channels and sends notifications
func (o *BatchOrchestrator) StartOrchestrator() {
	//log.Printf("[ORCHESTRATOR] StartOrchestrator")
	defer o.batch.db.WG.Done() // (defer MainWG)
	defer log.Printf("[ORCHESTRATOR2] Exiting orchestrator goroutine (defer MainWG)")
	// Start timer goroutine for fallback processing
	// Main monitoring loop
	sleep := 1000 * 1000 // @AI: DO NOT CHANGE THIS!!!!
	ShutDownCounter := DefaultShutDownCounter
	wantShutdown := false
	var shutdownSeen time.Time // when the shutdown was first seen (for the wait log)
	newSleep := sleep
	wake := time.NewTimer(time.Duration(sleep/2) * time.Microsecond)
	defer wake.Stop()
	for {
		// Sleep briefly to avoid busy waiting
		// the adaptive sleep, cut short when a group's batch is full (kickFull)
		wake.Reset(time.Duration(sleep/2) * time.Microsecond)
		select {
		case <-o.batch.kickFull:
		case <-wake.C:
		}
		// Check all channels for threshold breaches
		hasWork := o.checkThresholds()
		//log.Printf("[ORCHESTRATOR2] Current sleep interval: (%d ms) hasWork=%t", sleep, hasWork)
		if o.batch.db.IsDBshutdown() {
			sleep = 250 * 1000 // 250 ms
			if !wantShutdown {
				wantShutdown = true
				shutdownSeen = time.Now()
				log.Printf("[ORCHESTRATOR2] Database shutdown detected: waiting for pending work before exit")
			}
			if !o.batch.CheckNoMoreWorkInMaps() {
				ShutDownCounter = DefaultShutDownCounter
				// once per shutdownLogInterval; CheckNoMoreWorkInMaps names the work (rate-limited too)
				if shutdownLogLimiter.allow("orchestrator2-wait") {
					log.Printf("[ORCHESTRATOR2] Shutdown still waiting for pending work (%v since shutdown detected)", time.Since(shutdownSeen).Round(time.Second))
				}
				continue
			} else {
				ShutDownCounter--
			}
			if ShutDownCounter <= 0 && !hasWork {
				return
			}
		}
		if !wantShutdown {
			if !hasWork {
				// Exponential backoff with jitter - ensure minimum increment of 2ms
				newSleep = int(float64(sleep) * 1.005) // +0.5%
				if newSleep <= sleep {
					newSleep = sleep + 100 // Force at least 100 micros increment: example if we hit 5ms and we have no more work 5ms * 1.05 results still in 5 and we will turn like crazy in cycles!
				}
				sleep = newSleep
				if sleep > 1000*1000 { // @AI: DO NOT CHANGE THIS!!!!
					sleep = 1000 * 1000 // @AI: DO NOT CHANGE THIS!!!!
				} // @AI: DO NOT CHANGE THIS!!!!
			} else {
				// Fast recovery when work is found
				sleep = sleep / 4   // @AI: DO NOT CHANGE THIS!!!!
				if sleep < 8*1000 { // @AI: DO NOT CHANGE THIS!!!!
					sleep = 8 * 1000 // @AI: DO NOT CHANGE THIS!!!!
				}
			}
		}
	}
}

// checkThresholds monitors all channels and sends notifications when thresholds are exceeded
func (o *BatchOrchestrator) checkThresholds() (haswork bool) {
	tasksToProcess := make(chan *BatchTasks, 128) // Use buffered channel to avoid blocking
	o.batch.GMux.RLock()
fillQ:
	for _, task := range o.batch.TasksMap {
		task.Mux.RLock()
		if task.BATCHprocessing || len(task.BATCHchan) < o.batch.maxDBbatch {
			task.Mux.RUnlock()
			continue
		}
		task.Mux.RUnlock()
		select {
		case tasksToProcess <- task:
		default:
			// chan full
			break fillQ
		}
	}
	o.batch.GMux.RUnlock()
	close(tasksToProcess)
	if len(tasksToProcess) == 0 {
		return false // No tasks to process
	}
	//log.Printf("[ORCHESTRATOR] Checking %d groups for threshold breaches", len(tasksToProcess))

	totalQueued := 0
	batchCount := 0
	for task := range tasksToProcess {
		batchCount = len(task.BATCHchan)
		if batchCount == 0 {
			continue // skip empty channels
		}
		totalQueued += batchCount

		if batchCount >= o.batch.maxDBbatch {
			haswork = true
			task.Mux.Lock()
			if task.BATCHprocessing {
				//log.Printf("[ORCHESTRATOR] Group '%s' has %d articles but already processing", *task.Newsgroup, batchCount)
				task.Mux.Unlock()
				continue
			}
			task.BATCHprocessing = true
			task.Mux.Unlock()

			if !o.batch.LockLimitChan() {
				/*
					log.Printf("[ORCHESTRATOR] Threshold exceeded for group '%s': %d articles (threshold: %d) LimitChan acquisition failed, retry later",
						*task.Newsgroup, batchCount, sq.maxDBbatch)
				*/
				//log.Printf("[BATCH-PROC] LimitChan acquisition failed for group '%s', resetting processing flag", *task.Newsgroup)
				task.Mux.Lock()
				task.BATCHprocessing = false
				task.Mux.Unlock()
				return true
			} else {
				//log.Printf("[BATCH-BIG] Threshold exceeded for group '%s': %d articles (threshold: %d)", *task.Newsgroup, batchCount, sq.maxDBbatch)
				go o.batch.processNewsgroupBatch(task)
				totalQueued -= batchCount
			}
		} else if batchCount > 0 {
			// Log groups with pending work but below threshold
			/*
				log.Printf("[ORCHESTRATOR-PENDING] Group '%s' has %d articles (below threshold: %d)",
					*task.Newsgroup, batchCount, sq.maxDBbatch)
			*/
		}
	} // end for

	/*
		if totalQueued > 0 {
			log.Printf("[ORCHESTRATOR] Total articles queued across all groups: %d", totalQueued)
		}
	*/

	return haswork
}

// BatchDivider reads incoming articles from dividerChan and routes them to the appropriate
// per-newsgroup channel. It also enforces the global MaxQueued limit to prevent overload:
// every article is counted in sq.queued before it enters a BATCHchan (processNewsgroupBatch
// subtracts what it drained), and above 80 % of MaxQueued it waits until the live count is
// down to 20 % (A-db-9). The target task is looked up (and renewed) only after the brake,
// right before the send, so a long brake cannot leave it expired (A-db-5). Each newsgroup
// channel is created lazily on first use.
//
// The brake only throttles: it never writes a group. It cannot deadlock, because every group
// that holds articles is written within the batch wait by its own age (rule (b) of
// BatchInterval), sooner when it is full or a waiter asks for it, so the live count always
// falls to the release point. One brake lasts at most about one batch wait, but a producer
// queued behind several brakes (the captures wait in order) can wait several; a tool with a
// long batch wait sizes MaxQueued so that the brake does not engage in normal operation
// (nntp-fetcher -batch-wait raises -max-queue).
// It returns when the Database's background stop channel is closed (Shutdown).
func (sq *SQ3batch) BatchDivider() {
	stop := sq.db.backgroundStop()
	maxQueue := sq.maxQueued * 80 / 100
	target := sq.maxQueued * 20 / 100
	for {
		var newsgroupPtr *string
		var article *models.Article
		select {
		case <-stop:
			return
		case article = <-sq.dividerChan:
		}
		if article == nil {
			log.Printf("[BATCH-DIVIDER] Received nil task?!")
			continue
		}
		article.Mux.Lock()
		select {
		case newsgroupPtr = <-article.ProcessQueue:
			article.Mux.Unlock()
		default:
			// unreachable (every capture sends its group before the article); the group is
			// unknown, so settle the article as dropped in all its groups: no commit barrier
			// waiter and no shutdown check waits for it for good
			groups := slices.Clone(article.NewsgroupsPtr)
			article.Mux.Unlock()
			log.Printf("Error in BatchDivider, received task (%#v) but no newsgroupPtr", article)
			cancelHistoryReservations([]*models.Article{article})
			for _, g := range groups {
				sq.settleArticles(g, []*models.Article{article}, true) // commit barrier: never stored
			}
			continue
		}

		sq.GMux.RLock()
		realQueue := sq.queued
		sq.GMux.RUnlock()
		if realQueue >= maxQueue {
			log.Printf("[BATCH-DIVIDER] MaxQueued reached (%d), waiting to enqueue more (current Queue=%d, target=%d)", sq.maxQueued, realQueue, target)
		brake:
			for {
				select {
				case <-stop:
					cancelHistoryReservations([]*models.Article{article})
					sq.settleArticles(newsgroupPtr, []*models.Article{article}, true) // commit barrier: never stored
					return
				case <-time.After(16 * time.Millisecond):
				}
				sq.GMux.RLock()
				realQueue = sq.queued
				sq.GMux.RUnlock()
				if realQueue <= target {
					break brake
				}
			}
		}
		// Look the task up only now, after the brake: it is in TasksMap with a renewed expiry.
		tasks := sq.dividerTasks(*newsgroupPtr)
		// Count before the send: a batch that drains the article right away must not
		// subtract it before it was added.
		sq.GMux.Lock()
		sq.queued++
		sq.GMux.Unlock()
		select {
		case tasks.BATCHchan <- article:
		default:
			// the group's channel is full: wake orchestrator 2, then wait for room
			kick(sq.kickFull)
			select {
			case tasks.BATCHchan <- article:
			case <-stop:
				sq.GMux.Lock()
				sq.queued--
				sq.GMux.Unlock()
				cancelHistoryReservations([]*models.Article{article})
				sq.settleArticles(newsgroupPtr, []*models.Article{article}, true) // commit barrier: never stored
				return
			}
		}
		// dividerTasks set pendingSince before the send; a writer that emptied the channel in
		// between cleared it, so set it again now that the article is in the channel
		tasks.Mux.Lock()
		if tasks.pendingSince.IsZero() {
			tasks.pendingSince = time.Now()
		}
		tasks.Mux.Unlock()
		if len(tasks.BATCHchan) >= sq.maxDBbatch {
			kick(sq.kickFull) // a full batch is waiting: write it now
		}
	}
}

// batchChanCap is the capacity of a group's BATCHchan: batchChanBatches batches, but never
// more than maxQueued, since the MaxQueued brake keeps the total over all groups below that
// and the buffer is allocated for every group that receives an article.
func (sq *SQ3batch) batchChanCap() int {
	return min(sq.maxDBbatch*batchChanBatches, sq.maxQueued)
}

// dividerTasks returns the task of newsgroup that BatchDivider sends into: it is in TasksMap,
// its BATCHchan exists and its expiry was renewed under GMux, so ExpireCache cannot remove it
// between this call and the send (A-db-5).
func (sq *SQ3batch) dividerTasks(newsgroup string) *BatchTasks {
	for {
		tasks := sq.GetOrCreateTasksMapKey(newsgroup)
		sq.GMux.RLock()
		if sq.TasksMap[newsgroup] != tasks {
			// expired between the lookup and here: look it up again
			sq.GMux.RUnlock()
			continue
		}
		tasks.Mux.Lock()
		if tasks.BATCHchan == nil {
			tasks.BATCHchan = make(chan *models.Article, sq.batchChanCap())
		}
		if tasks.pendingSince.IsZero() {
			tasks.pendingSince = time.Now() // the article about to be sent starts the batch wait
		}
		tasks.Expires = time.Now().Add(120 * time.Second)
		tasks.Mux.Unlock()
		sq.GMux.RUnlock()
		return tasks
	}
}
