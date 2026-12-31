package processor

import (
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/textproto"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

var LOOPS_PER_GROUPS = 1

type BatchQueue struct {
	Mutex sync.RWMutex
	GetQ  chan *BatchItem      // Channel to get articles for processing
	Check chan *string         // Channel to check newsgroups
	TodoQ chan *nntp.GroupInfo // Channel to do newsgroups
}

type GroupBatch struct {
	ReturnQ chan *BatchItem // Per-group channel to hold batch items to return
}

type BatchItem struct {
	MessageID  *string
	ArticleNum int64
	GroupName  *string
	Article    *models.Article
	Error      error
	ReturnQ    chan *BatchItem // Channel to return processed items
	// Stop is closed when the DownloadArticles run of the item returned (nil: never). The
	// download worker passes it to Pool.GetArticleStop: an item of a run that is gone is not
	// fetched, and one in flight has its connection closed, so no slot stays pinned.
	Stop <-chan struct{}
	// Skip is closed when the run drains (a record-mode silent stop): a worker that takes the
	// item afterwards does not fetch it (Skipped) and hands it back with nntp.ErrArticleStopped;
	// items already in flight finish. nil: never.
	Skip <-chan struct{}
	// Reused: the article is a crosspost already stored in another group (reuseStoredArticle),
	// not fetched from the provider: it says nothing about the provider's health.
	Reused bool
}

// FetchBatchItem is what a download worker does with an item from Batch.GetQ: nothing when the
// item's run drains (Skipped: nntp.ErrArticleStopped), else the ARTICLE through pool, by
// message-id and, when the provider has none, by its number; ended when the run returns
// (item.Stop). While all connections are busy (nntp.ErrPoolWaitTimeout) it goes on waiting for
// one: the article was not asked for yet.
func FetchBatchItem(pool *nntp.Pool, item *BatchItem) (*models.Article, error) {
	for !item.Skipped() {
		article, err := fetchListed(pool, item.MessageID, *item.GroupName, item.ArticleNum, item.Stop)
		if !errors.Is(err, nntp.ErrPoolWaitTimeout) {
			return article, err
		}
	}
	return nil, nntp.ErrArticleStopped
}

// articleTries is how often askListed asks for an article when the connection breaks or hangs
// meanwhile. Not more: the article itself can be the reason.
const articleTries = 3

// askListed is Pool.GetListedArticle, asked again on another connection when this one broke. The
// idle ones are closed before the last try: after a restart of the server they are dead as well.
func askListed(pool *nntp.Pool, id *string, group string, num int64, stop <-chan struct{}) (article *models.Article, err error) {
	for try := range articleTries {
		if try == articleTries-1 {
			pool.CloseIdleConns()
		}
		if article, err = pool.GetListedArticle(id, group, num, true, stop); !connectionBroke(err) {
			break
		}
	}
	return article, err
}

// connectionBroke reports whether err is a connection that ended or hung during an ARTICLE. No
// connection at all (nntp.ErrNoConnection) is none of it: the pool has waited for one already.
func connectionBroke(err error) bool {
	var op *net.OpError
	return !errors.Is(err, nntp.ErrNoConnection) && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.As(err, &op) || errors.Is(err, nntp.ErrArticleTimeout))
}

// fetchListed fetches the article a provider lists as id, number num of group. When the answer
// carries another message-id, the number decides: nntp.perl.org and news.php.net list some
// articles under an id of their own ("<group-number@host>"). The same article there is the
// listed one and comes back under the id it carries; any other answer keeps the listed id, and
// the caller drops it (sameMessageID).
func fetchListed(pool *nntp.Pool, id *string, group string, num int64, stop <-chan struct{}) (*models.Article, error) {
	article, err := askListed(pool, id, group, num, stop)
	if err != nil || num <= 0 {
		return article, err
	}
	carried := fetchedMsgIDHeader(article.HeadersJSON)
	if sameMessageID(carried, *id) || !common.ValidMessageID(carried) {
		return article, nil
	}
	var none string
	byNumber, err := askListed(pool, &none, group, num, stop)
	if errors.Is(err, nntp.ErrArticleNotFound) {
		return article, nil
	}
	if err != nil {
		return nil, err
	}
	byNumber.MessageID = *id
	if fetchedMsgIDHeader(byNumber.HeadersJSON) == carried {
		byNumber.MessageID = carried
	}
	return byNumber, nil
}

// Skipped reports whether the item's run drains and the item must not be fetched (Skip).
func (it *BatchItem) Skipped() bool {
	if it == nil || it.Skip == nil {
		return false
	}
	select {
	case <-it.Skip:
		return true
	default:
		return false
	}
}

// errDownloadLocal marks a DownloadArticles item failure of this side (a group DB lookup),
// not of the provider.
var errDownloadLocal = errors.New("local failure")

// runHealth tracks the provider's answers during one DownloadArticles run (runHealth.failed):
// articles in a row whose connection hung or broke (connectionBroke) since the last real upstream
// answer, and the answers at all.
type runHealth struct {
	limit     int   // downloadConsecutiveLimit of the run
	record    bool  // record mode: broken connections do not stop the run
	broken    int   // connectionBroke items since the last answer
	answers   int64 // upstream ARTICLE answers: an article, or 430/451
	completed int64 // upstream ARTICLE items done: answers and provider failures
}

// healthVerdict is what runHealth.failed decides for the run.
type healthVerdict int

const (
	healthGoOn         healthVerdict = iota // record the item for a retry, go on
	healthOutage                            // no connection for an article: the provider is down
	healthHung                              // limit broken connections in a row: it hangs or hangs up on everything
	healthSilentRecord                      // record mode, no answer after downloadRecordSilentFactor x limit items
)

// downloadRecordSilentFactor: a record-mode run (downloadStallRunsForRecord) stops when the
// provider answered none of the first downloadRecordSilentFactor x downloadConsecutiveLimit
// ARTICLEs, instead of waiting out the whole range (range x read timeout / MaxConns, a row per
// article). It records those failures and moves the cursor past the part of the range that
// has its outcomes (silentAdvance), so a long hung prefix is passed chunk by chunk. Hung
// articles among answered ones still complete the run.
const downloadRecordSilentFactor = 4

// answered counts a real upstream ARTICLE answer (an article, or 430/451).
func (h *runHealth) answered() {
	h.broken = 0
	h.answers++
	h.completed++
}

// article counts a returned article: an upstream answer unless it was a locally reused
// crosspost, which neither resets nor counts anything.
func (h *runHealth) article(reused bool) {
	if !reused {
		h.answered()
	}
}

// failed counts a failed item and decides for the run. A local failure (errDownloadLocal) or
// all pool slots busy (nntp.ErrPoolWaitTimeout) is not about the provider and counts nothing.
func (h *runHealth) failed(err error) healthVerdict {
	if errors.Is(err, errDownloadLocal) || errors.Is(err, nntp.ErrPoolWaitTimeout) {
		return healthGoOn
	}
	h.completed++
	switch {
	case errors.Is(err, nntp.ErrNoConnection):
		// the article was never asked for (the pool has waited, BackendConfig.ReconnectFor): the
		// progress must not pass it
		return healthOutage
	case connectionBroke(err):
		h.broken++
		if h.broken >= h.limit && !h.record {
			return healthHung
		}
	}
	if h.record && h.answers == 0 && h.completed >= int64(downloadRecordSilentFactor*h.limit) {
		return healthSilentRecord
	}
	return healthGoOn
}

var ErrUpToDate = fmt.Errorf("up2date")
var errIsDuplicateError = fmt.Errorf("isDup")

// CommitWaitTimeout bounds how long DownloadArticles waits for the batch writer to commit the
// articles of a run before it records the progress (commit barrier, A-tools-5b). On a timeout
// the progress is held back and the next run fetches the range again (stored articles are
// skipped by the message-id lookup).
var CommitWaitTimeout = 5 * time.Minute

// downloadStallFloor is the shortest time a DownloadArticles run waits without a finished item
// (stored, duplicate, not found or failed) before it gives up without writing progress. The
// limit actually used is downloadStallLimit. A var for the tests.
var downloadStallFloor = 60 * time.Second

// downloadStallMargin is added in downloadStallLimit: the time a worker may need besides the
// bounded steps (taking the item, writing the command, the hand-back).
const downloadStallMargin = 30 * time.Second

// downloadConsecutiveMin is the smallest limit of downloadConsecutiveLimit (one fetcher at a
// time, as in the retry pass).
const downloadConsecutiveMin = 3

// downloadNotRequested reports whether an item failed before its ARTICLE was sent: no
// connection, an expired login (480) or all pool slots busy.
func downloadNotRequested(err error) bool {
	return errors.Is(err, nntp.ErrNoConnection) || errors.Is(err, nntp.ErrAuthRequired) || errors.Is(err, nntp.ErrPoolWaitTimeout)
}

// runOutcomes tracks, for a record-mode silent stop, every article number the XHDR listing of
// a DownloadArticles run named (listed, recorded by the listing tee before the feeder sees
// it) and which of them have their outcome (done: the processing loop received the item:
// stored, duplicate, 430/451, failed and recorded, rejected; not a skipped item and not one
// that was never requested). A number listed twice marks the listing a duplicate. Both sets
// are bounded by the range of one run (at most MaxBatchSize numbers, the fetcher's batch);
// only record-mode runs keep them (enabled), a normal run never checkpoints partially.
type runOutcomes struct {
	mu        sync.Mutex
	enabled   bool
	listedSet map[int64]struct{}
	doneSet   map[int64]struct{}
	duplicate bool
	count     int64 // numbers listed so far (listing progress for waitListing)
}

func newRunOutcomes(enabled bool) *runOutcomes {
	r := &runOutcomes{enabled: enabled}
	if enabled {
		r.listedSet, r.doneSet = make(map[int64]struct{}), make(map[int64]struct{})
	}
	return r
}

// listed records n as named by the listing (the tee).
func (r *runOutcomes) listed(n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.count++
	if !r.enabled {
		return
	}
	if _, ok := r.listedSet[n]; ok {
		r.duplicate = true
	}
	r.listedSet[n] = struct{}{}
}

// listedCount returns how many numbers the listing named so far.
func (r *runOutcomes) listedCount() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.count
}

// done records that n has its outcome. n <= 0 is ignored.
func (r *runOutcomes) done(n int64) {
	if n <= 0 || !r.enabled {
		return
	}
	r.mu.Lock()
	r.doneSet[n] = struct{}{}
	r.mu.Unlock()
}

// checkpoint returns how far a silent stop may move the cursor of the range start..listEnd
// whose listing is complete (every listed number is known, in whatever order it came): to
// just below the smallest listed number without an outcome, or to listEnd when all have one.
// A listing that named a number twice gets no partial checkpoint (start-1): which of its items
// has the outcome is not clear. A run without the sets (not record mode) gets none either.
func (r *runOutcomes) checkpoint(start, listEnd int64) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.duplicate || !r.enabled {
		return start - 1
	}
	cp := listEnd
	for n := range r.listedSet {
		if _, ok := r.doneSet[n]; !ok && n-1 < cp {
			cp = n - 1
		}
	}
	if cp < start-1 {
		cp = start - 1
	}
	return cp
}

// effectiveReadTimeout returns the per-Read timeout of b's connections: ReadTimeout, 0 for
// the client default, and 0 for none when it is < 0.
func effectiveReadTimeout(b *nntp.BackendConfig) time.Duration {
	if b == nil {
		return nntp.DefaultClientReadTimeout
	}
	b.Mux.Lock()
	rt := b.ReadTimeout
	b.Mux.Unlock()
	switch {
	case rt == 0:
		return nntp.DefaultClientReadTimeout
	case rt < 0:
		return 0
	}
	return rt
}

// waitListing waits until stop for the XHDR listing of a run to end: the listing tee is done
// (teeDone: every listed number is recorded) and the XHDR result arrived on errChan. It gives
// up when the listing makes no progress (progress, the numbers listed so far, does not grow)
// for idle (the read timeout of the connection: XHDR itself fails after it; <= 0: no read
// timeout, no bound but stop). It returns the end of the listed range (end, or the last
// number of an XHDR continuation limit) and whether the listing is complete.
func waitListing(teeDone <-chan struct{}, errChan <-chan error, end int64, idle time.Duration, progress func() int64, stop <-chan struct{}) (int64, bool) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	last, lastChange := progress(), time.Now()
	idleOver := func() bool {
		if n := progress(); n != last {
			last, lastChange = n, time.Now()
			return false
		}
		return idle > 0 && time.Since(lastChange) > idle
	}
	teeOpen := true
	var err error
wait:
	for {
		if teeOpen {
			select {
			case <-teeDone:
				teeOpen = false
				continue
			case <-tick.C:
			case <-stop:
				return end, false
			}
		} else {
			select {
			case err = <-errChan:
				break wait
			case <-tick.C:
			case <-stop:
				return end, false
			}
		}
		if idleOver() {
			return end, false
		}
	}
	var limited *nntp.XHdrContinuationLimit
	switch {
	case err == nil:
		return end, true
	case errors.As(err, &limited):
		return limited.Last, true
	}
	return end, false
}

// silentAdvance is the checkpoint of a record-mode run stopped by healthSilentRecord (the
// provider answered nothing): after the commit barrier for the articles this run queued, it
// records the run's failures (the timed-out ids, 0 attempts, normal backoff) and moves the
// cursor to checkpoint, the end of the part of the range whose items all have their outcome,
// in one transaction (CheckpointStalled), which also starts the stall row of the rest at
// checkpoint+1 with downloadStallRunsForRecord stops, so the next run continues in record mode.
// So a hung prefix of a range is passed chunk by chunk instead of stopping every record-mode
// run at the same place, and a provider that hangs on everything costs about
// downloadRecordSilentFactor x limit rows per record-mode run. When checkpoint does not pass
// start (an incomplete listing, a number listed twice, or the first item without an outcome),
// only the failures are recorded and the cursor stays. After a
// shutdown signal nothing is written. Errors are logged.
func (proc *Processor) silentAdvance(newsgroup, providerName string, mark database.CommitMark, progressDB *database.ProgressDB, checkpoint, start, gots int64, stop <-chan struct{}, failures map[string]string) {
	if common.WantShutdown() {
		return // like the normal path: no progress after a shutdown signal
	}
	if checkpoint < start {
		if err := progressDB.RecordFetchFailures(providerName, newsgroup, failures); err != nil {
			log.Printf("DownloadArticles: '%s' record mode: recording %d failures failed: %v", newsgroup, len(failures), err)
		}
		log.Printf("DownloadArticles: '%s' record mode: no part of the range from %d can be passed, progress kept (%d retries recorded)", newsgroup, start, len(failures))
		return
	}
	if gots > 0 {
		var sq *database.SQ3batch
		if proc.DB != nil {
			sq = proc.DB.Batch
		}
		if werr := downloadWaitCommitted(sq, mark, stop, CommitWaitTimeout); werr != nil {
			log.Printf("DownloadArticles: '%s' record mode: articles not committed, progress kept: %v", newsgroup, werr)
			return
		}
	}
	// the rest of the range stays in record mode: the next chunk of a long hung part is passed
	// by the next run, not after downloadStallRunsForRecord more stopped runs
	if err := progressDB.CheckpointStalled(providerName, newsgroup, checkpoint, failures, downloadStallRunsForRecord, time.Now()); err != nil {
		log.Printf("DownloadArticles: '%s' record mode: checkpoint to %d failed: %v", newsgroup, checkpoint, err)
		return
	}
	log.Printf("DownloadArticles: '%s' record mode: provider answered nothing, progress moved past the part with outcomes to %d (%d retries recorded)", newsgroup, checkpoint, len(failures))
}

// downloadConsecutiveLimit returns how many articles in a row whose connection hung or broke
// (connectionBroke), with no answered ARTICLE (an article, or 430/451) in between, stop a run of
// parallel concurrent fetchers: max(downloadConsecutiveMin, 2 x parallel + 1). The provider hangs on
// everything then, and the run stops like an expired login: progress kept, nothing recorded.
// Fewer are recorded for retries (forward rows count no attempt) and the run goes on.
//
// The count is in completion order. With parallel fetchers, up to parallel articles are in
// flight when the last answer comes, and timeouts complete a read timeout after their start,
// so a few scattered hung articles can complete one after another with no answer between
// them (nntp.perl.org, 2 connections: 1122, 1124 and 1125 hang, 1123 answers; the three
// timeouts complete in a row). Scaling with the parallelism keeps such ranges completing: a
// row of 2 x parallel + 1 completions without an answer needs more than parallel hung
// articles in a row in the order they were handed out (all fetchers busy on hung articles,
// at least twice over), which is what a provider that hangs on everything does.
func downloadConsecutiveLimit(parallel int) int {
	k := 2*parallel + 1
	if k < downloadConsecutiveMin {
		k = downloadConsecutiveMin
	}
	return k
}

// downloadStallRunsForRecord: after this many runs stopped at the same range start with
// healthHung (database fetch_stalls), the next run of that range is in record mode: such
// articles are per-article failures (fetch_retries, with the retry backoff), the
// run does not stop for them, completes and moves the progress. So a long run of hung
// articles inside a good group costs a few stopped runs, not the group's cursor for good.
const downloadStallRunsForRecord = 3

// downloadRecordMode reports whether the run of provider/group from start is in record mode
// (downloadStallRunsForRecord stops counted at start) and logs it once. A nil progressDB or a
// read error means no record mode.
func (proc *Processor) downloadRecordMode(progressDB *database.ProgressDB, provider, group string, start, end int64) bool {
	if progressDB == nil {
		return false
	}
	stops, err := progressDB.FetchStalls(provider, group, start)
	if err != nil {
		log.Printf("DownloadArticles: '%s' %v", group, err)
		return false
	}
	if stops < downloadStallRunsForRecord {
		return false
	}
	log.Printf("DownloadArticles: provider '%s' group '%s' range %d-%d in record mode after %d stopped runs: articles without an answer are recorded as retries", provider, group, start, end, stops)
	return true
}

// satAdd adds non-negative durations, saturating at the largest Duration instead of
// overflowing.
func satAdd(ds ...time.Duration) time.Duration {
	var sum time.Duration
	for _, d := range ds {
		if d > 0 && sum > time.Duration(math.MaxInt64)-d {
			return time.Duration(math.MaxInt64)
		}
		sum += d
	}
	return sum
}

// downloadStuckLogEvery is how often a run without progress logs "Stuck?" after the first one.
const downloadStuckLogEvery = 30 * time.Second

// downloadStallLimit returns how long a DownloadArticles run over backend b may go without a
// finished item before it gives up without writing progress, or 0 for no limit.
//
// The limit is above the longest time one item can take while every step is bounded: the wait
// for a pool slot (PoolWaitTimeout), a connect (ConnectTimeout per step, counted twice for the
// greeting and the login), the whole ARTICLE exchange (BackendConfig.ArticleDeadline, which
// also bounds a reply that drips below the read timeout) by id and by number, all that
// articleTries times, a lost connection (ReconnectFor) and downloadStallMargin, at least
// downloadStallFloor; the sum saturates. (Not counted: a one-line reply, e.g. to GROUP, that
// drips for many minutes as well.) So an article that hangs or drips ends as a
// per-article error (nntp.ErrArticleTimeout, recorded in fetch_retries) and the run goes on
// and writes its progress. With a limit below the read timeout the run was given up first,
// and every later run fetched the same range again and hung on the same article (seen with
// nntp.perl.org: 60 s limit, 2 min read timeout).
//
// A step configured without a deadline (ConnectTimeout < 0, PoolWaitTimeout < 0, no ARTICLE
// deadline: ArticleTimeout < 0, or ReadTimeout < 0 with an unlimited article budget) may take
// any time by configuration: then there is no limit (0) and the run waits for its items. A 0
// setting means the client's default, as in the client.
func downloadStallLimit(b *nntp.BackendConfig) time.Duration {
	if b == nil {
		return downloadStallFloor
	}
	ad := b.ArticleDeadline()
	b.Mux.Lock() // Connect writes the ConnectTimeout default under it
	ct, pw := b.ConnectTimeout, b.PoolWaitTimeout
	b.Mux.Unlock()
	if ad <= 0 || ct < 0 || pw < 0 {
		return 0
	}
	if ct == 0 {
		ct = config.DefaultConnectTimeout
	}
	if pw == 0 {
		pw = nntp.DefaultPoolWaitTimeout
	}
	try := satAdd(pw, ct, ct, ad, ad)
	limit := satAdd(try, try, try, b.ReconnectFor, downloadStallMargin) // articleTries
	if limit < downloadStallFloor {
		limit = downloadStallFloor
	}
	return limit
}

//var BatchItemDuplicateError = &BatchItem{Error: errIsDuplicateError}

// newDownloadRun returns the return queue of one DownloadArticles run. Every run gets its own
// queue (A-intake-11): results that arrive after a run returned (timeout, shutdown) can no longer
// land in a queue shared with the next run of the same group, and the queue is released with
// the run.
func newDownloadRun() *GroupBatch {
	return &GroupBatch{ReturnQ: make(chan *BatchItem, MaxBatchSize)}
}

// downloadLookupMsgIds is the batched dupe check of the DownloadArticles feeder: the set of
// those of msgids that groupDB stores, or an error and no set
// (GroupDB.LookupMsgIdsInArticlesDB). A var for the tests.
var downloadLookupMsgIds = func(groupDB *database.GroupDB, msgids []string) (map[string]bool, error) {
	return groupDB.LookupMsgIdsInArticlesDB(msgids)
}

// oversizedInRange returns the article numbers of start-end whose overview :bytes (one XOVER
// of the range) is over the provider's max_art_size: DownloadListed does not request them with
// ARTICLE. nil when the provider has no limit (0 or less) or the XOVER fails: then every article
// is fetched; a missing or unparsable bytes field (0) is fetched too. A provider that answers
// XOVER (the command, not its GROUP) with 500 or 501 gets no further XOVER (Pool.NoXover).
func (proc *Processor) oversizedInRange(newsgroup string, start, end int64) map[int64]bool {
	p := proc.Pool.Backend.Provider
	if p == nil || p.MaxArtSize <= 0 || proc.Pool.NoXover.Load() {
		return nil
	}
	overviews, err := proc.Pool.XOver(newsgroup, start, end, false)
	if err != nil {
		if errors.Is(err, nntp.ErrXoverUnsupported) {
			if proc.Pool.NoXover.CompareAndSwap(false, true) {
				code := 0
				if te := (*textproto.Error)(nil); errors.As(err, &te) {
					code = te.Code
				}
				log.Printf("[FETCHER] %s: XOVER not supported (%d), max_art_size not checked for this provider", p.Name, code)
			}
		} else if !errors.Is(err, nntp.ErrNoArticlesInRange) {
			log.Printf("[FETCHER] %s: XOVER %d-%d for max_art_size failed, fetching every article: %v", newsgroup, start, end, err)
		}
		return nil
	}
	var oversized map[int64]bool
	for _, ov := range overviews {
		if ov.Bytes > int64(p.MaxArtSize) {
			if oversized == nil {
				oversized = make(map[int64]bool)
			}
			oversized[ov.ArticleNum] = true
		}
	}
	return oversized
}

// feedDownloadRun is the feeder of one DownloadArticles run. It works on chunks of the
// listing in three steps: collect (collectListing: the lines received from xhdrChan until the
// channel closes or maxLines lines are held; the listing of one fetcher range is at most
// -max-batch lines, so one chunk), then check and queue (checkAndQueue: ONE lookup for all
// message-ids of the chunk, then prepare(hdr, stored) and the send per line, in listing
// order). A duplicate (Error set) or an item that already carries its article goes straight
// to returnQ, any other item goes to getQ (the fetcher's download workers answer on
// item.ReturnQ). A nil item is skipped. Every successful send increments handed.
//
// When runDone is closed or a shutdown is requested, it stops queueing: the lookup and
// prepare (which use the group DB that the run closes after runDone) are not called again,
// an item prepared but not sent has its message-id cache entry released (resetLateMsgID),
// and stopped is closed. stopped is also closed when xhdrChan closes and when the lookup
// fails. In every case it then keeps receiving and discarding from xhdrChan until the channel
// is closed, because XHdrStreamed blocks on a full channel and has no stop channel of its own.
//
// It returns the number of queued items (duplicates not counted), whether every entry of
// xhdrChan was handed on (false after runDone, a shutdown or a failed lookup) and the error of
// a failed lookup (nothing of that chunk is queued; the caller fails the run).
//
// Single-sender invariant (plan fetcher-group-routing): this is the only sender on Batch.GetQ,
// and it never sends after stopped is closed. DownloadArticles waits for stopped before it
// returns, so once every DownloadArticles call of a provider pass has returned nobody can send
// on that pass's GetQ any more: cmd/nntp-fetcher runPass then closes it and the next pass gets
// a fresh BatchQueue. A new sender on Batch.GetQ, or a DownloadArticles path that returns
// without waiting for stopped, breaks that close (send on closed channel); see
// TestDLArtPassSwapFeederJoined.
func feedDownloadRun(xhdrChan <-chan nntp.HeaderLine, runDone <-chan struct{}, stopped chan<- struct{}, returnQ, getQ chan<- *BatchItem, maxLines int, lookup func(msgids []string) (map[string]bool, error), prepare func(hdr nntp.HeaderLine, stored bool) *BatchItem, handed *atomic.Int64) (queued int64, complete bool, err error) {
	defer func() {
		for range xhdrChan {
			// discard: the run is gone, only unblock the XHDR reader
		}
	}()
	defer close(stopped) // runs before the discard loop
	for {
		lines, closed, ok := collectListing(xhdrChan, runDone, maxLines)
		if !ok {
			return queued, false, nil
		}
		if len(lines) > 0 {
			n, ok, err := checkAndQueue(lines, runDone, returnQ, getQ, lookup, prepare, handed)
			queued += n
			if err != nil {
				return queued, false, err
			}
			if !ok {
				return queued, false, nil
			}
		}
		if closed {
			return queued, true, nil
		}
	}
}

// collectListing is the collect step of feedDownloadRun: it receives lines from xhdrChan until
// the channel closes (closed) or maxLines (at least 1) lines are held. ok is false, and no
// lines are returned, when runDone closes or a shutdown is requested first. The lines (at most
// maxLines HeaderLines) are what a chunk holds besides the lookup's id slice and result set.
func collectListing(xhdrChan <-chan nntp.HeaderLine, runDone <-chan struct{}, maxLines int) (lines []nntp.HeaderLine, closed, ok bool) {
	if maxLines < 1 {
		maxLines = 1
	}
	for len(lines) < maxLines {
		select {
		case hdr, more := <-xhdrChan:
			if !more {
				return lines, true, true
			}
			if common.WantShutdown() {
				log.Printf("[FETCHER] DownloadArticles: shutdown while collecting the listing: stopping")
				return nil, false, false
			}
			// "<id> (added by postmaster@...)": the id is what counts, as in sameMessageID
			if id, _, more := strings.Cut(hdr.Value, "> "); more {
				hdr.Value = id + ">"
			}
			lines = append(lines, hdr)
		case <-runDone:
			return nil, false, false
		}
	}
	return lines, false, true
}

// checkAndQueue is the check and queue step of feedDownloadRun for one chunk of the listing
// (lines, in listing order, not empty): one lookup for the message-ids of all lines, then per
// line, in that order, prepare(hdr, stored) and the send of the item (see feedDownloadRun). It
// returns the items queued (duplicates not counted), false when runDone closed or a shutdown
// was requested, and the error of a failed lookup: then nothing of the chunk is prepared or
// queued (a partial set is never used).
func checkAndQueue(lines []nntp.HeaderLine, runDone <-chan struct{}, returnQ, getQ chan<- *BatchItem, lookup func(msgids []string) (map[string]bool, error), prepare func(hdr nntp.HeaderLine, stored bool) *BatchItem, handed *atomic.Int64) (queued int64, ok bool, err error) {
	select {
	case <-runDone:
		return 0, false, nil // never look up (group DB) after runDone
	default:
	}
	msgids := make([]string, len(lines))
	for i := range lines {
		msgids[i] = lines[i].Value
	}
	stored, err := lookup(msgids)
	if err != nil {
		return 0, false, err
	}
	for _, hdr := range lines {
		if common.WantShutdown() {
			log.Printf("[FETCHER] DownloadArticles: shutdown while queueing the listing: stopping")
			return queued, false, nil
		}
		select {
		case <-runDone:
			return queued, false, nil // never call prepare (group DB) after runDone
		default:
		}
		item := prepare(hdr, stored[hdr.Value])
		if item == nil {
			continue
		}
		// Everything this loop still needs from the item is read before the send: once the
		// item is in a queue it belongs to the consumer, which overwrites its fields when
		// it is done (data race otherwise).
		isDup := item.Error == errIsDuplicateError
		target := getQ
		if item.Error != nil || item.Article != nil {
			target = returnQ
		}
		// a select with a ready send and a closed runDone picks at random: check runDone first,
		// so no download is queued for a run that is gone
		select {
		case <-runDone:
			resetLateMsgID(item.MessageID)
			return queued, false, nil
		default:
		}
		select {
		case target <- item:
		case <-runDone:
			resetLateMsgID(item.MessageID)
			return queued, false, nil
		}
		handed.Add(1)
		if !isDup {
			queued++
		}
	}
	return queued, true, nil
}

// drainLateResults receives and drops the results still owed to a DownloadArticles run that has
// returned (A-intake-11): fetcher workers answer on the run's ReturnQ after a timeout, and items
// may still be buffered there. The message-id cache entry of every dropped item is reset to
// CaseError with a 5 s TTL, as the processing loop does for failed items, so a later run can
// fetch the article again. It returns after outstanding items or when shutdownChan is closed.
func drainLateResults(returnQ <-chan *BatchItem, outstanding int64, shutdownChan <-chan struct{}) {
	for ; outstanding > 0; outstanding-- {
		var item *BatchItem
		select {
		case item = <-returnQ:
		case <-shutdownChan:
			return
		}
		if item == nil {
			continue
		}
		resetLateMsgID(item.MessageID)
		item.Article = nil
		item.MessageID = nil
		item.GroupName = nil
		item.Error = nil
		item.ReturnQ = nil
	}
}

// fetchedMsgIDHeader returns the Message-ID header of a fetched article's raw header
// block (models.Article.HeadersJSON, the header lines joined by "\n"), or "" when the
// block has none. DownloadArticles calls it for every downloaded article.
func fetchedMsgIDHeader(headersJSON string) string {
	// The same matcher as the A-intake-3 check (common.HeaderValue): whitespace before
	// the colon and folded continuation lines are handled, so every shape the intake
	// would reject is caught here, once per run, instead of once per article there.
	if headersJSON == "" {
		return ""
	}
	return strings.TrimSpace(common.HeaderValue(strings.Split(headersJSON, "\n"), "Message-ID"))
}

// sameMessageID reports whether the Message-ID header of a fetched article names id. In old
// mails the header holds more than the id ("<id> (sfid-...)" of a spam filter, "<id>+2407",
// "<id> <address>"), a blank or a fold inside it, or no brackets.
func sameMessageID(header, id string) bool {
	h := strings.Join(strings.Fields(header), "")
	return strings.Contains(h, id) || "<"+h+">" == id
}

// resetLateMsgID sets the message-id cache entry of an item that a DownloadArticles run will not
// process to CaseError with a 5 s TTL, as the processing loop does for failed items, so the
// CaseLock taken by the feeder does not block a later run. A nil messageID is ignored.
func resetLateMsgID(messageID *string) {
	if messageID == nil {
		return
	}
	msgIdItem := history.MsgIdCache.GetORCreate(*messageID)
	if msgIdItem != nil && msgIdItem.MessageId == *messageID {
		msgIdItem.Mux.Lock()
		msgIdItem.CachedEntryExpires = time.Now().Add(5 * time.Second)
		msgIdItem.Response = history.CaseError
		msgIdItem.Mux.Unlock()
	}
}

// DownloadArticles fetches full articles and stores them in the articles DB. A Message-ID
// XHDR reply line over 4 KiB (nntp.ErrResponseLineTooLong: the pool closed the connection)
// fails the run without progress; the range is tried again after 10 s, the pause doubling
// on every new hit (10, 20, 40, 80, 160 s). When the next pause would pass 5 minutes the
// range is skipped: the progress moves to end.
func (proc *Processor) DownloadArticles(newsgroup string, DLParChan chan struct{}, progressDB *database.ProgressDB, start int64, end int64, shutdownChan <-chan struct{}) error {
	for pause := 10 * time.Second; ; pause *= 2 {
		var longLine atomic.Bool // the listing itself hit the line cap (not an ARTICLE)
		err := proc.DownloadListed(newsgroup, DLParChan, progressDB, start, end, shutdownChan, func(listIn chan<- nntp.HeaderLine, listing *nntp.XHdrRangeStats) error {
			xerr := proc.Pool.XHdrFetchRangeStats(newsgroup, start, end, listIn, shutdownChan, listing)
			longLine.Store(errors.Is(xerr, nntp.ErrResponseLineTooLong))
			return xerr
		})
		if err == nil || !longLine.Load() {
			return err
		}
		if pause > 5*time.Minute {
			log.Printf("[FETCHER] %s: XHDR %d-%d still sends a line over 4 KiB, range skipped: %v", newsgroup, start, end, err)
			if progressDB == nil || proc.Pool.Backend.Provider == nil {
				return err
			}
			return progressDB.UpdateProgress(proc.Pool.Backend.Provider.Name, newsgroup, end)
		}
		log.Printf("[FETCHER] %s: XHDR %d-%d sent a line over 4 KiB, reply dropped, trying again in %v", newsgroup, start, end, pause)
		select {
		case <-time.After(pause):
		case <-shutdownChan:
			return err
		}
	}
}

// DownloadListed is DownloadArticles with the XHDR listing of start-end from list: it streams
// the listing into listIn, closes listIn and returns the XHDR result, like
// Pool.XHdrFetchRangeStats (cmd/nntp-fetcher replays ranges it listed ahead).
func (proc *Processor) DownloadListed(newsgroup string, DLParChan chan struct{}, progressDB *database.ProgressDB, start int64, end int64, shutdownChan <-chan struct{}, list func(listIn chan<- nntp.HeaderLine, listing *nntp.XHdrRangeStats) error) error {
	if common.WantShutdown() {
		return fmt.Errorf("DownloadArticles: common.WantShutdown() group '%s'", newsgroup)
	}
	if start > end {
		// nothing to list: an empty listing would pass as done and write end (< start) as the
		// progress, moving it backwards
		return fmt.Errorf("DownloadArticles: '%s' empty range %d-%d: nothing listed, progress not updated", newsgroup, start, end)
	}
	//log.Printf("DEBUG-DownloadArticles: ng='%s' called with start=%d end=%d", newsgroup, start, end)
	DLParChan <- struct{}{} // aquire lock
	defer func() {
		<-DLParChan // free slot
	}()

	// per-run return queue (A-intake-11): never shared with another run of this group
	groupBatch := newDownloadRun()
	// commit barrier (A-tools-5b): drops of this group's batches from now on hold the progress back
	commitMark := proc.DB.Batch.CommitMark(newsgroup)

	// Note: We don't shut down the database here as it's shared with the main application
	// progressDB is now passed as parameter to avoid opening/closing for each group

	if proc.Pool == nil {
		return fmt.Errorf("DownloadArticles: NNTP pool is nil for group '%s'", newsgroup)
	}
	//log.Printf("DownloadArticles: ng: '%s' @ (%s)", newsgroup, providerName)
	groupDB, err := proc.DB.GetGroupDB(newsgroup)
	if err != nil {
		log.Printf("Failed to get group DBs for newsgroup '%s': %v", newsgroup, err)
		if groupDB != nil {
			if err := proc.DB.ForceCloseGroupDB(groupDB); err != nil {
				log.Printf("error in DownloadArticles ForceCloseGroupDB err='%v'", err)
			}
			//groupDB.Return(proc.DB) // Return connection even on error
		}
		log.Printf("DownloadArticles: Failed to get group DBs for newsgroup '%s': %v", newsgroup, err)
		return fmt.Errorf("error in DownloadArticles: failed to get group DBs err='%v'", err)
	}
	defer proc.DB.ForceCloseGroupDB(groupDB)
	// runDone is closed when this run returns, before the deferred ForceCloseGroupDB above (LIFO):
	// the feeder stops queueing and no longer touches groupDB, and the results still owed to this
	// run (handed - received) are drained in the background (A-intake-11).
	runDone := make(chan struct{})
	// feedStop stops the feeder (at a record-mode silent stop, or when the run returns); skip
	// makes the download workers skip the items still queued (BatchItem.Skip) while the ones
	// in flight finish (the silent stop's drain).
	feedStop, skip := make(chan struct{}), make(chan struct{})
	var feedStopOnce, skipOnce sync.Once
	stopFeeding := func() { feedStopOnce.Do(func() { close(feedStop) }) }
	skipQueued := func() { skipOnce.Do(func() { close(skip) }) }
	var feederStopped chan struct{} // closed by the feeder once it stops queueing; nil until it starts
	var handed atomic.Int64         // items given to Batch.GetQ or groupBatch.ReturnQ by the feeder
	var received int64              // items taken from groupBatch.ReturnQ by the processing loop
	defer func() {
		close(runDone)
		stopFeeding()
		if feederStopped == nil {
			return
		}
		// bounded by one in-flight lookup; afterwards handed is final and the feeder sends
		// nothing more on Batch.GetQ (the fetcher's pass swap closes it: feedDownloadRun)
		<-feederStopped
		if outstanding := handed.Load() - received; outstanding > 0 {
			go drainLateResults(groupBatch.ReturnQ, outstanding, shutdownChan)
		}
	}()
	if common.WantShutdown() {
		return fmt.Errorf("DownloadArticles: common.WantShutdown() group '%s'", newsgroup)
	}
	//remaining := groupInfo.Last - end
	//log.Printf("DownloadArticles: Fetching XHDR for %s from %d to %d (last known: %d, remaining: %d)", newsgroup, start, end, groupInfo.Last, remaining)
	//toFetch := end - start + 1 // +1 because ranges are inclusive (start=1, end=3 means articles 1,2,3)
	// resolve the main-DB ID once: needed to reuse crossposts stored in other groups
	reuseEnabled := ReuseCrossposts && proc.History.Enabled()
	var currentGroupID int64
	if reuseEnabled {
		if ng, err := proc.DB.MainDBGetNewsgroup(newsgroup); err != nil || ng == nil || ng.ID <= 0 {
			reuseEnabled = false // can not exclude the current group: download everything
		} else {
			currentGroupID = ng.ID
		}
	}
	var reused atomic.Int64 // written by the xhdr goroutine, read at the end
	xhdrChan := make(chan nntp.HeaderLine, MaxBatchSize)
	errChan := make(chan error, 1)
	providerName := ""
	if p := proc.Pool.Backend.Provider; p != nil {
		providerName = p.Name
	}
	// record mode: this range start was stopped downloadStallRunsForRecord times for ARTICLE
	// timeouts in a row; this run records timeouts as retries instead of stopping again
	recordMode := proc.downloadRecordMode(progressDB, providerName, newsgroup, start, end)
	// articles over the provider's max_art_size (overview bytes): never requested, they pass
	// like duplicates; read only by the feeder after this
	oversized := proc.oversizedInRange(newsgroup, start, end)
	var tooBig atomic.Int64 // oversized articles skipped by the feeder
	// the listed article numbers and the ones with an outcome: kept for record mode only
	outcomes := newRunOutcomes(recordMode)
	// The listing passes a tee that records every listed number (runOutcomes.listed) before
	// the feeder sees it, so a record-mode silent stop knows the whole listing. listIn has its
	// own buffer: XHDR completes even while the feeder waits for the download workers. The
	// tee closes xhdrChan when the listing ends (teeDone); the feeder drains xhdrChan until
	// then in every case, so the tee never blocks for good.
	listIn := make(chan nntp.HeaderLine, MaxBatchSize)
	teeDone := make(chan struct{})
	go func() {
		defer close(teeDone)
		defer close(xhdrChan)
		for hdr := range listIn {
			outcomes.listed(hdr.ArticleNum)
			xhdrChan <- hdr
		}
	}()
	//log.Printf("Launch XHdrStreamed: '%s' toFetch=%d start=%d end=%d", newsgroup, toFetch, start, end)
	// listing: the reply lines the listing dropped; written by the XHDR goroutine, read only
	// after its result was received from errChan
	var listing nntp.XHdrRangeStats
	go func() {
		// returns once the stream ended: a cut-off stream is an error, not a complete range
		errChan <- list(listIn, &listing)
	}()

	//log.Printf("DownloadArticles: XHDR is fetching %d msgIds ng: '%s' (%d to %d)", len(messageIDs), newsgroup, start, end)
	releaseChan := make(chan struct{}, 1)
	notifyChan := make(chan int64, 1)
	lookupErrChan := make(chan error, 1) // the feeder's failed dupe check: the run fails
	var lookups atomic.Int64             // dupe check lookups of this run (one per listing chunk)
	feederStopped = make(chan struct{})
	go func() {
		// launch to background and feed queue
		//log.Printf("DownloadArticles: Fetching %d articles for group '%s' using %d goroutines", toFetch, newsgroup, proc.Pool.Backend.MaxConns)
		// the dupe check of a listing chunk: one lookup for all its message-ids. A-db-3: a
		// failed lookup is not "not stored"; it fails the run (lookupErrChan), see below
		var listingLocs map[string][]history.Location
		remoteReuse := reuseEnabled && proc.History.IsRemote()
		lookup := func(msgids []string) (map[string]bool, error) {
			lookups.Add(1)
			stored, err := downloadLookupMsgIds(groupDB, msgids)
			if err == nil && remoteReuse {
				listingLocs, err = proc.History.LookupListing(msgids, feedStop)
			}
			return stored, err
		}
		prepareItem := func(messageID string, stored, tooLarge bool) *BatchItem {
			if !common.ValidMessageID(messageID) {
				// never cached or requested (ARTICLE refuses it anyway): skipped like a duplicate
				log.Printf("[FETCHER]: Invalid message ID format (%d bytes): %.80q", len(messageID), messageID)
				return &BatchItem{Error: errIsDuplicateError}
			}
			if stored {
				return &BatchItem{Error: errIsDuplicateError}
			}
			var art *models.Article
			if remoteReuse {
				locs := listingLocs[messageID]
				ids := make([]int64, len(locs))
				for i, l := range locs {
					ids[i] = l.GroupID
				}
				art = proc.reuseGroups(messageID, currentGroupID, newsgroup, ids)
			} else if reuseEnabled {
				art = proc.reuseStoredArticle(messageID, currentGroupID, newsgroup)
			}
			if art == nil && tooLarge {
				// over max_art_size and not reusable: never requested, handled like a
				// duplicate so the progress moves past it
				tooBig.Add(1)
				return &BatchItem{Error: errIsDuplicateError}
			}
			msgIdItem := history.MsgIdCache.GetORCreate(messageID)
			msgIdItem.Mux.Lock()
			msgIdItem.CachedEntryExpires = time.Now().Add(15 * time.Second)
			msgIdItem.Response = history.CaseLock
			msgIdItem.Mux.Unlock()
			if art != nil {
				// crosspost already stored in another group: skip the download.
				// counts as queued, the consumer counts it as gots or errs like a downloaded article.
				art.PathFromLocalCopy = true
				reused.Add(1)
			}
			// without an article the item goes to Batch.GetQ: fetcher/main.go:~L540: for item := range processor.Batch.GetQ
			return &BatchItem{
				MessageID: &msgIdItem.MessageId, // Use pointer to avoid copying
				GroupName: proc.DB.Batch.GetNewsgroupPointer(newsgroup),
				Article:   art,
				Reused:    art != nil, // no upstream ARTICLE: says nothing about the provider
				ReturnQ:   groupBatch.ReturnQ,
				Stop:      runDone, // a worker closes its connection when the run returns
				Skip:      skip,    // a worker skips it once the run drains (silent stop)
			}
		}
		prepare := func(hdr nntp.HeaderLine, stored bool) *BatchItem {
			item := prepareItem(hdr.Value, stored, oversized[hdr.ArticleNum])
			item.ArticleNum = hdr.ArticleNum
			return item
		}
		chunk := int(MaxBatchSize)
		if remoteReuse {
			chunk = min(chunk, 1000)
		}
		queued, complete, lerr := feedDownloadRun(xhdrChan, feedStop, feederStopped, groupBatch.ReturnQ, Batch.GetQ, chunk, lookup, prepare, &handed)
		if lerr != nil {
			// the items of the failed chunk were not queued: the run returns the error
			// (buffered, sent once; nobody reads it after the run returned)
			lookupErrChan <- lerr
			return
		}
		if !complete {
			return // run returned or shutdown: nobody waits for the counts
		}
		//log.Printf("DownloadArticles: XHdr closed, finished feeding batch queue %d articles for group '%s'", queued, newsgroup)
		if queued == 0 {
			releaseChan <- struct{}{}
		} else {
			notifyChan <- queued
		}
	}()
	var dups, lastDups, gots, lastGots, notf, lastNotf, errs, lastErrs, filtered, lastFiltered int64
	var lastListed int64           // listed numbers at the last progress (stall check)
	var failures map[string]string // temporary ARTICLE failures to save with the cursor
	var mismatch int64             // articles the provider served under a foreign Message-ID
	var runStopped error           // set when the provider's login expired, it is down or hangs: stops this group's run
	// the download workers fetch with up to MaxConns connections at once (cmd/nntp-fetcher)
	health := runHealth{limit: downloadConsecutiveLimit(proc.Pool.Backend.MaxConns), record: recordMode}
	var timeoutStop bool // runStopped by healthHung (counted in fetch_stalls)
	var silentStop bool  // runStopped by healthSilentRecord: the part with outcomes is checkpointed
	var draining bool    // after a silent stop: no new items, the ones in flight finish
	// drained reports whether every item the (stopped) feeder handed out came back
	drained := func() bool {
		select {
		case <-feederStopped:
		default:
			return false
		}
		return received >= handed.Load()
	}
	aliveCheck := 5 * time.Second
	// A run without a finished item for stallLimit (0: no limit) is given up. The limit is
	// longer than one item may take (downloadStallLimit): a hung or dripping article returns
	// as a per-article error and the run goes on, instead of the whole run being given up
	// while the exchange is still within its deadlines.
	stallLimit := downloadStallLimit(proc.Pool.Backend)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	startTime := time.Now()
	lastProgress := startTime
	nextCheck := startTime.Add(aliveCheck)
	bulkmode := true
	var gotQueued int64 = -1
	if common.WantShutdown() {
		log.Printf("DownloadArticlesFromDate: common.WantShutdown(): stopping")
		return fmt.Errorf("shutdown requested")
	}
	// Start processing loop
forProcessing:
	for {
		select {
		case gotQueued = <-notifyChan:
		case <-releaseChan:
			//log.Printf("DownloadArticles: releaseChan triggered '%s'", newsgroup)
			// Nothing was queued but duplicates. The feeder has returned, so every item it
			// handed is in groupBatch.ReturnQ already: count the ones not received yet, so
			// dups is complete (the batched check hands a whole range of duplicates at once;
			// a range of only duplicates and a dropped reply line moves the progress only
			// with dups > 0, downloadRangeDone).
			for received < handed.Load() {
				item := <-groupBatch.ReturnQ
				received++
				if item != nil && item.Error == errIsDuplicateError {
					dups++
					outcomes.done(item.ArticleNum)
				}
			}
			break forProcessing
		case lerr := <-lookupErrChan:
			// The dupe check of the listing failed (a local database error): like a failed
			// XHDR, the run fails without progress and without fetch_retries rows (up to
			// -max-batch retries at once would stall the group's forward fetch behind them,
			// though no article failed). The next run lists the range again. Items of an
			// earlier chunk still owed (a listing above maxLines) are drained on return.
			log.Printf("[FETCHER] %s: message-id dupe check of %d-%d failed, progress not updated: %v", newsgroup, start, end, lerr)
			return fmt.Errorf("DownloadArticles: '%s' %d-%d message-id dupe check: %w", newsgroup, start, end, lerr)
		case <-ticker.C:

			/* disabled
			if common.WantShutdown() {
				return fmt.Errorf("DownloadArticles:common.WantShutdown() group '%s'", newsgroup)
			}
			*/
			// Periodically check if we are done or stuck
			if draining && drained() {
				break forProcessing // the silent stop's drain is complete
			}
			if gotQueued > 0 && gots+errs+notf+filtered == gotQueued {
				//log.Printf("OK-DA1: '%s' (dups: %d, gots: %d, notf: %d, errs: %d, gotQueued: %d)", newsgroup, dups, gots, notf, errs, gotQueued)
				break forProcessing // Exit processing loop if all items are processed
			}
			now := time.Now()
			// a listing that still grows is progress too: the feeder checks and queues its
			// items only once the listing (chunk) is complete
			listed := outcomes.listedCount()
			if dups > lastDups || gots > lastGots || notf > lastNotf || errs > lastErrs || filtered > lastFiltered || listed > lastListed {
				lastListed = listed
				lastProgress = now
				nextCheck = now.Add(aliveCheck) // Reset last check time
				lastDups = dups
				lastGots = gots
				lastNotf = notf
				lastErrs = errs
				lastFiltered = filtered
			}

			if nextCheck.Before(now) {
				if common.WantShutdown() {
					return fmt.Errorf("DownloadArticles: got common.WantShutdown() in group '%s'", newsgroup)
				}
				// No progress for a while: log a warning, then again every downloadStuckLogEvery
				log.Printf("DownloadArticles: '%s' Stuck? %d articles processed (%d dups, %d gots, %d notf, %d errs, gotQueued: %d) no progress for %v of %v (since Start=%v)", newsgroup, dups+gots+notf+errs+filtered, dups, gots, notf, errs, gotQueued, now.Sub(lastProgress).Round(time.Second), stallLimit, time.Since(startTime))
				nextCheck = now.Add(downloadStuckLogEvery)
			}
			if stalled := now.Sub(lastProgress); stallLimit > 0 && stalled > stallLimit { // If we are stuck for too long
				log.Printf("DownloadArticles: '%s' Timeout... stopping import: no progress for %v (limit %v)", newsgroup, stalled.Round(time.Second), stallLimit)
				return fmt.Errorf("DownloadArticles: '%s' Timeout... %d articles processed (%d dups, %d got, %d errs)", newsgroup, dups+gots+notf+errs+filtered, dups, gots, errs)
			}

		case item := <-groupBatch.ReturnQ:
			received++
			if item != nil && errors.Is(item.Error, nntp.ErrArticleStopped) {
				// skipped while the run drains: no outcome, nothing recorded
				resetLateMsgID(item.MessageID)
				item.Article, item.MessageID, item.GroupName, item.Error, item.ReturnQ = nil, nil, nil, nil, nil
				errs++
				if draining && drained() {
					break forProcessing
				}
				continue
			}
			// every other received item has its outcome, except one never requested while the
			// run drains (outcomes.done after the classification below)
			var itemNum int64
			hasOutcome := item != nil
			if item != nil {
				itemNum = item.ArticleNum
			}
			//log.Printf("DEBUG-RETURN: received item: Error=%v, Article=%v", item != nil && item.Error != nil, item != nil && item.Article != nil)
			if item == nil || item.Error != nil || item.Article == nil {
				if item != nil {
					if item.MessageID != nil {
						msgIdItem := history.MsgIdCache.GetORCreate(*item.MessageID)
						if msgIdItem != nil && msgIdItem.MessageId == *item.MessageID {
							msgIdItem.Mux.Lock()
							msgIdItem.CachedEntryExpires = time.Now().Add(5 * time.Second)
							msgIdItem.Response = history.CaseError
							msgIdItem.Mux.Unlock()
						}
					}
					switch item.Error {
					case errIsDuplicateError:
						dups++
					case nntp.ErrArticleNotFound:
						notf++
						health.answered() // 430: the provider answered
					case nntp.ErrArticleRemoved:
						notf++
						health.answered() // 451: the provider answered
					default:
						// While the run drains after a silent stop, an item that was never
						// requested (no connection, expired login, all slots busy) has no
						// outcome: no row, and the checkpoint stays below it.
						if draining && downloadNotRequested(item.Error) {
							hasOutcome = false
							errs++
							log.Printf("DownloadArticles: '%s' article %d not requested while draining, the checkpoint stays below it: %v", newsgroup, itemNum, item.Error)
							break // the switch: nothing recorded
						}
						// An expired login (480) hits every following article the same
						// way: retrying the rest of the group only burns a re-dial and a
						// re-login per article and would move the progress past articles
						// that were never fetched. Stop the group run once, keep the
						// progress and let the next run fetch the range again
						// (plan fetcher-hostile-peer, design point 2).
						// (While the run drains after a silent stop every other failure is
						// recorded.)
						if !draining && errors.Is(item.Error, nntp.ErrAuthRequired) {
							errs++
							runStopped = item.Error
							log.Printf("DownloadArticles: '%s' provider authentication expired, stopping group run: %v", newsgroup, item.Error)
							break forProcessing
						}
						// The provider is down (no connection), hangs or hangs up on everything
						// (healthHung) or, in record mode, answers nothing at all: stop the
						// group run once like the 480, keep the progress and record nothing;
						// the next run fetches the range again (runHealth). Otherwise the
						// item is recorded for a retry below (no attempt counted) and the
						// run goes on.
						verdict := health.failed(item.Error)
						if draining {
							verdict = healthGoOn
						}
						switch verdict {
						case healthOutage:
							errs++
							runStopped = item.Error
							log.Printf("DownloadArticles: '%s' no connection to the provider, stopping group run, the next run goes on there: %v", newsgroup, item.Error)
							break forProcessing
						case healthHung:
							errs++
							runStopped = item.Error
							timeoutStop = true
							log.Printf("DownloadArticles: '%s' %d articles in a row without an answer, stopping group run: %v", newsgroup, health.broken, item.Error)
							break forProcessing
						case healthSilentRecord:
							// Record mode and nothing answered: do not wait out the range. The
							// run drains: no new items are handed out, the queued ones are
							// skipped, the ones in flight finish (each bounded by its ARTICLE
							// deadline, a timeout is recorded like this item below). Then the
							// part of the range with outcomes is passed (silentAdvance).
							runStopped = fmt.Errorf("record mode: no ARTICLE answered after %d tries: %w", health.completed, item.Error)
							silentStop, draining = true, true
							stopFeeding()
							skipQueued()
							log.Printf("DownloadArticles: '%s' record mode: the provider answered none of %d ARTICLEs, draining the run, then passing the part with outcomes: %v", newsgroup, health.completed, item.Error)
						}
						// All slots busy (nntp.ErrPoolWaitTimeout: other groups, XHDR and
						// retries share the pool) is local back-pressure, not a provider
						// failure: the article is recorded for a retry like any failure (no
						// attempt counted) and the run goes on.
						if item.MessageID != nil {
							if !errors.Is(item.Error, nntp.ErrInvalidCommandArg) {
								if failures == nil {
									failures = make(map[string]string)
								}
								failures[*item.MessageID] = database.NumberedReason(itemNum, fmt.Sprint(item.Error))
							}
							log.Printf("DownloadArticles: '%s' Error fetching article %s: %v .. continue", newsgroup, *item.MessageID, item.Error)
						} else {
							log.Printf("DownloadArticles: '%s' Error fetching item: %#v .. continue", newsgroup, item)
						}
						errs++
					}
				} else {
					log.Printf("ERROR in DownloadArticles: received nil item (errs %d)", errs)
					errs++
				}
			} else if item.Error == nil && item.Article != nil {
				health.article(item.Reused) // a reused crosspost is no upstream answer
				// A provider whose overview is out of step with its articles answers
				// ARTICLE <id> with another article. ProcessArticle rejects that too
				// (A-intake-3), but once per article; a provider out of step does it for
				// the whole group, so the fetcher drops it here and logs once per run.
				if mid := fetchedMsgIDHeader(item.Article.HeadersJSON); mid != "" && !sameMessageID(mid, item.Article.MessageID) {
					mismatch++
					resetLateMsgID(item.MessageID) // a later run may fetch it again
					if mismatch == 1 {
						log.Printf("DownloadArticles: '%s' provider out of step: ARTICLE %s answered with Message-ID %s (logged once per run)", newsgroup, item.Article.MessageID, mid)
					}
					errs++
				} else {
					if item.Article.MessageID != *item.MessageID {
						resetLateMsgID(item.MessageID) // fetchListed: stored under the id it carries
					}
					//log.Printf("DownloadArticles --> proc.ProcessArticle '%s' in group '%s'", *item.MessageID, newsgroup)
					response, err := proc.ProcessArticle(item.Article, newsgroup, bulkmode)
					if errors.Is(err, common.ErrCleanfeed) {
						filtered++
					} else if err != nil {
						log.Printf("DownloadArticles: '%s' Failed to process article (%s): response=%d err='%v'", newsgroup, *item.MessageID, response, err)
						if !errors.Is(err, common.ErrIntakeRejected) { // a rejected article stays rejected
							if failures == nil {
								failures = make(map[string]string)
							}
							failures[*item.MessageID] = database.NumberedReason(itemNum, err.Error())
						}
						errs++
					} else {
						gots++
					}
				}
			} else {
				log.Printf("LOST CASE IN DownloadArticles item='%#v'", item)
				errs++
			}
			if hasOutcome {
				outcomes.done(itemNum)
			}
			item.Article = nil
			item.MessageID = nil
			item.GroupName = nil
			item.Error = nil
			item.ReturnQ = nil
			if draining && drained() {
				break forProcessing // the silent stop's drain is complete
			}
			if gotQueued > 0 && gots+errs+notf+filtered == gotQueued {
				//log.Printf("OK-DA2: '%s' (dups: %d, gots: %d, notf: %d, errs: %d, gotQueued: %d)", newsgroup, dups, gots, notf, errs, gotQueued)
				break forProcessing // Exit processing loop if all items are processed
			}
		}
	} // end for processing routine (counts only)
	if runStopped != nil {
		// the progress stays where it was: the rest of the range was never fetched
		if timeoutStop && progressDB != nil {
			// counted per range start: downloadStallRunsForRecord stops switch it to record mode
			// (an outage, ErrNoConnection, is not counted: it keeps its quick stop for good)
			if stops, err := progressDB.RecordFetchStall(providerName, newsgroup, start, time.Now()); err != nil {
				log.Printf("DownloadArticles: '%s' %v", newsgroup, err)
			} else {
				log.Printf("DownloadArticles: '%s' range from %d stopped without an answer %d time(s) (record mode from %d)", newsgroup, start, stops, downloadStallRunsForRecord)
			}
		}
		if silentStop && progressDB != nil {
			// the checkpoint needs the whole listing: wait for it (bounded); an incomplete
			// listing passes nothing (silentAdvance then records the failures only)
			checkpoint := start - 1
			if listEnd, complete := waitListing(teeDone, errChan, end, effectiveReadTimeout(proc.Pool.Backend), outcomes.listedCount, shutdownChan); complete {
				// complete: waitListing received the XHDR result, so listing is final. A reply
				// line without a known article number (Malformed) may stand for an article below
				// the checkpoint that has neither an outcome nor a retry row: then no part of the
				// range is passed. A record of the range named in the reply to another window
				// (MisplacedMin) may never be listed in its own: the checkpoint stays below the
				// lowest such number. A record outside the whole range is above or below what the
				// checkpoint can pass.
				if listing.Malformed > 0 {
					log.Printf("DownloadArticles: '%s' record mode: the listing of %d-%d dropped %d malformed reply lines, no part of it is passed", newsgroup, start, listEnd, listing.Malformed)
				} else {
					checkpoint = outcomes.checkpoint(start, listEnd)
					if m := listing.MisplacedMin; m > 0 && m-1 < checkpoint {
						log.Printf("DownloadArticles: '%s' record mode: article %d of %d-%d was named outside its window, the checkpoint stays below it", newsgroup, m, start, listEnd)
						checkpoint = max(m-1, start-1)
					}
				}
			} else {
				log.Printf("DownloadArticles: '%s' record mode: the listing of %d-%d did not complete, no part of it is passed", newsgroup, start, end)
			}
			proc.silentAdvance(newsgroup, providerName, commitMark, progressDB, checkpoint, start, gots, shutdownChan, failures)
		}
		return fmt.Errorf("DownloadArticles: '%s' %d-%d stopped: %w", newsgroup, start, end, runStopped)
	}
	if common.WantShutdown() {
		return fmt.Errorf("DownloadArticles: common.WantShutdown() group '%s'", newsgroup)
	}
	if xerr := <-errChan; xerr != nil {
		var limited *nntp.XHdrContinuationLimit
		switch {
		case errors.As(xerr, &limited):
			log.Printf("[FETCHER] %s: XHDR continuation limit for %d-%d, checkpointing through %d", newsgroup, start, end, limited.Last)
			end = limited.Last
		default:
			// A cut-off or failed reply leaves progress unchanged, since it did not finish the listing.
			log.Printf("DownloadArticles: '%s' XHDR %d-%d failed, progress not updated: %v", newsgroup, start, end, xerr)
			return fmt.Errorf("DownloadArticles: '%s' XHDR %d-%d: %w", newsgroup, start, end, xerr)
		}
	}
	if common.WantShutdown() {
		return fmt.Errorf("DownloadArticles: common.WantShutdown() group '%s'", newsgroup)
	}
	// The listing of start..end is complete here (every request answered up to its terminator
	// or with a 423, none above the group's Last). listedAll: no reply line was dropped, so
	// every number of the range was either listed or answered as absent.
	listedAll := listing.Dropped == 0
	if gotQueued <= 0 && dups <= 0 && !listedAll {
		log.Printf("[FETCHER] %s: %d-%d listed nothing but %d reply lines were dropped, progress not updated", newsgroup, start, end, listing.Dropped)
	}
	if err := proc.commitThenProgress(newsgroup, providerName, commitMark, progressDB, end, gots, gotQueued, dups, listedAll, shutdownChan, failures); err != nil {
		return err
	}
	// logged once the progress is written
	if n := tooBig.Load(); n > 0 {
		log.Printf("[FETCHER] %s: %d-%d skipped %d articles over max_art_size %d bytes (overview bytes), not fetched", newsgroup, start, end, n, proc.Pool.Backend.Provider.MaxArtSize)
	}
	if gotQueued <= 0 && dups <= 0 {
		if listedAll {
			log.Printf("[FETCHER] %s: %d-%d listed without new articles (no article there or all stored), progress moved past it", newsgroup, start, end)
		}
	} else if listing.Dropped > 0 {
		// as before: the range passes because records were queued, the dropped lines with it
		log.Printf("[FETCHER] WARNING %s: %d-%d passed with %d dropped XHDR reply lines (malformed or outside the range): an article they stand for is not fetched", newsgroup, start, end, listing.Dropped)
	}
	// numbers the progress passed without a listed record (no article there: expired,
	// cancelled, never used), counted for the operator (a provider that passes many)
	var unlisted int64
	if downloadRangeDone(gotQueued, dups, listedAll) {
		if unlisted = end - start + 1 - outcomes.listedCount(); unlisted < 0 {
			unlisted = 0
		}
		NumbersPassedUnlisted.Add(unlisted)
	}
	if cursorMoved := downloadRangeDone(gotQueued, dups, listedAll); recordMode && cursorMoved && progressDB != nil {
		// the stalled range is done (the checkpoint past its start deleted the row already)
		if err := progressDB.ClearFetchStall(providerName, newsgroup); err != nil {
			log.Printf("DownloadArticles: '%s' %v", newsgroup, err)
		}
	}
	// threading.go:296: GroupCounter.Increment(newsgroup) // Increment the group counter
	groupCnt := GroupCounter.GetReset(newsgroup)
	log.Printf("DownloadArticles: '%s' processed %d articles [gotQueued=%d] (dups: %d, gots: %d, errs: %d, mismatch: %d, not found: %d, adds: %d, reused: %d, numbers passed unlisted: %d, dupe check lookups: %d) in %v end=%d", newsgroup, gots+errs+dups+filtered, gotQueued, dups, gots, errs, mismatch, notf, groupCnt, reused.Load(), unlisted, lookups.Load(), time.Since(startTime), end)
	if filtered != 0 {
		log.Printf("[FETCHER] %s: Cleanfeed filtered %d article(s)", newsgroup, filtered)
	}
	// do another one if we haven't run enough times
	runtime.GC()

	if common.WantShutdown() {
		return fmt.Errorf("DownloadArticles: common.WantShutdown() group '%s'", newsgroup)
	}
	return nil
} // end func DownloadArticles

// downloadWaitCommitted is the commit barrier of commitThenProgress (a seam for tests).
var downloadWaitCommitted = func(sq *database.SQ3batch, m database.CommitMark, stop <-chan struct{}, d time.Duration) error {
	return sq.WaitCommitted(m, stop, d)
}

// NumbersPassedUnlisted counts the article numbers DownloadArticles moved the progress past
// without a listed record (the provider has no article there), over all runs of the process;
// cmd/nntp-fetcher logs it per provider pass as the difference before and after runPass,
// which assumes the passes run one after another (they do: the provider loop in main).
var NumbersPassedUnlisted atomic.Int64

// downloadRangeDone reports whether a DownloadArticles run whose listing of its range is
// complete may move the progress to the end of the range: something was queued (every queued
// item has its outcome: stored, 430/451, rejected, or recorded for a retry), a duplicate was
// found, or listedAll: nothing was queued, so every listed number is stored already
// (duplicates), and no reply line was dropped, so every other number was answered as absent
// (an empty reply or a 423 within the group's Last: expired, cancelled or never used). A
// range that listed nothing but dropped a line keeps the progress.
func downloadRangeDone(gotQueued, dups int64, listedAll bool) bool {
	return gotQueued > 0 || dups > 0 || listedAll
}

// commitThenProgress holds the progress of providerName/newsgroup back until the articles
// queued since mark are committed, then moves it to end.
//
// Commit barrier (A-tools-5b): the progress may only pass articles that are stored. On a
// dropped batch, a stop or a timeout it is held back (D-B1) and the next run fetches the
// range again. The barrier only runs when articles were queued for storage (gots > 0); the
// progress only moves when downloadRangeDone says the range is done (an empty listing moves
// it only with listedAll). Retryable ARTICLE failures are saved in the same transaction as
// the progress. An UpdateProgress error is returned.
func (proc *Processor) commitThenProgress(newsgroup, providerName string, mark database.CommitMark, progressDB *database.ProgressDB, end, gots, gotQueued, dups int64, listedAll bool, stop <-chan struct{}, failures map[string]string) error {
	if gots > 0 {
		var sq *database.SQ3batch
		if proc.DB != nil {
			sq = proc.DB.Batch
		}
		if werr := downloadWaitCommitted(sq, mark, stop, CommitWaitTimeout); werr != nil {
			log.Printf("DownloadArticles: '%s' articles up to %d not committed, progress not updated: %v", newsgroup, end, werr)
			return fmt.Errorf("DownloadArticles: '%s' articles up to %d not committed: %w", newsgroup, end, werr)
		}
	}
	if !downloadRangeDone(gotQueued, dups, listedAll) {
		return nil // nothing queued and the listing does not show the rest absent
	}
	if err := progressDB.UpdateFetchProgress(providerName, newsgroup, end, failures); err != nil {
		return fmt.Errorf("DownloadArticles: %q update progress for provider %q to %d: %w", newsgroup, providerName, end, err)
	}
	return nil
}

// FindStartArticleByDate finds the first article number on or after the given date
// using a simple binary search approach with XOVER data
func (proc *Processor) FindStartArticleByDate(groupName string, targetDate time.Time, groupInfo *nntp.GroupInfo) (int64, error) {
	/*
		// Get group info
		groupInfo, err := proc.Pool.SelectGroup(groupName)
		if err != nil {
			return 0, fmt.Errorf("failed to select group: %w", err)
		}
	*/
	if groupInfo.Last == 0 {
		log.Printf("No articles in group %s", groupName)
		return 0, ErrIsEmptyGroup
	}
	// decrease targetDate by 2 days
	targetDate = targetDate.AddDate(0, 0, -2)

	log.Printf("Finding start article for date %s in group %s (range %d-%d)",
		targetDate.Format("2006-01-02"), groupName, groupInfo.First, groupInfo.Last)

	// The search assumes that Dates mostly rise with article numbers. Every step reads a window
	// of articles and decides by the median of their Dates; the lower bound moves only over a
	// run of before-target articles the window starts with. A minority of misdated or undated
	// articles in a window (a late feed, a stuck clock, a forged or unparseable Date) never
	// moves the search up and can end up below the start; one among the first articles of a
	// window moves it down (more is fetched). Windows with fewer than two readable Dates, holes that cannot
	// be verified and empty windows move the search down (more is fetched); an XOVER error
	// other than 423 ends it with that error (the caller writes no progress). There is no
	// shortcut on the first or the last article: a late article with an old Date at the top, or
	// a stale low water mark, would mislead it. With mostly rising Dates the start is never
	// above the first article dated on/after the target and may lie up to about one window
	// below it; a majority of old Dates numbered late (a backfill) can still make it start
	// late (issues.md, "Date-start search assumes mostly rising Dates").
	enforceLimit := true

	// Every article up to FetchStart is before the target (by window evidence); FetchEnd is an
	// upper bound of the start. Every step moves one of them strictly.
	groupInfo.FetchStart = groupInfo.First - 1
	groupInfo.FetchEnd = groupInfo.Last
	for groupInfo.FetchEnd-groupInfo.FetchStart > 1 {
		if common.WantShutdown() {
			return 0, fmt.Errorf("FindStartArticleByDate: common.WantShutdown() group '%s'", groupName)
		}
		mid := groupInfo.FetchStart + (groupInfo.FetchEnd-groupInfo.FetchStart)/2
		upper := groupInfo.FetchEnd - 1

		w, err := proc.probeDateRight(groupName, mid, upper, targetDate, enforceLimit)
		if err != nil {
			return 0, fmt.Errorf("FindStartArticleByDate: group '%s': articles from %d: %w", groupName, mid, err)
		}
		if w.existing {
			decideDateWindow(groupInfo, w)
			continue
		}

		// mid..w.to holds no article. The numbers just below mid decide whether the hole may
		// be crossed upward.
		l, err := proc.probeDateLeft(groupName, groupInfo.FetchStart+1, mid-1, targetDate, enforceLimit)
		if err != nil {
			return 0, fmt.Errorf("FindStartArticleByDate: group '%s': articles below %d: %w", groupName, mid, err)
		}
		// A hole is crossed only as far as a narrow window showed it empty: a provider may
		// silently serve only the first part of a wide XOVER range, so an empty wide window
		// proves nothing about its upper part. Wide windows only help to find articles.
		crossTo := w.narrowTo // cross the hole: everything up to crossTo is before the target or absent
		if crossTo >= upper {
			crossTo = upper // mid..FetchEnd-1 is empty: crossing it makes FetchEnd the start
		}
		switch {
		case !l.wide && !l.existing && l.from <= groupInfo.FetchStart+1 && l.to >= mid-1:
			// FetchStart+1..crossTo is empty (a narrow left window covered FetchStart+1..mid-1)
			groupInfo.FetchStart = crossTo
		case !l.wide && l.allBefore():
			// the articles right below the hole are before the target
			groupInfo.FetchStart = crossTo
		case (l.existing && !(l.wide && l.allBefore())) || w.narrowTo >= upper:
			// an article right below the hole is on/after the target or undated, or there is
			// nothing above the hole: start lower
			groupInfo.FetchEnd = mid
		default:
			// empty around mid (or only a wide window below it, all before the target) and the
			// range goes on (a purge, a stale low water mark): find the next articles above the
			// hole and decide there
			g, err := proc.probeDateFind(groupName, w.narrowTo+1, upper, targetDate, enforceLimit)
			if err != nil {
				return 0, fmt.Errorf("FindStartArticleByDate: group '%s': articles above %d: %w", groupName, w.narrowTo, err)
			}
			if g.existing {
				decideDateWindow(groupInfo, g)
			} else {
				groupInfo.FetchEnd = mid
			}
		}
	}
	if common.WantShutdown() {
		return 0, fmt.Errorf("FindStartArticleByDate: common.WantShutdown() group '%s'", groupName)
	}
	start := groupInfo.FetchEnd
	if start < groupInfo.First {
		start = groupInfo.First
	}
	log.Printf("Found start article: %d, ng: %s", start, groupName)
	return start, nil
}

// dateProbeWindow is how many article numbers one date probe reads; dateProbeWide is the
// second, wider probe over a window with fewer than dateMinReadable readable Dates (holes cost
// little to read). Both are capped at nntp.MaxReadLinesXover (the fetcher's -max-batch), which
// XOver's enforceLimit applies.
const (
	dateProbeWindow = 64
	dateProbeWide   = 1000
	dateMinReadable = 2
)

// dateWindow is what one XOVER window from..to showed, measured against the target date.
type dateWindow struct {
	from, to      int64 // the numbers asked for
	existing      bool  // any article in the window
	firstExisting int64 // lowest article number in the window
	lastExisting  int64 // highest article number in the window
	readable      int   // articles with a readable Date
	before        int   // of them, dated before the target
	lastReadable  int64 // highest article number with a readable Date
	lowerMedian   int64 // number of the readable article at the lower median (number order)
	prefixBefore  int   // readable articles before the target at the start of the window, in a row
	prefixLast    int64 // the last of them
	// narrowTo: the end of the narrow window of a probeDateRight (an empty reply proves only
	// that much); wide: a probeDateLeft window that is the wide one (its emptiness proves
	// nothing about its upper part)
	narrowTo int64
	wide     bool
}

// enough reports whether the window has enough readable Dates to decide anything.
func (w dateWindow) enough() bool { return w.readable >= dateMinReadable }

// medianBefore reports whether most readable Dates of the window are before the target and the
// window starts with a run of at least dateMinReadable of them (the lower bound only moves over
// articles that are before the target in number order: never onto an on/after one above an old
// outlier).
func (w dateWindow) medianBefore() bool {
	return w.enough() && 2*w.before > w.readable && w.prefixBefore >= dateMinReadable
}

// allBefore reports whether every article of the window has a readable Date before the target.
func (w dateWindow) allBefore() bool {
	return w.enough() && w.before == w.readable && w.lastReadable == w.lastExisting
}

// decideDateWindow moves gi.FetchStart or gi.FetchEnd by a window that holds articles and lies
// in FetchStart+1..FetchEnd-1: up to its last readable article when every article is before
// the target, up to its lower median when most Dates are before it, otherwise (most on/after
// the target, or too few readable Dates) down to its first article.
func decideDateWindow(gi *nntp.GroupInfo, w dateWindow) {
	switch {
	case w.allBefore():
		gi.FetchStart = w.lastReadable
	case w.medianBefore():
		gi.FetchStart = min(w.lowerMedian, w.prefixLast)
	default:
		gi.FetchEnd = w.firstExisting
	}
}

// probeDateWindow reads the overview of from..min(from+size-1, upTo). A 423 is an empty
// window; any other XOVER failure (timeout, dropped connection, 4xx/5xx) is returned: the
// caller must not take it for "nothing there".
func (proc *Processor) probeDateWindow(groupName string, from, upTo, size int64, target time.Time, enforceLimit bool) (dateWindow, error) {
	size = dateWindowSize(size, enforceLimit) // XOver would cut the range there: never claim more than was read
	to := from + size - 1
	if to > upTo {
		to = upTo
	}
	if to < from {
		to = from
	}
	w := dateWindow{from: from, to: to}
	overviews, err := proc.Pool.XOver(groupName, from, to, enforceLimit)
	if err != nil {
		if errors.Is(err, nntp.ErrNoArticlesInRange) {
			return w, nil
		}
		return w, err
	}
	inRange := make([]nntp.OverviewLine, 0, len(overviews))
	for _, ov := range overviews {
		if ov.ArticleNum >= from && ov.ArticleNum <= to {
			inRange = append(inRange, ov)
		}
	}
	sort.Slice(inRange, func(i, j int) bool { return inRange[i].ArticleNum < inRange[j].ArticleNum })
	var readableNums []int64
	prefixOpen := true
	for _, ov := range inRange {
		if !w.existing {
			w.firstExisting = ov.ArticleNum
		}
		w.existing = true
		w.lastExisting = ov.ArticleNum
		d := ParseNNTPDate(ov.Date)
		if d.IsZero() {
			prefixOpen = false
			continue
		}
		w.readable++
		w.lastReadable = ov.ArticleNum
		readableNums = append(readableNums, ov.ArticleNum)
		if d.Before(target) {
			w.before++
			if prefixOpen {
				w.prefixBefore++
				w.prefixLast = ov.ArticleNum
			}
		} else {
			prefixOpen = false
		}
	}
	if len(readableNums) > 0 {
		w.lowerMedian = readableNums[(len(readableNums)-1)/2]
	}
	return w, nil
}

// dateWindowSize is size capped at nntp.MaxReadLinesXover when XOver enforces that limit.
func dateWindowSize(size int64, enforceLimit bool) int64 {
	if enforceLimit && nntp.MaxReadLinesXover > 0 && size > nntp.MaxReadLinesXover {
		return nntp.MaxReadLinesXover
	}
	return size
}

// probeDateRight probes from upward: a dateProbeWindow window, and a dateProbeWide one when
// that held fewer than dateMinReadable readable Dates.
func (proc *Processor) probeDateRight(groupName string, from, upTo int64, target time.Time, enforceLimit bool) (dateWindow, error) {
	w, err := proc.probeDateWindow(groupName, from, upTo, dateProbeWindow, target, enforceLimit)
	w.narrowTo = w.to
	if err != nil || w.enough() || w.to >= upTo {
		return w, err
	}
	wide, err := proc.probeDateWindow(groupName, from, upTo, dateProbeWide, target, enforceLimit)
	wide.narrowTo = w.to
	return wide, err
}

// probeDateLeft probes the numbers just below hi (down to lo): a dateProbeWindow window, and
// a dateProbeWide one when that held fewer than dateMinReadable readable Dates.
func (proc *Processor) probeDateLeft(groupName string, lo, hi int64, target time.Time, enforceLimit bool) (dateWindow, error) {
	if hi < lo {
		return dateWindow{from: lo, to: hi}, nil
	}
	// the windows end at hi; their size is what XOver really reads (capped), so from..hi is
	// what a returned window covers
	size := dateWindowSize(dateProbeWindow, enforceLimit)
	from := max(lo, hi-size+1)
	w, err := proc.probeDateWindow(groupName, from, hi, size, target, enforceLimit)
	if err != nil || w.enough() || from <= lo {
		return w, err
	}
	size = dateWindowSize(dateProbeWide, enforceLimit)
	if wideFrom := max(lo, hi-size+1); wideFrom < from {
		wide, err := proc.probeDateWindow(groupName, wideFrom, hi, size, target, enforceLimit)
		wide.wide = true
		return wide, err
	}
	return w, nil
}

// probeDateFind looks for the next articles in from..upTo above an empty window: windows of
// dateProbeWindow at from, from+1000, from+3000, ... (the step doubling); when a step passes
// upTo it bisects between the last empty window and upTo. It returns the first window found
// that holds any article, or an empty window when none was found.
func (proc *Processor) probeDateFind(groupName string, from, upTo int64, target time.Time, enforceLimit bool) (dateWindow, error) {
	empty := dateWindow{from: from, to: upTo}
	lo, step := from, int64(dateProbeWide)
	for lo <= upTo {
		if common.WantShutdown() {
			return empty, fmt.Errorf("probeDateFind: shutdown")
		}
		w, err := proc.probeDateWindow(groupName, lo, upTo, dateProbeWindow, target, enforceLimit)
		if err != nil || w.existing {
			return w, err
		}
		if w.to >= upTo {
			return empty, nil
		}
		if step <= upTo-lo { // lo+step stays <= upTo: no overflow
			lo += step
			if step <= math.MaxInt64/2 {
				step *= 2
			}
			continue
		}
		// bisect w.to+1..upTo for a window with articles
		a, b := w.to+1, upTo
		for a <= b {
			if common.WantShutdown() {
				return empty, fmt.Errorf("probeDateFind: shutdown")
			}
			m := a + (b-a)/2
			w, err := proc.probeDateWindow(groupName, m, b, dateProbeWindow, target, enforceLimit)
			if err != nil || w.existing {
				return w, err
			}
			if w.to >= b {
				b = m - 1 // m..b is empty: look lower
			} else {
				a = w.to + 1
			}
		}
		return empty, nil
	}
	return empty, nil
}

var ErrIsEmptyGroup = fmt.Errorf("isEmptyGroup")

// DownloadArticlesFromDate fetches articles starting from a specific date
// Uses special progress tracking: sets progress to startArticle-1, or -1 if starting from article 1
// This prevents DownloadArticles from using "no progress detected" logic for existing groups
//
// The range is at most MaxBatchSize articles, or fewer when the caller's groupInfo.FetchStart-
// FetchEnd is a smaller range (the fetcher's -fetch-articles-per-group below -max-batch). When
// it returns, groupInfo.FetchStart-FetchEnd is the range it fetched (or tried), so the caller
// can continue from there.
func (proc *Processor) DownloadArticlesFromDate(groupName string, startDate time.Time, DLParChan chan struct{}, progressDB *database.ProgressDB, groupInfo *nntp.GroupInfo, shutdownChan <-chan struct{}) error {
	//log.Printf("DownloadArticlesFromDate: Starting download from date %s for group '%s'", startDate.Format("2006-01-02"), groupName)

	// the range size, read before FindStartArticleByDate uses FetchStart/FetchEnd for its search
	rangeSize := MaxBatchSize
	if groupInfo.FetchStart > 0 && groupInfo.FetchEnd >= groupInfo.FetchStart && groupInfo.FetchEnd-groupInfo.FetchStart+1 < rangeSize {
		rangeSize = groupInfo.FetchEnd - groupInfo.FetchStart + 1
	}

	// Find the starting article number based on date
	startArticle, err := proc.FindStartArticleByDate(groupName, startDate, groupInfo)
	if err != nil {
		if err == ErrIsEmptyGroup {
			return err
		}
		return fmt.Errorf("failed to find start article for date %s: %w", startDate.Format("2006-01-02"), err)
	}
	// Open progress DB and temporarily override the last article position
	// so DownloadArticles will start from our desired article number
	// progressDB is now passed as parameter to avoid opening/closing for each group

	// Get the provider name for progress tracking
	providerName := "unknown"
	if proc.Pool.Backend.Provider != nil {
		providerName = proc.Pool.Backend.Provider.Name
	}
	if providerName == "unknown" {
		return fmt.Errorf("provider name is unknown, cannot proceed with group '%s'", groupName)
	}

	// Store the current progress to restore later if needed
	currentProgress, err := progressDB.GetLastArticle(providerName, groupName)
	if err != nil {
		return fmt.Errorf("error in DownloadArticlesFromDate: Could not get current progress for %s/%s: %v", providerName, groupName, err)

	}

	// Set progress to startArticle-1 with special marker for date rescan
	// If startArticle is 1, we need to use a special value to avoid confusion with "no progress"
	tempProgress := startArticle - 1
	if tempProgress == 0 {
		// Use -1 to indicate user-requested date rescan starting from article 1
		tempProgress = -1
	}
	err = progressDB.UpdateProgress(providerName, groupName, tempProgress)
	if err != nil {
		return fmt.Errorf("failed to set temporary progress: %w", err)
	}

	//log.Printf("DownloadArticlesFromDate: Set progress to %d (date rescan), will start downloading from article %d", tempProgress, startArticle)

	// Get group info to calculate proper download range
	/*
		groupInfo, err := proc.Pool.SelectGroup(groupName)
		if err != nil {
			return fmt.Errorf("failed to select group for date download: %w", err)
		}
	*/

	// Calculate download range: start from found article, end at current group last or startArticle + MaxBatch
	downloadStart := startArticle
	downloadEnd := startArticle + rangeSize - 1
	if downloadEnd > groupInfo.Last {
		downloadEnd = groupInfo.Last
	}
	groupInfo.FetchStart, groupInfo.FetchEnd = downloadStart, downloadEnd // the range of this run, for the caller
	if common.WantShutdown() {
		log.Printf("DownloadArticlesFromDate: common.WantShutdown(): stopping")
		return fmt.Errorf("shutdown requested")
	}
	//log.Printf("DownloadArticlesFromDate: Downloading range %d-%d for group '%s' (group last: %d)",	downloadStart, downloadEnd, groupName, groupInfo.Last)

	// Now use the high-performance DownloadArticles function with proper article ranges
	err = proc.DownloadArticles(groupName, DLParChan, progressDB, downloadStart, downloadEnd, shutdownChan)

	if common.WantShutdown() {
		log.Printf("DownloadArticlesFromDate: common.WantShutdown(): stopping")
		return fmt.Errorf("shutdown requested")
	}
	if err == nil {
		// A run without error that did not move the progress (a range that listed nothing
		// but dropped a reply line) must not leave the temporary cursor behind for good: a
		// rescan below the old cursor would start there on every later run.
		// A progress that cannot be read is not taken as passed: the error is returned (the
		// restore below then cannot decide either and leaves the cursor as it is).
		newProgress, progressErr := progressDB.GetLastArticle(providerName, groupName)
		switch {
		case progressErr != nil:
			err = fmt.Errorf("range %d-%d from date %s: reading the progress afterwards: %w", downloadStart, downloadEnd, startDate.Format("2006-01-02"), progressErr)
		case newProgress <= tempProgress:
			err = fmt.Errorf("range %d-%d from date %s not passed", downloadStart, downloadEnd, startDate.Format("2006-01-02"))
		}
	}
	// If there was an error and we haven't made progress, restore the original progress
	if err != nil && err != ErrUpToDate {
		// Check if we made any progress
		newProgress, progressErr := progressDB.GetLastArticle(providerName, groupName)
		if progressErr == nil && newProgress <= tempProgress {
			// No progress made, restore original
			if currentProgress > tempProgress {
				restoreErr := progressDB.UpdateProgress(providerName, groupName, currentProgress)
				if restoreErr != nil {
					log.Printf("Warning: Failed to restore original progress: %v", restoreErr)
				} else {
					log.Printf("Restored original progress to %d after failed date-based download", currentProgress)
				}
			}
		}
		return fmt.Errorf("DownloadArticlesFromDate failed: %w", err)
	}

	//log.Printf("DownloadArticlesFromDate: Successfully completed download from date %s for group '%s'",	startDate.Format("2006-01-02"), groupName)
	return err // Return the result from DownloadArticles (including ErrUpToDate)
}
