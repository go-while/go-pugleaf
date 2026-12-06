package nntp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

// Package nntp provides connection pool management for go-pugleaf.

// Pool manages a pool of NNTP client connections
type Pool struct {
	mux         sync.RWMutex
	Backend     *BackendConfig // links to internal/nntp/nntp-client.go:68
	connections chan *BackendConn
	maxConns    int
	activeConns int
	failedConns uint64
	idleTimeout time.Duration
	closed      bool
	chanClosed  bool

	// Statistics
	totalCreated int64
	totalClosed  int64

	// Connections closed by Put for unread reply bytes: the count, and when the last log
	// line about them was written (unix nanoseconds), so a server that appends lines to
	// every reply logs once per strayLogEvery, not once per request.
	strayClosed atomic.Int64
	strayLogged atomic.Int64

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

	// slotFree gets a token (non-blocking, capacity maxConns) whenever a slot is freed
	// without a connection coming back on connections (a connection closed, a failed
	// create). GetContext waiting for a slot wakes on it and tries to create one: without
	// it a waiter slept until a connection was returned or its wait timed out, although a
	// slot was free (a force-closed connection after a read timeout). nil in a Pool not
	// made by NewPool: never signalled.
	slotFree chan struct{}
}

var ErrNewsgroupNotFound = fmt.Errorf("newsgroup not found")
var ErrArticleNotFound = fmt.Errorf("article not found")
var ErrArticleRemoved = fmt.Errorf("article removed (DMCA)")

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
		connections: make(chan *BackendConn, cfg.MaxConns),
		maxConns:    cfg.MaxConns,
		idleTimeout: pickDuration(cfg.IdleExpire, DefaultConnExpire), // 0 (IdleExpire < 0): never expire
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

	// Get a connection from the pool
	client, err := pool.Get(MODE_READER_MV)
	if err != nil {
		return nil, fmt.Errorf("failed to get connection: %w", err)
	}

	// Perform the XOVER command
	result, err := client.XOver(group, start, end, enforceLimit)
	if !xoverKeepsConn(err) {
		// Close connection on error
		client.ForceCloseConn()
		return nil, err
	}
	// Put back connection only if no error (or a harmless one)
	pool.Put(client)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// xoverKeepsConn reports whether a connection stays usable after BackendConn.XOver returned
// err: on success, an argument refused before anything was written (ErrInvalidCommandArg),
// and a 423 (the status line was read completely). Every other error closes it.
func xoverKeepsConn(err error) bool {
	return err == nil || errors.Is(err, ErrInvalidCommandArg) || errors.Is(err, ErrNoArticlesInRange)
}

// HeldConn keeps one pooled connection for a series of commands of one caller (Pool.Hold), so
// they all run on the same connection and its selected group is reused: a series of XOVER
// windows on one group (the fetcher's start-by-date search) sends one GROUP, instead of one
// per connection the pool hands out in between, where other groups' commands may have
// selected another group. The connection is taken from the pool on the first command and
// goes back on Release; a command whose error closed the connection takes a new one on the
// next call. Not safe for concurrent use.
type HeldConn struct {
	pool *Pool
	conn *BackendConn
}

// Hold returns a HeldConn of this pool; it takes no connection until its first command. The
// caller must call Release when the series is done.
func (pool *Pool) Hold() *HeldConn {
	return &HeldConn{pool: pool}
}

// XOver is Pool.XOver on the held connection. Between commands the held connection gets the
// checks Put gives a returned one (connReusable): one with unread reply data after its last
// reply (a broken server's stray lines after a 423 or after the terminator) is closed and the
// next command takes a fresh connection, which selects the group again.
func (h *HeldConn) XOver(group string, start, end int64, enforceLimit bool) ([]OverviewLine, error) {
	h.pool.mux.RLock()
	closed := h.pool.closed
	h.pool.mux.RUnlock()
	if closed {
		h.Release() // Put closes it on a closed pool
		return nil, fmt.Errorf("connection pool is closed")
	}
	if h.conn != nil && !h.pool.isConnectionValid(h.conn) {
		h.drop() // closed, marked for close or idle too long since the last command
	}
	if h.conn == nil {
		client, err := h.pool.Get(MODE_READER_MV)
		if err != nil {
			return nil, fmt.Errorf("failed to get connection: %w", err)
		}
		h.conn = client
	}
	result, err := h.conn.XOver(group, start, end, enforceLimit)
	if !xoverKeepsConn(err) {
		h.drop()
		return nil, err
	}
	if !h.pool.connReusable(h.conn) {
		h.drop() // stray lines after the reply: the reply itself was complete
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// drop closes the held connection (ForceCloseConn: Put closes it and frees its slot) and
// forgets it; the next command takes a fresh one.
func (h *HeldConn) drop() {
	h.conn.ForceCloseConn()
	h.conn = nil
}

// Release returns the held connection to the pool (if it holds one). The HeldConn may be
// used again afterwards; it then takes a connection anew.
func (h *HeldConn) Release() {
	if h.conn != nil {
		_ = h.pool.Put(h.conn)
		h.conn = nil
	}
}

func (pool *Pool) XHdr(group string, header string, start, end int64) ([]HeaderLine, error) {
	// Get a connection from the pool
	client, err := pool.Get(MODE_READER_MV)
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
	// Get a connection from the pool
	client, err := pool.Get(MODE_READER_MV)
	if err != nil {
		close(xhdrChan)
		return fmt.Errorf("failed to get connection: %w", err)
	}

	// Handle connection cleanup in a goroutine so the function can return immediately
	go func() {
		_ = pool.streamXHdr(client, group, header, start, end, xhdrChan, shutdownChan, false)
	}()

	return nil
}

// XHdrStreamedWait is XHdrStreamed that returns only when the stream has ended, with the
// stream's error: nil only when every requested range was read up to its terminating dot.
// A cut-off stream (read error or timeout, over-long line, too many lines, 411, shutdown)
// returns its error and the connection is closed. xhdrChan is closed in every case, so the
// caller must read it from another goroutine.
func (pool *Pool) XHdrStreamedWait(group string, header string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}) error {
	return pool.readXHdrRange(group, header, start, end, xhdrChan, shutdownChan, false)
}

// XHdrFetchRange streams message IDs like XHdrStreamedWait; XHdrContinuationLimit identifies
// the covered prefix if the provider caps its replies, and records outside start-end are skipped.
// The caller must read xhdrChan concurrently. The channel closes on every return.
func (pool *Pool) XHdrFetchRange(group string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}) error {
	return pool.readXHdrRange(group, "message-id", start, end, xhdrChan, shutdownChan, true)
}

func (pool *Pool) readXHdrRange(group, header string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}, fetchRange bool) error {
	client, err := pool.Get(MODE_READER_MV)
	if err != nil {
		close(xhdrChan)
		return fmt.Errorf("failed to get connection: %w", err)
	}
	return pool.streamXHdr(client, group, header, start, end, xhdrChan, shutdownChan, fetchRange)
}

// streamXHdr returns the connection to the pool after replies consumed in full.
// It closes the connection after errors that could leave a reply unread.
func (pool *Pool) streamXHdr(client *BackendConn, group string, header string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}, fetchRange bool) error {
	if err := client.xhdrStreamed(group, header, start, end, xhdrChan, shutdownChan, fetchRange); err != nil {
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
	article, err := client.GetArticle(messageID, bulkmode)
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

	// Get a connection from the pool
	client, err := pool.Get(MODE_READER_MV)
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
// expires; one deadline covers all retries.
func (pool *Pool) GetContext(ctx context.Context, wantMode int) (*BackendConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wait := pickDuration(pool.Backend.PoolWaitTimeout, DefaultPoolWaitTimeout)
	deadline := time.Now().Add(wait) // computed once: shared by the goto newConn retries

	pool.mux.RLock()
	if pool.closed {
		pool.mux.RUnlock()
		pool.mux.Lock()
		if pool.closed && pool.activeConns == 0 && !pool.chanClosed {
			close(pool.connections)
			pool.chanClosed = true
		}
		pool.mux.Unlock()
		return nil, fmt.Errorf("connection pool is closed")
	}
	pool.mux.RUnlock()

	// Try to get an existing idle connection without waiting
	select {
	case pconn, ok := <-pool.connections:
		if !ok {
			return nil, fmt.Errorf("connection pool is closed")
		}
		pconn.mux.Lock()
		if pconn.ModeStream && wantMode == MODE_READER_MV {
			// bounded by ConnectTimeout and ended by ctx, like the switch of a new connection
			if err := pconn.switchModeCtx(ctx, MODE_READER_MV); err != nil {
				pconn.mux.Unlock()
				pool.closeConn(pconn, true)
				log.Printf("[NNTP-POOL] Failed to switch mode: provider='%s': %v", pool.Backend.providerLabel(), err)
				if cerr := ctx.Err(); cerr != nil {
					return nil, cerr
				}
				time.Sleep(time.Second)
				goto newConn
			} else {
				pconn.mux.Unlock()
			}
		} else if pconn.ModeReader && wantMode == MODE_STREAM_MV {
			// INN does not allow switching to mode stream when mode reader is active
			// we must close this connection and create a new one
			log.Printf("[NNTP-POOL] want streaming but got connection in reader mode, closing and getting a new one")
			pconn.mux.Unlock()
			pool.closeConn(pconn, true)
			break // exit select to create a new connection
		} else {
			pconn.mux.Unlock()
		}
		// Check if connection is still valid
		if pool.isConnectionValid(pconn) {
			return pconn, nil
		}
		// Connection expired, close it and create a new one
		pool.closeConn(pconn, true)

	default:
		// No idle connections available
	}

newConn:
	// Create new connection if under limit
	pool.mux.Lock()
	if pool.activeConns < pool.maxConns {
		pool.activeConns++
		pool.mux.Unlock()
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
		return pconn, nil
	}
	pool.mux.Unlock()

	// Wait for a connection to become available
	var timeout <-chan time.Time // nil (blocks forever) when wait == 0: ctx only
	var timer *time.Timer
	if wait > 0 {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("%w after %v", ErrPoolWaitTimeout, wait)
		}
		timer = time.NewTimer(remaining)
		timeout = timer.C
	}
	select {
	case pconn, ok := <-pool.connections:
		if timer != nil {
			timer.Stop()
		}
		if !ok {
			return nil, fmt.Errorf("connection pool is closed")
		}
		pconn.mux.Lock()
		if pconn.ModeStream && wantMode == MODE_READER_MV {
			// bounded by ConnectTimeout and ended by ctx, like the switch of a new connection
			if err := pconn.switchModeCtx(ctx, MODE_READER_MV); err != nil {
				pconn.mux.Unlock()
				pool.closeConn(pconn, true)
				log.Printf("[NNTP-POOL] Failed to switch mode: provider='%s': %v", pool.Backend.providerLabel(), err)
				if cerr := ctx.Err(); cerr != nil {
					return nil, cerr
				}
				time.Sleep(time.Second)
				goto newConn
			} else {
				pconn.mux.Unlock()
			}
		} else if pconn.ModeReader && wantMode == MODE_STREAM_MV {
			// INN does not allow switching to mode stream when mode reader is active
			// we must close this connection and create a new one
			log.Printf("[NNTP-POOL] want streaming but got connection in reader mode, closing and getting a new one")
			pconn.mux.Unlock()
			pool.closeConn(pconn, true)
			goto newConn
		} else {
			pconn.mux.Unlock()
		}
		if pool.isConnectionValid(pconn) {
			return pconn, nil
		}
		// Connection expired, close and create new one
		pool.closeConn(pconn, true)
		goto newConn
	case <-pool.slotFree:
		// a slot was freed (a connection closed): create a connection in it. Another
		// caller may have taken it first: then this one waits again, with the same deadline.
		if timer != nil {
			timer.Stop()
		}
		pool.mux.RLock()
		closed := pool.closed
		pool.mux.RUnlock()
		if closed {
			return nil, fmt.Errorf("connection pool is closed")
		}
		goto newConn
	case <-timeout:
		// Timeout waiting for a connection
		return nil, fmt.Errorf("%w after %v", ErrPoolWaitTimeout, wait)
	case <-ctx.Done():
		if timer != nil {
			timer.Stop()
		}
		return nil, ctx.Err()
	}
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

// connReusable reports whether conn may run another command: it is not marked for close and
// still connected, and no server data sits unread after its last reply. The last reply had
// more lines than its command allows when there is (e.g. a block after a 430, 411 or 423): the
// next command on this connection would read them as its own reply and every later reply
// would be off by one, so the connection must be closed; that case is counted and logged
// (logStrayClose). Used by Put and by HeldConn between its commands.
func (pool *Pool) connReusable(conn *BackendConn) bool {
	conn.mux.Lock()
	defer conn.mux.Unlock()
	if conn.forceClose || conn.closing.Load() || !conn.IsConnected() {
		return false
	}
	if n := conn.unreadReplyBytes(); n > 0 {
		pool.logStrayClose(n)
		return false
	}
	return true
}

// Put returns a connection to the pool
func (pool *Pool) Put(conn *BackendConn) error {
	forceClose := false
	// Check if connection should be closed
	if conn != nil && !pool.connReusable(conn) {
		forceClose = true
	}

	pool.mux.RLock()
	if pool.closed || forceClose {
		pool.mux.RUnlock()

		pool.closeConn(conn, true)

		pool.mux.Lock()
		if pool.closed && pool.activeConns == 0 && !pool.chanClosed {
			close(pool.connections)
			pool.chanClosed = true
		}
		pool.mux.Unlock()
		return nil
	}
	pool.mux.RUnlock()

	conn.UpdateLastUsed() // set lastused before returning to pool
	// Try to return connection to pool
	select {
	case pool.connections <- conn:
		// put into pool
		return nil
	default:
		log.Printf("[NNTP-POOL] ERROR: Pool is full or closed. Closing conn for %s:%d", pool.Backend.Host, pool.Backend.Port)
		pool.closeConn(conn, true)
		return nil
	}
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
	if !pool.chanClosed && pool.activeConns == 0 {
		pool.chanClosed = true
		close(pool.connections)
	}
	log.Printf("[NNTP-POOL] Closing (%s:%d) active=%d", pool.Backend.Host, pool.Backend.Port, pool.activeConns)
	allClosed := pool.activeConns == 0
	pool.mux.Unlock()

	if !allClosed {
		// Close the idle connections. Connections handed back with ForceCloseConn just
		// before (workers closing their connections on exit) free their slots from their own
		// goroutine: give them closePoolDrainWait, closing whatever lands in the idle channel
		// meanwhile, before the remaining count is reported.
		deadline := time.Now().Add(closePoolDrainWait)
		for {
			pool.closeIdleConns()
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
	if !pool.chanClosed && pool.activeConns == 0 {
		pool.chanClosed = true
		close(pool.connections)
	}
	if pool.activeConns > 0 {
		log.Printf("[NNTP-POOL] WARNING: Pool closed with positive count %d active connections remaining ?!?!", pool.activeConns)
	}
	log.Printf("[NNTP-POOL] Closed (%s:%d) created: %d, closed: %d, active: %d, failed: %d", pool.Backend.Host, pool.Backend.Port, pool.totalCreated, pool.totalClosed, pool.activeConns, pool.failedConns)
	pool.mux.Unlock()
	return nil
}

// closeIdleConns closes every connection waiting in the idle channel, synchronously:
// ForceCloseConn would free the slot from a goroutine after ClosePool took its count, and every
// clean run ended with a "positive count" warning for its idle connections.
func (pool *Pool) closeIdleConns() {
	for {
		select {
		case conn, ok := <-pool.connections:
			if !ok {
				return
			}
			if conn != nil {
				conn.closing.Store(true) // never handed out again
				_ = pool.closeConn(conn, true)
			}
		default:
			return
		}
	}
}

// Stats returns pool statistics
func (pool *Pool) Stats() PoolStats {
	pool.mux.RLock()
	defer pool.mux.RUnlock()

	stats := PoolStats{
		MaxConnections:    pool.maxConns,
		ActiveConnections: pool.activeConns,
		IdleConnections:   len(pool.connections),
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

	// Check connections in the pool for expiration
	var validConnections []*BackendConn

	// Drain the channel and check each connection
	for {
		select {
		case client := <-pool.connections:
			if pool.isConnectionValid(client) {
				validConnections = append(validConnections, client)
			} else {
				pool.closeConn(client, true)
			}
		default:
			// Channel is empty
			goto done
		}
	}

done:
	// Put valid connections back
	for _, client := range validConnections {
		select {
		case pool.connections <- client:
			// Successfully returned to pool
		default:
			log.Printf("[NNTP-POOL] CLEANUP ERROR: Pool is full while returning connection for %s:%d", pool.Backend.Host, pool.Backend.Port)
			// Pool is full, close the connection
			pool.closeConn(client, true)
		}
	}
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
	cacheFile := filepath.Join(cacheDir, fmt.Sprintf("%s.list", pool.Backend.cacheHost()))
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
	file, err := os.Create(filename)
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}
	defer file.Close()
	writer := bufio.NewWriter(file)
	for _, group := range groups {
		line := fmt.Sprintf("%s\n", group.Name)
		_, err := writer.WriteString(line)
		if err != nil {
			return fmt.Errorf("failed to write to file: %w", err)
		}
	}
	if err := writer.Flush(); err != nil {
		return fmt.Errorf("failed to flush writer: %w", err)
	}
	return nil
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
		err := os.Remove(filename)
		if err != nil {
			return nil, fmt.Errorf("failed to remove stale cache file: %w", err)
		}
		log.Printf("[NNTP-POOL] Cache file %s is stale (age: %v), refreshing...", filename, time.Since(info.ModTime()))
		return nil, nil
	}
	scanner := bufio.NewScanner(file)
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
