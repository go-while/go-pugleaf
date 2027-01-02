package nntp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/models"
)

// Package nntp provides connection pool management for go-pugleaf.

// Pool manages a pool of NNTP client connections
type Pool struct {
	mux         sync.RWMutex
	Backend     *BackendConfig // links to internal/nntp/nntp-client.go:68
	maxConns    int
	activeConns int
	failedConns uint64
	idleTimeout time.Duration
	closed      bool

	// idle holds the idle connections in the order they were returned (oldest first), each
	// with the group it had selected then ("" none; BackendConn.selected). A connection is
	// either in idle or handed out, never both. takeIdleLocked picks by group, so a command
	// on a group gets a connection that has it selected already and needs no GROUP (plan
	// fetcher-fewer-group). Guarded by mux.
	idle []idleConn
	// waiters are the GetContext calls waiting for a connection, first come first. Put hands
	// a returned connection to one of them (takeWaiterLocked) instead of filing it as idle, so
	// idle is empty while a waiter is queued. Guarded by mux.
	waiters []*poolWaiter
	// done is closed by ClosePool: it wakes every GetContext waiting for a connection. nil in
	// a Pool not made by NewPool.
	done chan struct{}

	// downSince is when connecting failed for the first time since a connection worked; zero:
	// it works (waitReconnect). Guarded by mux.
	downSince time.Time

	// Statistics
	totalCreated int64
	totalClosed  int64

	// Connections closed by Put for unread reply bytes: the count, and when the last log
	// line about them was written (unix nanoseconds), so a server that appends lines to
	// every reply logs once per strayLogEvery, not once per request.
	strayClosed atomic.Int64
	strayLogged atomic.Int64

	// NoXover is set once the provider answered XOVER with 500 or 501 (not supported): the
	// fetcher's max_art_size check sends no further XOVER to it.
	NoXover atomic.Bool

	// Byte totals of the connections this pool has closed; the current
	// counters of the live connections are added in Stats. Guarded by mux.
	txBytesRaw  int64
	txBytesWire int64
	rxBytesRaw  int64
	rxBytesWire int64

	// liveConns holds the connections this pool created and has not closed
	// yet, so Stats can add their current byte counters to the totals above.
	// A connection is added when it is created and removed (its counters
	// added to the totals) when it is closed. Guarded by mux.
	liveConns map[*BackendConn]struct{}

	// slotFree gets a token (non-blocking, capacity maxConns) whenever a slot is freed (a
	// connection closed, a failed create). A queued waiter wakes on it and creates a
	// connection in the free slot; when another caller took the slot first, it stays queued
	// in its place. Returned connections reach waiters by direct handoff (Put), not by this
	// token. nil in a Pool not made by NewPool: never signalled.
	slotFree chan struct{}
}

// idleConn is an idle connection of a Pool and the group it had selected when it was
// returned ("" none).
type idleConn struct {
	conn  *BackendConn
	group string
}

var ErrNewsgroupNotFound = fmt.Errorf("newsgroup not found")
var ErrArticleNotFound = fmt.Errorf("article not found")
var ErrArticleRemoved = fmt.Errorf("article removed (DMCA)")

// errIDRefused: ARTICLE <message-id> got a 501 (INN: "Syntax error in Message-ID"). The server
// may still list the article and have it under its number.
var errIDRefused = errors.New("message-id refused by the server")

// ErrNoConnection is wrapped by Pool.GetArticle when it had no connection to send ARTICLE on
// because the pool is closed or a connection could not be created (dial, DNS, refused, TLS,
// greeting, AUTHINFO, MODE READER, EOF at connect). No ARTICLE was sent, so it says nothing
// about the article. errors.Is still finds the cause (e.g. ErrAuthRequired) as well. A wait
// for a free slot that timed out is ErrPoolWaitTimeout instead (all slots busy, not an
// outage).
var ErrNoConnection = errors.New("nntp: no connection to the provider")

// ErrPoolWaitTimeout: Pool.Get waited PoolWaitTimeout for a free slot and every slot stayed
// busy. Local back-pressure (other callers hold the connections), not a provider failure.
var ErrPoolWaitTimeout = errors.New("timeout waiting for connection from pool")

// ErrArticleTimeout is wrapped by Pool.GetArticle when the ARTICLE exchange timed out: a Read
// got no data within the read timeout, or the whole exchange passed its total deadline
// (BackendConfig.ArticleDeadline). The connection is closed.
var ErrArticleTimeout = errors.New("nntp: ARTICLE timed out")

// ErrArticleStopped: the stop channel of Pool.GetArticleStop was closed before or while the
// ARTICLE ran; a running exchange had its connection closed.
var ErrArticleStopped = errors.New("nntp: ARTICLE stopped by the caller")

// isTimeout reports whether err is a read or write deadline error of a connection.
func isTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne interface{ Timeout() bool }
	return errors.As(err, &ne) && ne.Timeout()
}

// isStopped reports whether stop (nil: never) is closed.
func isStopped(stop <-chan struct{}) bool {
	if stop == nil {
		return false
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// noConnectionError wraps the error of a failed pool.Get with ErrNoConnection; its text is
// the cause's text.
type noConnectionError struct{ err error }

func (e *noConnectionError) Error() string   { return e.err.Error() }
func (e *noConnectionError) Unwrap() []error { return []error{ErrNoConnection, e.err} }

// NewPool creates a new connection pool
func NewPool(cfg *BackendConfig) *Pool {
	pool := &Pool{
		Backend:     cfg,
		maxConns:    cfg.MaxConns,
		idleTimeout: pickDuration(cfg.IdleExpire, DefaultConnExpire), // 0 (IdleExpire < 0): never expire
		idle:        make([]idleConn, 0, max(cfg.MaxConns, 0)),
		done:        make(chan struct{}),
		liveConns:   make(map[*BackendConn]struct{}, cfg.MaxConns),
		slotFree:    make(chan struct{}, max(cfg.MaxConns, 1)),
	}
	go pool.startCleanupWorker()
	return pool
}

func (pool *Pool) XOver(group string, start, end int64, enforceLimit bool) ([]OverviewLine, error) {
	pool.mux.RLock()
	if pool.closed {
		pool.mux.RUnlock()
		return nil, fmt.Errorf("connection pool is closed")
	}
	pool.mux.RUnlock()

	// Get a connection from the pool, one with the group selected if one is idle
	client, err := pool.getForGroup(group)
	if err != nil {
		return nil, fmt.Errorf("failed to get connection: %w", err)
	}

	// Perform the XOVER command
	result, err := client.XOver(group, start, end, enforceLimit)
	if err != nil {
		if errors.Is(err, ErrInvalidCommandArg) {
			// refused before anything was written: the connection is healthy
			pool.Put(client)
			return nil, err
		}
		if errors.Is(err, ErrNoArticlesInRange) {
			// 423: the status line was read completely, the connection is healthy
			pool.Put(client)
			return nil, err
		}
		// Close connection on error
		client.ForceCloseConn()
		return nil, err
	}

	// Put back connection only if no error
	pool.Put(client)
	return result, nil
}

func (pool *Pool) XHdr(group string, header string, start, end int64) ([]HeaderLine, error) {
	// Get a connection from the pool, one with the group selected if one is idle
	client, err := pool.getForGroup(group)
	if err != nil {
		return nil, fmt.Errorf("failed to get connection: %w", err)
	}

	result, err := client.XHdr(group, header, start, end)
	if err != nil {
		if errors.Is(err, ErrInvalidCommandArg) {
			// refused before anything was written: the connection is healthy
			pool.Put(client)
			return nil, err
		}
		// Close connection on error
		client.ForceCloseConn()
		return nil, err
	}

	// Put back connection only if no error
	pool.Put(client)
	return result, nil
}

// ListNewsgroups lists available newsgroups from the NNTP server
func (pool *Pool) ListNewsgroups() ([]GroupInfo, error) {
	// Get a connection from the pool
	client, err := pool.Get(MODE_READER_MV)
	if err != nil {
		return nil, fmt.Errorf("failed to get connection: %w", err)
	}

	remoteGroups, err := client.ListGroups()
	if err != nil {
		// Close connection on error
		client.ForceCloseConn()
		return nil, err
	}

	// Put back connection only if no error
	pool.Put(client)
	return remoteGroups, nil
}

// XHdrStreamed performs XHDR command and streams results through a channel
// The channel will be closed when all results are sent or an error occurs
// NOTE: This function takes ownership of the connection and will return it to the pool when done.
// It returns once the connection is taken, before the stream ends: only a failure to get a
// connection is returned. XHdrStreamedWait returns the error of the stream itself.
func (pool *Pool) XHdrStreamed(group string, header string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}) error {
	// Get a connection from the pool, one with the group selected if one is idle
	client, err := pool.getForGroup(group)
	if err != nil {
		close(xhdrChan)
		return fmt.Errorf("failed to get connection: %w", err)
	}

	// Handle connection cleanup in a goroutine so the function can return immediately
	go func() {
		_ = pool.streamXHdr(client, group, header, start, end, xhdrChan, shutdownChan, false, nil)
	}()

	return nil
}

// XHdrStreamedWait is XHdrStreamed that returns only when the stream has ended, with the
// stream's error: nil only when every requested range was read up to its terminating dot.
// A cut-off stream (read error or timeout, over-long line, too many lines, 411, shutdown)
// returns its error and the connection is closed. xhdrChan is closed in every case, so the
// caller must read it from another goroutine.
func (pool *Pool) XHdrStreamedWait(group string, header string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}) error {
	return pool.readXHdrRange(group, header, start, end, xhdrChan, shutdownChan, false, nil)
}

// XHdrFetchRange streams message IDs like XHdrStreamedWait, with these differences: a 423 to
// any request of the range ends that request as empty (XHdrStreamedWait returns
// ErrNoArticlesInRange for a 423 to the first ask of a batch), a listing whose last request
// ended empty is checked with one more GROUP (see XHdrFetchRangeStats), XHdrContinuationLimit
// identifies the covered prefix if the provider caps its replies, and records outside
// start-end are skipped. The caller must read xhdrChan concurrently. The channel closes on
// every return.
func (pool *Pool) XHdrFetchRange(group string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}) error {
	return pool.XHdrFetchRangeStats(group, start, end, xhdrChan, shutdownChan, nil)
}

// XHdrFetchRangeStats is XHdrFetchRange that also counts in stats (nil: not counted) the reply
// lines it read but did not stream (XHdrRangeStats.Dropped). It returns nil only when every
// request of start-end (at most 1000 numbers each, none above the group's Last) was answered
// with a complete reply (221 up to its terminating dot) or a 423 (no article in it, by
// analogy with HDR, RFC 3977 8.5.2; XHDR is RFC 2980), so every number of the range without a
// streamed record is one the provider has no article for, as long as no line was dropped.
// Every request runs under the group asked for: a 211 naming another group (case aside) is
// ErrWrongGroup before the XHDR is sent. When the last request ended empty, a GROUP on the
// same connection must answer 211 for the group with nothing unread behind it
// (BackendConn.checkAfterEmptyEnd): stray data there is ErrStrayReply, a 211 for another
// group ErrWrongGroup, and a GROUP failure (411, 480, 5xx, a timeout) is returned as it is.
// stats may be read once it returned.
//
// A dropped line that may stand for a missing article of the range (Malformed, MisplacedMin)
// makes it list the range once more and stream the numbers the first listing did not have, so
// a line that was garbled once costs no article. stats then counts the second listing only. A
// second listing that fails has no effect: the first one, which was complete, is the result.
func (pool *Pool) XHdrFetchRangeStats(group string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}, stats *XHdrRangeStats) error {
	defer close(xhdrChan)
	if stats == nil {
		stats = new(XHdrRangeStats)
	}
	list := func(take func(HeaderLine)) error {
		*stats = XHdrRangeStats{}
		lines, errc := make(chan HeaderLine, cap(xhdrChan)), make(chan error, 1)
		go func() {
			errc <- pool.readXHdrRange(group, "message-id", start, end, lines, shutdownChan, true, stats)
		}()
		for hdr := range lines {
			take(hdr)
		}
		return <-errc
	}
	listed := make(map[int64]bool)
	err := list(func(hdr HeaderLine) {
		listed[hdr.ArticleNum] = true
		xhdrChan <- hdr
	})
	// a misplaced number that was also listed in its own place is not missing (a server that
	// names one number more than asked)
	missing := stats.Malformed > 0 || (stats.MisplacedMin > 0 && !listed[stats.MisplacedMin])
	if err != nil || !missing {
		return err
	}
	log.Printf("[NNTP-CLIENT] XHDR '%s' %d-%d: %d reply lines dropped (%d malformed, lowest misplaced %d), listing the range once more", group, start, end, stats.Dropped, stats.Malformed, stats.MisplacedMin)
	first := *stats
	var more []HeaderLine // held back until the second listing is complete
	err = list(func(hdr HeaderLine) {
		if !listed[hdr.ArticleNum] {
			more = append(more, hdr)
		}
	})
	if err != nil {
		log.Printf("[NNTP-CLIENT] XHDR '%s' %d-%d: the second listing failed, the first one counts: %v", group, start, end, err)
		*stats = first
		return nil
	}
	for _, hdr := range more {
		xhdrChan <- hdr
	}
	return nil
}

// XHdrListRange is XHdrFetchRangeStats for any header field (e.g. "Date", for the fetcher's
// start-by-date search): the same complete-range rules (423 = no article there, capped replies
// continued or XHdrContinuationLimit, records outside a request dropped and counted in stats,
// the GROUP check after an empty end). The caller must read xhdrChan concurrently; it is
// closed on every return.
func (pool *Pool) XHdrListRange(group, header string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}, stats *XHdrRangeStats) error {
	return pool.readXHdrRange(group, header, start, end, xhdrChan, shutdownChan, true, stats)
}

func (pool *Pool) readXHdrRange(group, header string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}, fetchRange bool, stats *XHdrRangeStats) error {
	client, err := pool.getForGroup(group) // one with the group selected if one is idle
	if err != nil {
		close(xhdrChan)
		return fmt.Errorf("failed to get connection: %w", err)
	}
	return pool.streamXHdr(client, group, header, start, end, xhdrChan, shutdownChan, fetchRange, stats)
}

// streamXHdr returns the connection to the pool after replies consumed in full.
// It closes the connection after errors that could leave a reply unread.
func (pool *Pool) streamXHdr(client *BackendConn, group string, header string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}, fetchRange bool, stats *XHdrRangeStats) error {
	if err := client.xhdrStreamed(group, header, start, end, xhdrChan, shutdownChan, fetchRange, stats); err != nil {
		var limited *XHdrContinuationLimit
		if errors.Is(err, ErrNoArticlesInRange) || errors.As(err, &limited) {
			pool.Put(client)
			return err
		}
		client.ForceCloseConn()
		return err
	}
	pool.Put(client)
	return nil
}

// GetArticle fetches one article by message-id over a pooled connection
// (GetArticleStop without a stop channel).
func (pool *Pool) GetArticle(messageID *string, bulkmode bool) (*models.Article, error) {
	return pool.GetArticleStop(messageID, bulkmode, nil)
}

// GetArticleStop fetches one article by message-id over a pooled connection. Errors before
// ARTICLE was sent wrap ErrNoConnection (no connection could be made) or ErrPoolWaitTimeout
// (all slots busy); a timed-out exchange wraps ErrArticleTimeout. When stop (nil: never) is
// closed before the exchange it returns ErrArticleStopped without one; when it is closed
// while the exchange runs, the connection's socket is closed at once (CloseNow), the read
// fails and the error wraps ErrArticleStopped. Every failed exchange but 430/451 closes its
// connection.
func (pool *Pool) GetArticleStop(messageID *string, bulkmode bool, stop <-chan struct{}) (*models.Article, error) {
	return pool.GetListedArticle(messageID, "", 0, bulkmode, stop)
}

// GetListedArticle is GetArticleStop for an article the server listed as number num of group
// (0: not known). When it answers 430 to the message-id, the same connection asks for the
// number: an INN that lost old ids from its history still has the articles (all of
// news.digitalmars.com before July 2006). The same for a 501 (errIDRefused). With an empty
// message-id only the number is asked for.
func (pool *Pool) GetListedArticle(messageID *string, group string, num int64, bulkmode bool, stop <-chan struct{}) (*models.Article, error) {
	pool.mux.RLock()
	if pool.closed {
		pool.mux.RUnlock()
		return nil, &noConnectionError{err: fmt.Errorf("connection pool is closed")}
	}
	pool.mux.RUnlock()
	if isStopped(stop) {
		return nil, ErrArticleStopped
	}

	// Get a connection from the pool. stop also ends the wait for a slot and a connection
	// setup in progress (GetContext closes the socket being set up).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if stop != nil {
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done(): // this call returned
			}
		}()
	}
	client, err := pool.GetContext(ctx, MODE_READER_MV)
	if err != nil && isStopped(stop) {
		return nil, fmt.Errorf("nntp-pool: GetArticle '%s' %w while getting a connection: %v", *messageID, ErrArticleStopped, err)
	}
	if errors.Is(err, ErrPoolWaitTimeout) {
		return nil, fmt.Errorf("failed to get connection: %w", err)
	}
	if err != nil {
		return nil, &noConnectionError{err: fmt.Errorf("failed to get connection: %w", err)}
	}

	var stopped atomic.Bool
	var watcher sync.WaitGroup
	done := make(chan struct{})
	if stop != nil {
		watcher.Add(1)
		go func() {
			defer watcher.Done()
			select {
			case <-stop:
				stopped.Store(true)
				client.CloseNow() // the blocked read returns at once; never handed out again
			case <-done:
			}
		}()
	}
	var article *models.Article
	err = ErrArticleNotFound
	if *messageID != "" {
		article, err = client.GetArticle(messageID, bulkmode)
	}
	if (err == ErrArticleNotFound || errors.Is(err, errIDRefused)) && num > 0 {
		article, err = client.articleByNumber(messageID, group, num, bulkmode)
	}
	close(done)
	watcher.Wait() // no CloseNow after this point: the connection may go back to the pool
	if stopped.Load() {
		client.ForceCloseConn() // CloseNow did it already; keeps the rule explicit
		if err == nil {
			return article, nil // complete before the close: still a good article
		}
		return nil, fmt.Errorf("nntp-pool: GetArticle '%s' %w: %v", *messageID, ErrArticleStopped, err)
	}
	if errors.Is(err, ErrInvalidCommandArg) {
		// refused before anything was written: the connection is healthy
		pool.Put(client)
		return nil, err
	}
	if err != nil || article == nil {
		if err == ErrArticleNotFound || err == ErrArticleRemoved {
			// <-- internal/nntp/nntp-client-commands.go:105
			//log.Printf("[NNTP-POOL] Article '%s' not found err='%v'", *messageID, err)
			pool.Put(client)
			return nil, err
		} else {
			client.ForceCloseConn()
			log.Printf("[NNTP-POOL] Failed to get article %s: %v", *messageID, err)
		}
		if isTimeout(err) {
			return nil, fmt.Errorf("nntp-pool: GetArticle failed to get article: %w (%w)", err, ErrArticleTimeout)
		}
		return nil, fmt.Errorf("nntp-pool: GetArticle failed to get article: %w", err)
	}

	// Only put back if no error occurred
	pool.Put(client)
	return article, nil
}

func (pool *Pool) SelectGroup(group string) (*GroupInfo, error) {
	pool.mux.RLock()
	if pool.closed {
		pool.mux.RUnlock()
		return nil, fmt.Errorf("connection pool is closed")
	}
	pool.mux.RUnlock()

	// Get a connection from the pool: one with the group selected if one is idle, so the
	// group's XOVER/XHDR that follow find it selected there (SelectGroup always sends GROUP)
	client, err := pool.getForGroup(group)
	if err != nil {
		return nil, err
	}

	gi, code, err := client.SelectGroup(group)
	switch {
	case code == 411:
		// group not found: the connection is healthy, put it back
		pool.Put(client)
		return nil, ErrNewsgroupNotFound
	case code == AuthRequired:
		// authentication required: this connection is no use, close it
		client.ForceCloseConn()
		return nil, ErrAuthRequired
	case errors.Is(err, ErrInvalidCommandArg):
		// group name refused before anything was written: the connection is healthy
		pool.Put(client)
		return nil, err
	case err != nil:
		// Close connection on any other error
		client.ForceCloseConn()
		return nil, err
	}

	pool.Put(client)
	return gi, nil
}

// MODE_NONE_MV asks the pool for a connection without a mode switch: a transit connection for
// IHAVE (innd hands a MODE READER connection to nnrpd, which has no IHAVE). The mode of a
// reused idle connection is not guaranteed; IHave refuses a reader-mode one.
const MODE_NONE_MV int = 0
const MODE_READER_MV int = 1
const MODE_STREAM_MV int = 2

// Get retrieves a connection from the pool or creates a new one.
func (pool *Pool) Get(wantMode int) (*BackendConn, error) {
	return pool.GetContext(context.Background(), wantMode)
}

// GetContext retrieves a connection from the pool or creates a new one. When
// all slots are busy it waits for a returned connection until ctx is done or
// Backend.PoolWaitTimeout (default DefaultPoolWaitTimeout, < 0: ctx only)
// expires; one deadline covers all retries. It is for commands that need no
// group (by message-id, LIST, POST, transfer): see takeIdleLocked.
func (pool *Pool) GetContext(ctx context.Context, wantMode int) (*BackendConn, error) {
	return pool.getContext(ctx, wantMode, "")
}

// getForGroup is Get for a reader command on group: an idle connection that has the group
// selected is preferred (takeIdleLocked).
func (pool *Pool) getForGroup(group string) (*BackendConn, error) {
	return pool.getContext(context.Background(), MODE_READER_MV, group)
}

// takeIdleLocked removes and returns an idle connection for a command on group, or nil. The
// caller holds pool.mux.
//   - group != "": the most recently returned idle connection with group selected, else the
//     oldest one with no group selected; with steal (no slot free for a new connection) else
//     the oldest idle connection, whose selection the caller's GROUP then replaces.
//   - group == "" (a command that needs no group: by message-id, LIST, POST, transfer): the
//     oldest one with no group selected, else the oldest idle connection; its selection
//     stays, since such commands do not change it.
func (pool *Pool) takeIdleLocked(group string, steal bool) *BackendConn {
	pick := -1
	if group != "" {
		for i := len(pool.idle) - 1; i >= 0; i-- {
			if pool.idle[i].group == group {
				pick = i
				break
			}
		}
	}
	if pick < 0 {
		for i := range pool.idle {
			if pool.idle[i].group == "" {
				pick = i
				break
			}
		}
	}
	if pick < 0 && (group == "" || steal) && len(pool.idle) > 0 {
		pick = 0
	}
	if pick < 0 {
		return nil
	}
	c := pool.idle[pick].conn
	pool.idle = slices.Delete(pool.idle, pick, pick+1)
	return c
}

// poolWaiter is a GetContext waiting for a connection (Pool.waiters). Put hands a returned
// connection to it on ch (buffered: the send never blocks) and removes it from the queue in
// the same critical section.
type poolWaiter struct {
	group  string
	ch     chan *BackendConn
	passed int // how often Put gave a connection to a later waiter of another group (takeWaiterLocked)
}

// maxWaiterBypass bounds how often the oldest waiter is passed over for a later waiter whose
// group matches the returned connection: after that the next connection goes to it whatever
// its group (round-2 finding C: a steady stream of one group's connections could otherwise
// keep it waiting until its deadline).
const maxWaiterBypass = 4

// removeWaiterLocked takes w out of the queue; false when Put took it out already (then a
// connection is on w.ch or about to be). The caller holds pool.mux.
func (pool *Pool) removeWaiterLocked(w *poolWaiter) bool {
	for i, x := range pool.waiters {
		if x == w {
			pool.waiters = slices.Delete(pool.waiters, i, i+1)
			return true
		}
	}
	return false
}

// getContext is GetContext with the group of the command ("" none) that picks the idle
// connection (takeIdleLocked). Order: an idle connection with the group selected (without a
// group: one with no group selected, else any idle one), else one with no group selected,
// else a new connection in a free slot, else (group commands) the oldest idle connection
// with another group, else it queues as a waiter: Put hands it the next returned connection
// (one with its group selected first, takeWaiterLocked), and a freed slot lets it create
// one. Idle connections are taken directly only while no waiter is queued, so a newcomer never
// takes a returned connection past a waiter; a newcomer may still create a connection in a
// free slot while waiters are queued (they are woken for that slot too and the first to lock
// takes it). When creating a connection fails, it falls back to an idle connection of another
// group, else it waits and starts over (waitReconnect) before it returns the error.
func (pool *Pool) getContext(ctx context.Context, wantMode int, group string) (*BackendConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wait := pickDuration(pool.Backend.PoolWaitTimeout, DefaultPoolWaitTimeout)
	deadline := time.Now().Add(wait) // computed once: shared by every retry below

	// preferNew: the idle connection taken last had to be closed (mode, expiry): create a
	// new one in its slot before taking another idle one, as the channel pool did
	preferNew := false
	for {
		pool.mux.Lock()
		if pool.closed {
			pool.mux.Unlock()
			return nil, fmt.Errorf("connection pool is closed")
		}
		var pconn *BackendConn
		queued := len(pool.waiters) > 0
		if !preferNew && !queued {
			pconn = pool.takeIdleLocked(group, false)
		}
		create := false
		if pconn == nil && pool.activeConns < pool.maxConns {
			pool.activeConns++
			create = true
		} else if pconn == nil && !queued {
			pconn = pool.takeIdleLocked(group, true)
		}
		var w *poolWaiter
		if pconn == nil && !create {
			w = &poolWaiter{group: group, ch: make(chan *BackendConn, 1)}
			pool.waiters = append(pool.waiters, w)
		}
		pool.mux.Unlock()
		preferNew = false

		if create {
			c, err := pool.newConn(ctx, wantMode)
			if err == nil || ctx.Err() != nil {
				return c, err
			}
			// a provider that refuses another connection: an idle one of another group
			// serves the command (its GROUP switches it) instead of failing it
			pool.mux.Lock()
			if !pool.closed && len(pool.waiters) == 0 {
				pconn = pool.takeIdleLocked(group, true)
			}
			pool.mux.Unlock()
			if pconn != nil {
				if ok, perr := pool.prepareIdle(ctx, pconn, wantMode); ok {
					return pconn, nil
				} else if perr != nil {
					return nil, perr
				}
			}
			if !pool.waitReconnect(ctx) {
				return nil, err
			}
			deadline = time.Now().Add(wait)
			continue
		}
		if pconn != nil {
			ok, err := pool.prepareIdle(ctx, pconn, wantMode)
			if ok {
				return pconn, nil
			}
			if err != nil {
				return nil, err
			}
			preferNew = true // it was closed: its slot is free
			continue
		}

		c, err := pool.waitQueued(ctx, w, wait, deadline)
		if err != nil {
			return nil, err
		}
		if c != nil {
			ok, perr := pool.prepareIdle(ctx, c, wantMode)
			if ok {
				return c, nil
			}
			if perr != nil {
				return nil, perr
			}
			preferNew = true // the handed connection was closed: its slot is free
		}
		// else a slot was freed: look again
	}
}

// reconnectPause is the first pause of waitReconnect. A var for the tests.
var reconnectPause = time.Second

// waitReconnect waits before another try to connect; false: give up. The time counts for the
// whole pool from the first failure since a connection worked (downSince), so an outage costs
// Backend.ReconnectFor once, not once per article or group. The pauses double up to 30 s. A
// provider that never answered is not waited for.
func (pool *Pool) waitReconnect(ctx context.Context) bool {
	pool.mux.Lock()
	if pool.downSince.IsZero() {
		pool.downSince = time.Now()
	}
	down, answered := time.Since(pool.downSince), pool.totalCreated > 0
	pool.mux.Unlock()
	if !answered || down >= pool.Backend.ReconnectFor {
		return false
	}
	select {
	case <-time.After(max(reconnectPause, min(down, 30*time.Second))):
		return true
	case <-ctx.Done():
	case <-pool.done:
	case <-common.ShutdownChan:
	}
	return false
}

// waitQueued waits as the queued waiter w until Put hands it a connection (returned), a slot
// is freed (nil, nil: the caller tries again; w left the queue), the pool closes, ctx ends or
// the deadline passes (error; w left the queue, and a connection handed to it meanwhile goes
// back to the pool). While no slot is free a slot token keeps w queued in its place.
func (pool *Pool) waitQueued(ctx context.Context, w *poolWaiter, wait time.Duration, deadline time.Time) (*BackendConn, error) {
	var timeout <-chan time.Time // nil (blocks forever) when wait == 0: ctx only
	var timer *time.Timer
	if wait > 0 {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			remaining = 0
		}
		timer = time.NewTimer(remaining)
		timeout = timer.C
		defer timer.Stop()
	}
	// leave takes w out of the queue for good; a connection Put handed to it meanwhile goes
	// back to the pool (Put hands it to the next waiter or files it)
	leave := func() {
		pool.mux.Lock()
		removed := pool.removeWaiterLocked(w)
		pool.mux.Unlock()
		if !removed {
			if hc := <-w.ch; hc != nil {
				_ = pool.Put(hc)
			}
		}
	}
	for {
		select {
		case hc := <-w.ch:
			return hc, nil
		case <-pool.slotFree:
			pool.mux.Lock()
			if pool.closed || pool.activeConns < pool.maxConns {
				removed := pool.removeWaiterLocked(w)
				pool.mux.Unlock()
				if !removed {
					// handed a connection in the meantime: the slot token is not this
					// waiter's to use, so pass it on to the next queued waiter
					pool.signalSlotFree()
					return <-w.ch, nil
				}
				return nil, nil
			}
			pool.mux.Unlock() // no slot (another caller took it): keep the place in the queue
		case <-pool.done:
			leave()
			return nil, fmt.Errorf("connection pool is closed")
		case <-timeout:
			leave()
			return nil, fmt.Errorf("%w after %v", ErrPoolWaitTimeout, wait)
		case <-ctx.Done():
			leave()
			return nil, ctx.Err()
		}
	}
}

// takeWaiterLocked removes and returns the waiter a connection with group selected goes to:
// the first queued waiter for that group, else the first queued waiter (its GROUP switches
// the connection; a waiter without a group keeps it); nil when none is queued. The oldest
// waiter is passed over at most maxWaiterBypass times, then it gets the connection. The
// caller holds pool.mux.
func (pool *Pool) takeWaiterLocked(group string) *poolWaiter {
	if len(pool.waiters) == 0 {
		return nil
	}
	pick := 0
	if group != "" && pool.waiters[0].group != group && pool.waiters[0].passed < maxWaiterBypass {
		for i, w := range pool.waiters {
			if w.group == group {
				pick = i
				break
			}
		}
		if pick > 0 {
			pool.waiters[0].passed++
		}
	}
	w := pool.waiters[pick]
	pool.waiters = slices.Delete(pool.waiters, pick, pick+1)
	return w
}

// prepareIdle makes an idle connection taken from the pool ready for wantMode. ok: hand it
// out. Otherwise it was closed (mode switch failed, reader mode for a stream caller, expired):
// err is ctx's error when ctx ended the switch, else nil and the caller tries again.
func (pool *Pool) prepareIdle(ctx context.Context, pconn *BackendConn, wantMode int) (ok bool, err error) {
	pconn.mux.Lock()
	if pconn.ModeStream && wantMode == MODE_READER_MV {
		// bounded by ConnectTimeout and ended by ctx, like the switch of a new connection
		if err := pconn.switchModeCtx(ctx, MODE_READER_MV); err != nil {
			pconn.mux.Unlock()
			pool.closeConn(pconn, true)
			log.Printf("[NNTP-POOL] Failed to switch mode: provider='%s': %v", pool.Backend.providerLabel(), err)
			if cerr := ctx.Err(); cerr != nil {
				return false, cerr
			}
			time.Sleep(time.Second)
			return false, nil
		}
		pconn.mux.Unlock()
	} else if pconn.ModeReader && wantMode == MODE_STREAM_MV {
		// INN does not allow switching to mode stream when mode reader is active
		// we must close this connection and create a new one
		log.Printf("[NNTP-POOL] want streaming but got connection in reader mode, closing and getting a new one")
		pconn.mux.Unlock()
		pool.closeConn(pconn, true)
		return false, nil
	} else {
		pconn.mux.Unlock()
	}
	// Check if connection is still valid
	if pool.isConnectionValid(pconn) {
		return true, nil
	}
	// Connection expired, close it and create a new one
	pool.closeConn(pconn, true)
	return false, nil
}

// newConn creates a connection in the slot the caller reserved (activeConns counts it
// already) and switches it to wantMode; on any error the slot is freed.
func (pool *Pool) newConn(ctx context.Context, wantMode int) (*BackendConn, error) {
	pconn, stopWatch, err := pool.createConnection(ctx)
	if err != nil {
		// Connect closed its socket on every error path (abortConnect)
		pool.failSlot()
		log.Printf("[NNTP-POOL] Failed to create new connection: provider='%s': %v", pool.Backend.providerLabel(), err)
		return nil, err
	}
	// counted as created now, so a SwitchMode failure (closed below, totalClosed++)
	// keeps created - closed == active
	pool.mux.Lock()
	pool.totalCreated++
	pool.trackConnLocked(pconn)
	pool.mux.Unlock()
	// the mode switch is part of the setup: bounded by ConnectTimeout in total, like
	// Connect, and still watched for ctx
	err = pconn.switchModeBounded(wantMode)
	stopWatch()
	if err == nil && ctx.Err() != nil {
		err = ctx.Err() // cancelled after the switch: the watcher closed the socket
	}
	if err != nil {
		pool.closeConn(pconn, true) // frees the slot
		pool.mux.Lock()
		pool.failedConns++
		pool.mux.Unlock()
		log.Printf("[NNTP-POOL] Failed to switch mode: provider='%s': %v", pool.Backend.providerLabel(), err)
		return nil, err
	}
	pconn.UpdateLastUsed() // Mark as used since we're handing it out
	pool.mux.Lock()
	pool.downSince = time.Time{}
	pool.mux.Unlock()
	return pconn, nil
}

// failSlot releases the slot reserved for a connection that could not be created.
func (pool *Pool) failSlot() {
	pool.mux.Lock()
	pool.activeConns--
	pool.failedConns++
	pool.mux.Unlock()
	pool.signalSlotFree()
}

// signalSlotFree tells one waiting GetContext that a slot was freed (slotFree). A token
// nobody takes stays for a later waiter, which then re-checks the slots; when the channel is
// full there are enough tokens already.
func (pool *Pool) signalSlotFree() {
	select {
	case pool.slotFree <- struct{}{}:
	default:
	}
}

// strayLogEvery is the shortest gap between two log lines about connections Put closed for
// unread reply bytes.
const strayLogEvery = time.Minute

// logStrayClose counts a connection Put closes for n unread reply bytes and logs it, at most
// once per strayLogEvery with the running total for this pool.
func (pool *Pool) logStrayClose(n int) {
	total := pool.strayClosed.Add(1)
	now := time.Now().UnixNano()
	last := pool.strayLogged.Load()
	if last != 0 && now-last < int64(strayLogEvery) {
		return
	}
	if !pool.strayLogged.CompareAndSwap(last, now) {
		return
	}
	log.Printf("[NNTP-POOL] closing connection to %s:%d: %d unread bytes after the last reply (%d connections closed for this so far)",
		pool.Backend.Host, pool.Backend.Port, n, total)
}

// Put returns a connection to the pool. A healthy one goes straight to a queued waiter (one
// for the group it has selected first, takeWaiterLocked), else it is filed into idle under
// that group (BackendConn.selected); one marked for close, disconnected or with unread reply
// bytes is closed.
func (pool *Pool) Put(conn *BackendConn) error {
	if conn == nil {
		return nil
	}
	forceClose := false
	group := ""
	// Check if connection should be closed
	conn.mux.Lock()
	if conn.forceClose || conn.closing.Load() || !conn.IsConnected() {
		forceClose = true
	} else if n := conn.unreadReplyBytes(); n > 0 {
		// The last reply had more lines than its command allows (e.g. a block after a
		// 430, 411 or 423): the next command on this connection would read them as its
		// own reply and every later reply would be off by one. Close it instead.
		pool.logStrayClose(n)
		forceClose = true
	}
	if conn.selected != nil {
		group = conn.selected.Name
	}
	conn.mux.Unlock()

	if forceClose {
		pool.closeConn(conn, true)
		return nil
	}
	conn.UpdateLastUsed() // set lastused before returning to pool

	pool.mux.Lock()
	if pool.closed {
		pool.mux.Unlock()
		pool.closeConn(conn, true)
		return nil
	}
	pool.downSince = time.Time{} // it works
	if w := pool.takeWaiterLocked(group); w != nil {
		w.ch <- conn // buffered, never blocks: handed straight to the waiter, as the channel did
		pool.mux.Unlock()
		return nil
	}
	if len(pool.idle) >= pool.maxConns {
		pool.mux.Unlock()
		log.Printf("[NNTP-POOL] ERROR: Pool is full or closed. Closing conn for %s:%d", pool.Backend.Host, pool.Backend.Port)
		pool.closeConn(conn, true)
		return nil
	}
	pool.idle = append(pool.idle, idleConn{conn: conn, group: group})
	pool.mux.Unlock()
	return nil
}

// Closes a specific connection. Always call it with lock=true: the byte totals of the
// connection are collected (and its liveConns entry removed) only in the locked branch, so
// lock=false would strand the entry and keep the connection alive in Stats.
func (pool *Pool) closeConn(client *BackendConn, lock bool) error {

	if client == nil {
		return nil
	}

	// Only a real connected→closed transition frees a slot: a connection
	// closed before (e.g. force-closed twice) must not be counted again.
	closed := client.closeFromPool()
	// Remove from active connections
	if lock && closed {
		pool.mux.Lock()
		pool.totalClosed++
		pool.activeConns--
		// The socket is closed: the connection's counters are final and are
		// taken over into the pool totals before the connection is dropped.
		pool.collectBytesLocked(client)
		pool.mux.Unlock()
		pool.signalSlotFree()
	}
	return nil
}

// trackConnLocked registers a freshly created connection, so its byte counters
// are part of Stats while it lives. Caller holds pool.mux.
func (pool *Pool) trackConnLocked(client *BackendConn) {
	if client == nil {
		return
	}
	if pool.liveConns == nil {
		pool.liveConns = make(map[*BackendConn]struct{}, pool.maxConns)
	}
	pool.liveConns[client] = struct{}{}
}

// collectBytesLocked adds the byte counters of a closed connection to the pool
// totals and drops it from the live set, once. Caller holds pool.mux.
func (pool *Pool) collectBytesLocked(client *BackendConn) {
	if client == nil || pool.liveConns == nil {
		return
	}
	if _, ok := pool.liveConns[client]; !ok {
		return // not created by this pool, or already collected
	}
	delete(pool.liveConns, client)
	pool.txBytesRaw += client.TxBytesRaw()
	pool.txBytesWire += client.TxBytesWire()
	pool.rxBytesRaw += client.RxBytesRaw()
	pool.rxBytesWire += client.RxBytesWire()
}

// closePoolDrainWait bounds how long ClosePool waits for connections that are being closed
// (ForceCloseConn closes asynchronously and frees the slot from its own goroutine) before it
// reports the connections that are still counted as active.
const closePoolDrainWait = time.Second

// closePoolDrainPoll is the poll interval of that wait.
const closePoolDrainPoll = 5 * time.Millisecond

// Close closes all connections in the pool
func (pool *Pool) ClosePool() error {
	pool.mux.Lock()
	if pool.closed {
		pool.mux.Unlock()
		log.Printf("[NNTP-POOL] Pool is already closed")
		return nil
	}
	pool.closed = true
	if pool.done != nil {
		close(pool.done) // wakes the waiting GetContext calls: they return "closed"
	}
	log.Printf("[NNTP-POOL] Closing (%s:%d) active=%d", pool.Backend.Host, pool.Backend.Port, pool.activeConns)
	allClosed := pool.activeConns == 0
	pool.mux.Unlock()

	if !allClosed {
		// Close the idle connections. Connections handed back with ForceCloseConn just
		// before (workers closing their connections on exit) free their slots from their own
		// goroutine: give them closePoolDrainWait, closing whatever is filed as idle
		// meanwhile, before the remaining count is reported.
		deadline := time.Now().Add(closePoolDrainWait)
		for {
			pool.CloseIdleConns()
			pool.mux.RLock()
			active := pool.activeConns
			pool.mux.RUnlock()
			if active <= 0 || !time.Now().Before(deadline) {
				break
			}
			time.Sleep(closePoolDrainPoll)
		}
	}

	pool.mux.Lock()
	if pool.activeConns > 0 {
		log.Printf("[NNTP-POOL] WARNING: Pool closed with positive count %d active connections remaining ?!?!", pool.activeConns)
	}
	log.Printf("[NNTP-POOL] Closed (%s:%d) created: %d, closed: %d, active: %d, failed: %d", pool.Backend.Host, pool.Backend.Port, pool.totalCreated, pool.totalClosed, pool.activeConns, pool.failedConns)
	pool.mux.Unlock()
	return nil
}

// CloseIdleConns closes every idle connection, synchronously: ForceCloseConn would free the
// slot from a goroutine after ClosePool took its count, and every clean run ended with a
// "positive count" warning for its idle connections.
func (pool *Pool) CloseIdleConns() {
	pool.mux.Lock()
	idle := pool.idle
	pool.idle = nil
	pool.mux.Unlock()
	for _, ic := range idle {
		ic.conn.closing.Store(true) // never handed out again
		_ = pool.closeConn(ic.conn, true)
	}
}

// Stats returns pool statistics
func (pool *Pool) Stats() PoolStats {
	pool.mux.RLock()
	defer pool.mux.RUnlock()

	stats := PoolStats{
		MaxConnections:    pool.maxConns,
		ActiveConnections: pool.activeConns,
		IdleConnections:   len(pool.idle),
		TotalCreated:      pool.totalCreated,
		TotalClosed:       pool.totalClosed,
		Closed:            pool.closed,
		TxBytesRaw:        pool.txBytesRaw,
		TxBytesWire:       pool.txBytesWire,
		RxBytesRaw:        pool.rxBytesRaw,
		RxBytesWire:       pool.rxBytesWire,
	}
	// The closed connections' octets are in the totals above; add what the
	// live ones have moved so far (their counters are atomic).
	for conn := range pool.liveConns {
		stats.TxBytesRaw += conn.TxBytesRaw()
		stats.TxBytesWire += conn.TxBytesWire()
		stats.RxBytesRaw += conn.RxBytesRaw()
		stats.RxBytesWire += conn.RxBytesWire()
	}
	return stats
}

// PoolStats contains pool statistics
type PoolStats struct {
	MaxConnections    int
	ActiveConnections int
	IdleConnections   int
	TotalCreated      int64
	TotalClosed       int64
	Closed            bool
	// Octets this pool's connections moved, closed and live ones together:
	// Raw as the NNTP layer saw them, Wire as they crossed the socket. They
	// differ only with COMPRESS DEFLATE (nntp-client-compress.go).
	TxBytesRaw  int64
	TxBytesWire int64
	RxBytesRaw  int64
	RxBytesWire int64
}

// createConnection creates a new NNTP client connection
// createConnection dials and sets up a new connection. While the setup runs, a watcher closes
// the connection's socket when ctx is done, so a server that trickles its greeting or login
// reply cannot hold the caller after it gave up (Connect itself is bounded by ConnectTimeout
// in total). The returned stopWatch ends the watcher; the caller calls it once after the rest
// of the setup (the mode switch). On an error the watcher is already stopped.
func (pool *Pool) createConnection(ctx context.Context) (*BackendConn, func(), error) {
	//log.Printf("[NNTP-POOL] Creating new connection to %s:%d", pool.Backend.Host, pool.Backend.Port)
	client := NewConn(pool.Backend)
	client.Pool = pool // Set the pool reference BEFORE calling Connect()

	done := make(chan struct{})
	var watch sync.WaitGroup
	if ctx.Done() != nil {
		watch.Add(1)
		go func() {
			defer watch.Done()
			select {
			case <-ctx.Done():
				client.closeSock() // the blocked setup read fails at once
			case <-done:
			}
		}()
	}
	var once sync.Once
	stopWatch := func() {
		once.Do(func() {
			close(done)
			watch.Wait()
		})
	}

	if err := client.ConnectContext(ctx); err != nil {
		stopWatch()
		if ctx.Err() != nil {
			err = fmt.Errorf("%w (%v)", ctx.Err(), err)
		}
		log.Printf("[NNTP-POOL] Failed to create connection to %s:%d: %v", pool.Backend.Host, pool.Backend.Port, err)
		return nil, nil, fmt.Errorf("failed to create connection: %w", err)
	}
	if ctx.Err() != nil {
		// done before the socket was dialed: the watcher had nothing to close yet
		stopWatch()
		client.closeFromPool() // not tracked by the pool yet: the caller frees the slot
		return nil, nil, fmt.Errorf("failed to create connection: %w", ctx.Err())
	}
	log.Printf("[NNTP-POOL] Successfully created connection to %s:%d", pool.Backend.Host, pool.Backend.Port)
	return client, stopWatch, nil
}

// isConnectionValid checks if a connection is still valid and not expired
func (pool *Pool) isConnectionValid(client *BackendConn) bool {
	if client == nil {
		return false
	}

	// Acquire read lock to safely access client fields
	client.mux.Lock()
	defer client.mux.Unlock()

	if client.forceClose || client.closing.Load() || !client.IsConnected() {
		return false
	}

	// Check if connection has been idle too long (idleTimeout 0: never expires)
	if pool.idleTimeout > 0 && time.Since(client.lastUsed) > pool.idleTimeout {
		return false
	}

	return true
}

// Cleanup periodically cleans up expired connections
func (pool *Pool) Cleanup() {
	pool.mux.Lock()
	if pool.closed {
		pool.mux.Unlock()
		return
	}
	pool.mux.Unlock()

	// Take the idle connections out and check each for expiration (isConnectionValid takes
	// the connection's lock: never under pool.mux). Meanwhile a Get finds none of them idle
	// and queues or creates in a free slot, as when the channel pool drained its channel; the
	// valid ones go to such waiters first.
	pool.mux.Lock()
	idle := pool.idle
	pool.idle = make([]idleConn, 0, max(pool.maxConns, 0))
	pool.mux.Unlock()
	keep := make([]idleConn, 0, len(idle))
	for _, ic := range idle {
		if pool.isConnectionValid(ic.conn) {
			keep = append(keep, ic)
		} else {
			pool.closeConn(ic.conn, true)
		}
	}
	if len(keep) == 0 {
		return
	}

	// Hand the valid ones to waiters or put them back in front, with their groups: they are
	// older than any connection returned meanwhile. A pool closed meanwhile closes them.
	pool.mux.Lock()
	if pool.closed {
		pool.mux.Unlock()
		for _, ic := range keep {
			ic.conn.closing.Store(true)
			pool.closeConn(ic.conn, true)
		}
		return
	}
	back := make([]idleConn, 0, len(keep))
	for _, ic := range keep {
		if w := pool.takeWaiterLocked(ic.group); w != nil {
			w.ch <- ic.conn // a waiter queued while the connections were being checked
			continue
		}
		back = append(back, ic)
	}
	pool.idle = append(back, pool.idle...)
	pool.mux.Unlock()
}

// startCleanupWorker starts a goroutine that periodically cleans up expired connections
func (pool *Pool) startCleanupWorker() {
	var closed bool
	for {
		time.Sleep(5 * time.Second)
		pool.Cleanup()
		// Check if pool is closed
		pool.mux.RLock()
		closed = pool.closed
		pool.mux.RUnlock()
		if closed {
			return
		}
	}
}

// FileCachedListNewsgroups returns the remote newsgroup list, cached in
// cacheDir/<provider host>.list. cacheDir comes from the caller's -data root
// (e.g. filepath.Join(dataDir, "cache")); WriteNewsgroupListToFile creates it.
func (pool *Pool) FileCachedListNewsgroups(cacheDir string) ([]string, error) {
	host := pool.Backend.cacheHost()
	if host != filepath.Base(host) {
		return nil, fmt.Errorf("provider host %q is not a host name", host) // the file must stay in cacheDir
	}
	cacheFile := filepath.Join(cacheDir, fmt.Sprintf("%s.list", host))
	groups, err := LoadNewsgroupListFromFile(cacheFile)
	if len(groups) > 0 && err == nil {
		return groups, nil
	} else if err != nil {
		log.Printf("[NNTP-POOL] Failed to load cached newsgroup list from %s: %v", cacheFile, err)
	}
	log.Printf("[NNTP-POOL] No valid cached newsgroup list found at %s, fetching from server...", cacheFile)
	remoteGroups, err := pool.ListNewsgroups()
	if err != nil {
		return nil, err
	}
	if err := WriteNewsgroupListToFile(cacheFile, remoteGroups); err != nil {
		log.Printf("[NNTP-POOL] Failed to write cached newsgroup list to %s: %v", cacheFile, err)
	}
	var returnGroups []string
	for i := range remoteGroups {
		returnGroups = append(returnGroups, remoteGroups[i].Name)
	}
	return returnGroups, nil
}

func WriteNewsgroupListToFile(filename string, groups []GroupInfo) error {
	// Ensure the directory exists
	dir := filepath.Dir(filename)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}
	// A partial list would silently exclude groups from routing for 24 hours.
	file, err := os.CreateTemp(dir, ".newsgroups-*")
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}
	defer os.Remove(file.Name())
	writer := bufio.NewWriter(file)
	for _, group := range groups {
		line := fmt.Sprintf("%s\n", group.Name)
		_, err := writer.WriteString(line)
		if err != nil {
			_ = file.Close()
			return fmt.Errorf("failed to write to file: %w", err)
		}
	}
	if err := writer.Flush(); err != nil {
		_ = file.Close()
		return fmt.Errorf("failed to flush writer: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("failed to close newsgroup list: %w", err)
	}
	return os.Rename(file.Name(), filename)
}

func LoadNewsgroupListFromFile(filename string) ([]string, error) {
	var groups []string
	file, err := os.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()
	// check file age
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("failed to stat file: %w", err)
	}
	if time.Since(info.ModTime()) > 24*time.Hour {
		// A concurrent refresh may already have replaced the file we opened.
		log.Printf("[NNTP-POOL] Cache file %s is stale (age: %v), refreshing...", filename, time.Since(info.ModTime()))
		return nil, nil
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(nil, 1<<20) // LIST lines are up to 1 MiB (DefaultClientMaxLineBytes), not 64 KiB
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			log.Printf("[NNTP-POOL] Failed to parse group info from line %q: %v", line, err)
			continue
		}
		groups = append(groups, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read file: %w", err)
	}
	log.Printf("[NNTP-POOL] Loaded %d newsgroups from cache file %s", len(groups), filename)
	return groups, nil
}
