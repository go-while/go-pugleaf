package nntp

import (
	"log"
	"sync"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
)

// ResponseDemuxer reads all responses from a connection in ONE goroutine
// and dispatches them to the appropriate handler channel (CHECK or TAKETHIS)
// This eliminates race conditions in concurrent ReadCodeLine calls
type ResponseDemuxer struct {
	conn      *BackendConn
	cmdIDChan chan *CmdIDinfo
	//signalChan chan struct{}
	//cmdIDQMux         sync.RWMutex
	// LastID is the textproto id of the last response read. NewResponseDemuxer
	// sets it to the id reserved by syncPipeline, so the first command
	// registered afterwards is LastID+1 whatever ran on the connection before.
	// Precondition: the connection never had a failed command (see NewResponseDemuxer).
	LastID            uint
	checkResponseChan chan *ResponseData
	ttResponseChan    chan *ResponseData
	errChan           chan struct{}
	feedDone          chan struct{}
	started           bool
	startedMux        sync.Mutex
	lastRequest       time.Time
	lastRequestMux    sync.RWMutex
}

// NewResponseDemuxer creates a new response demultiplexer and synchronizes it
// with the connection's textproto pipeline (syncPipeline), so the first
// command sent after it is read in order even after AUTHINFO and MODE STREAM.
//
// Precondition: conn must never have had a failed command. textproto consumes
// an id even when the write fails, and a command whose response was never
// read leaves the response sequencer behind, so syncPipeline would block
// forever. Every client error path therefore force-closes its connection; pass
// a fresh connection from Pool.Get(MODE_STREAM_MV), never one that saw an error.
// The caller must not hold conn's lock.
func NewResponseDemuxer(conn *BackendConn, errChan chan struct{}) *ResponseDemuxer {
	return NewResponseDemuxerSize(conn, errChan, DemuxerQueueDepth)
}

// NewResponseDemuxerSize is NewResponseDemuxer with the size of its three channels given, for
// a caller whose in-flight bound is far below DemuxerQueueDepth: the transit feed
// (internal/feed) runs one demuxer per peer connection and bounds the commands in flight by
// one batch, where the depth of a bulk group transfer would cost megabytes per connection.
// depth <= 0 uses DemuxerQueueDepth. Everything else (the pipeline synchronisation and the
// precondition on the connection) is NewResponseDemuxer's.
func NewResponseDemuxerSize(conn *BackendConn, errChan chan struct{}, depth int) *ResponseDemuxer {
	return newResponseDemuxer(conn, errChan, depth, false)
}

// NewFeedResponseDemuxer keeps all responses in wire order. A feed either
// processes one phase at a time or matches mixed responses by Message-ID.
// depth must cover all outstanding commands across both phases.
func NewFeedResponseDemuxer(conn *BackendConn, errChan chan struct{}, depth int) *ResponseDemuxer {
	return newResponseDemuxer(conn, errChan, depth, true)
}

// WaitFeedReader waits for a started feed reader after closing its socket.
func (d *ResponseDemuxer) WaitFeedReader() {
	<-d.feedDone
}

func newResponseDemuxer(conn *BackendConn, errChan chan struct{}, depth int, ordered bool) *ResponseDemuxer {
	if depth <= 0 {
		depth = DemuxerQueueDepth
	}
	d := &ResponseDemuxer{
		conn:              conn,
		cmdIDChan:         make(chan *CmdIDinfo, depth),    // Buffer for command IDs
		checkResponseChan: make(chan *ResponseData, depth), // Buffer for CHECK responses
		//signalChan:        make(chan struct{}, 64*1024),
		errChan: errChan,
		started: false,
	}
	if ordered {
		d.feedDone = make(chan struct{})
		d.ttResponseChan = d.checkResponseChan
	} else {
		d.ttResponseChan = make(chan *ResponseData, depth)
	}
	if conn != nil && conn.TextConn != nil {
		d.syncPipeline()
	}
	return d
}

// syncPipeline reserves the connection's next textproto id as a no-op
// request/response pair and records it in LastID. All earlier commands on the
// connection were synchronous and ended their responses, so none of the
// sequencer calls blocks (see the precondition on NewResponseDemuxer); the next
// Cmd gets LastID+1.
func (d *ResponseDemuxer) syncPipeline() {
	d.conn.Lock()
	defer d.conn.Unlock()
	tc := d.conn.TextConn
	id := tc.Next()
	tc.StartRequest(id)
	tc.EndRequest(id)
	tc.StartResponse(id)
	tc.EndResponse(id)
	d.LastID = id
}

// RegisterCommand registers a command ID with its type (CHECK or TAKETHIS)
func (d *ResponseDemuxer) RegisterCommand(cmdID uint, cmdType ResponseType) {
	d.lastRequestMux.Lock()
	d.lastRequest = time.Now()
	d.lastRequestMux.Unlock()
	select {
	case d.cmdIDChan <- &CmdIDinfo{CmdID: cmdID, RespType: cmdType}:
		// Registered successfully
	case <-d.errChan:
		log.Printf("ResponseDemuxer: got errChan while registering command, exiting")
		common.SignalErrChan(d.errChan)
		return
	}
	/*
		select {
		case d.signalChan <- struct{}{}:
			// sent signal
		case <-d.errChan:
			log.Printf("ResponseDemuxer: got errChan while signaling command, exiting")
			common.SignalErrChan(d.errChan)
			return
			/,* disabled
			default:
				// no-op
			*,/
		}
	*/
}

// PopCommand removes a command ID from the queue
func (d *ResponseDemuxer) PopCommand() *CmdIDinfo {

	//if len(d.cmdIDChan) == 0 {
	//	return nil
	//}

	select {
	case cmdIDInfo := <-d.cmdIDChan:
		return cmdIDInfo
	case <-d.errChan:
		log.Printf("ResponseDemuxer: got errChan while popping command, exiting")
		common.SignalErrChan(d.errChan)
		return nil
		//default:
		//	// no-op
	}

	//return nil
}

// GetCheckResponseChan returns the channel for CHECK responses
func (d *ResponseDemuxer) GetCheckResponseChan() chan *ResponseData {
	return d.checkResponseChan
}

// GetTakeThisResponseChan returns the channel for TAKETHIS responses
func (d *ResponseDemuxer) GetTakeThisResponseChan() chan *ResponseData {
	return d.ttResponseChan
}

// Start launches the central response reader goroutine (call once)
func (d *ResponseDemuxer) Start() {
	d.startedMux.Lock()
	defer d.startedMux.Unlock()

	if d.started {
		return // Already started
	}
	d.started = true

	go d.readAndDispatch()

	/* disabled
	go func() {
		// keep alive
		for {
			<-time.After(time.Millisecond * 16)
			select {
			case d.signalChan <- struct{}{}:
			default:
			}
		}
	}()
	*/
}

// readAndDispatch is the SINGLE goroutine that reads ALL responses from the shared connection
func (d *ResponseDemuxer) readAndDispatch() {
	/* disabled
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ResponseDemuxer: panic in readAndDispatch: %v", r)
		}
		common.SignalErrChan(d.errChan)
	}()
	*/
	if d.feedDone != nil {
		defer close(d.feedDone)
	}
	outoforderBacklog := make(map[uint]*CmdIDinfo, 1024)
loop:
	for {
		select {
		case <-d.errChan:
			log.Printf("ResponseDemuxer: got errChan signal, exiting")
			common.SignalErrChan(d.errChan)
			// exit
			return
		default:
			// pass
		}

		if !d.conn.IsConnected() {
			common.SignalErrChan(d.errChan)
			log.Printf("ResponseDemuxer: connection lost, exiting")
			return
		}

		var cmdInfo *CmdIDinfo
		if len(outoforderBacklog) > 0 {
			if cmdInfoBacklog, exists := outoforderBacklog[d.LastID+1]; exists {
				log.Printf("ResponseDemuxer: processing out-of-order backlog cmdID=%d d.LastID=%d", cmdInfoBacklog.CmdID, d.LastID)
				cmdInfo = cmdInfoBacklog
				outoforderBacklog[d.LastID+1] = nil
				delete(outoforderBacklog, d.LastID+1)
			} else {
				log.Printf("ResponseDemuxer: no backlog with cmdID=%d found. try PopCommand", d.LastID+1)
				cmdInfo = d.PopCommand()
			}
		} else {
			cmdInfo = d.PopCommand()
		}
		if cmdInfo == nil {
			/* disabled
			if len(outoforderBacklog) > 0 {
				log.Printf("ResponseDemuxer: got no cmdInfo but have outoforderBacklog: %d [%v]", len(outoforderBacklog), outoforderBacklog)
				if _, exists := outoforderBacklog[d.LastID+1]; exists {
					log.Printf("ResponseDemuxer: pre-processing out-of-order backlog cmdID=%d d.LastID=%d", d.LastID+1, d.LastID)
					continue loop
				}
			}
			*/
			//log.Printf("ResponseDemuxer: nothing to process, waiting on signalChan")
			//<-d.signalChan
			continue loop
		}
		if d.LastID+1 != cmdInfo.CmdID {
			log.Printf("ResponseDemuxer: WARNING - out-of-order cmdID received, expected %d got %d", d.LastID+1, cmdInfo.CmdID)
			outoforderBacklog[cmdInfo.CmdID] = cmdInfo
			continue loop
		} else {
			d.LastID = cmdInfo.CmdID
		}

		//log.Printf("ResponseDemuxer: waiting for response cmdID=%d respType=%d", cmdInfo.CmdID, cmdInfo.RespType)
		start := time.Now()
		d.conn.TextConn.StartResponse(cmdInfo.CmdID)
		code, line, err := d.conn.TextConn.ReadCodeLine(0) // Read any code
		d.conn.TextConn.EndResponse(cmdInfo.CmdID)
		if time.Since(start) > time.Second {
			log.Printf("LongWait ResponseDemuxer: received response cmdID=%d: code=%d line='%s' err='%v' respType=%d (waited %v)", cmdInfo.CmdID, code, line, err, cmdInfo.RespType, time.Since(start))
		}
		if err != nil { // with ReadCodeLine(0) a coded error is a multi-line reply: out of step
			common.SignalErrChan(d.errChan)
			log.Printf("ResponseDemuxer: error reading response for cmdID=%d: %v", cmdInfo.CmdID, err)
			return
		}
		if d.feedDone != nil {
			// Once read, a final reply must survive a concurrent write failure.
			rd := GetResponseData(cmdInfo.CmdID, code, line, nil)
			select {
			case d.checkResponseChan <- rd:
				continue loop
			default: // The feed exceeded its outstanding command bound.
				RecycleResponseData(rd)
				common.SignalErrChan(d.errChan)
				return
			}
		}
		// Dispatch based on registered type
		switch cmdInfo.RespType {
		case TYPE_CHECK:
			select {
			case d.checkResponseChan <- GetResponseData(cmdInfo.CmdID, code, line, err):
				// Dispatched successfully
				//log.Printf("ResponseDemuxer: dispatched CHECK response cmdID=%d d.checkResponseChan=%d", cmdInfo.CmdID, len(d.checkResponseChan))
			case <-d.errChan:
				log.Printf("ResponseDemuxer: got errChan while dispatching CHECK response, exiting")
				common.SignalErrChan(d.errChan)
				return
			}

		case TYPE_TAKETHIS:
			select {
			case d.ttResponseChan <- GetResponseData(cmdInfo.CmdID, code, line, err):
				// Dispatched successfully
				//log.Printf("ResponseDemuxer: dispatched TAKETHIS response cmdID=%d d.ttResponseChan=%d", cmdInfo.CmdID, len(d.ttResponseChan))
			case <-d.errChan:
				common.SignalErrChan(d.errChan)
				log.Printf("ResponseDemuxer: got errChan while dispatching TAKETHIS response, exiting")
				return
			}

		default:
			log.Printf("ResponseDemuxer: WARNING - unknown command type for cmdID=%d, signaling ERROR", cmdInfo.CmdID)
			common.SignalErrChan(d.errChan)
		}
	}
}

// GetStatistics returns current demuxer statistics
func (d *ResponseDemuxer) GetDemuxerStats() (pendingCommands int64, checkResponsesQueued int64, ttResponsesQueued int64, lastRequest time.Time) {

	pendingCommands = int64(len(d.cmdIDChan))
	checkResponsesQueued = int64(len(d.checkResponseChan))
	ttResponsesQueued = int64(len(d.ttResponseChan))

	d.lastRequestMux.RLock()
	lastRequest = d.lastRequest
	d.lastRequestMux.RUnlock()

	return pendingCommands, checkResponsesQueued, ttResponsesQueued, lastRequest
}
