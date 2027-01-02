package main

// Tests of the streaming worker (CHTTWorker): a job sent without CHECK leaves the worker's
// maps, the CHECK sender's wait for a full TAKETHIS queue, and an unknown CHECK reply. Kit
// peers, databases below t.TempDir(); txIHaveWait is a hang guard only, no assertion depends
// on wall-clock time.

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// rr3Worker starts CHTTWorker on slot 0 with a connection to the peer s, as BootConnWorkers
// does. The reply queues are sized as main() sizes them for -batch-check 100: a worker that
// ends idle keeps them until the test binary ends, and the package default is about 40 MB.
func rr3Worker(t *testing.T, db *database.Database, s *fakeserver.Server) (*ReturnSignal, *nntp.BackendConn) {
	t.Helper()
	old := nntp.DemuxerQueueDepth
	nntp.DemuxerQueueDepth = nntp.StreamQueueDepth(100, MaxQueuedJobs)
	t.Cleanup(func() { nntp.DemuxerQueueDepth = old })
	conn := txSettleConn(t, txIHavePool(t, s), s)
	t.Cleanup(func() {
		conn.ForceCloseConn()
		txWaitFor(t, "the connection is closed", func() bool { return !conn.IsConnected() })
	})
	rs := txSettleRS()
	go CHTTWorker(db, 0, conn, rs)
	return rs, conn
}

// TestRRJobWithoutCheckLeavesWorkerMaps: a job the CHECK sender sends in TAKETHIS mode (the
// peer took 100 of the last 100 articles, so CHECK is skipped) gets no CHECK reply, and only
// that reply took its message-ids out of the worker's maps. They stayed there until the
// connection ended, about 100 bytes per article of a long transfer.
func TestRRJobWithoutCheckLeavesWorkerMaps(t *testing.T) {
	txIHaveMode(t, "never")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "rr.transfer.nocheck"
	t.Cleanup(func() { txSettleForget(group) })
	ids := txIHaveSeed(t, db, group, 2)
	s := txIHavePeer(t, &fakeserver.PeerOptions{})
	rs, _ := rr3Worker(t, db, s)
	progress, offsetQ := txIHaveProgress(&group)
	job := txIHaveJob(&group, ids, progress, offsetQ)
	job.TTMode = &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true, TmpSuccessCount: 100, TmpTTotalsCount: 100}

	if resp := txIHaveSendJob(t, job); resp == nil || resp.Err != nil {
		t.Fatalf("job answered with %+v, want no error", resp)
	}
	if n := s.Count("CHECK"); n != 0 {
		t.Fatalf("the peer saw %d CHECK commands, want a job sent without CHECK", n)
	}
	rs.Mux.Lock()
	leftIDs, leftJobs := len(rs.jobMap), len(rs.jobsQueued)
	rs.Mux.Unlock()
	if leftIDs != 0 || leftJobs != 0 {
		t.Fatalf("after the answered job the worker still holds %d message-ids and %d jobs, want none", leftIDs, leftJobs)
	}
}

// TestRRCheckSenderWaitsForFullTakeThisQueue: the CHECK sender holds the fourth job while the
// TAKETHIS queue is full (the TAKETHIS worker waits for the connection, as during a long
// send to a slow peer). The sender waits for the queue's release signal or its timer, where
// it ran in a busy loop: the job still goes out once the queue has room, and the wait still
// ends when the connection does.
func TestRRCheckSenderWaitsForFullTakeThisQueue(t *testing.T) {
	for _, tc := range []struct {
		name string
		room bool // the queue gets room again; else the connection ends
	}{{"room", true}, {"connection-ends", false}} {
		t.Run(tc.name, func(t *testing.T) {
			txIHaveMode(t, "never")
			txIHaveQueues(t, 1)
			QueuesMutex.Lock()
			TakeThisQueues[0] = make(chan *nntp.CHTTJob, 1)
			QueuesMutex.Unlock()
			db := txIHaveOpenDB(t)
			group := "rr.transfer.fullqueue." + tc.name
			t.Cleanup(func() { txSettleForget(group) })
			ids := txIHaveSeed(t, db, group, 4)
			release := make(chan struct{})
			var held atomic.Bool
			s := txIHavePeer(t, &fakeserver.PeerOptions{
				BeforeReply: func(c *fakeserver.Conn, cmd, line, status string) {
					if cmd == "CHECK" && held.CompareAndSwap(false, true) {
						c.Wait(release) // no CHECK reply before three CHECKs were sent
					}
				},
			})
			logs := txIHaveCaptureLog(t)
			rs, conn := rr3Worker(t, db, s)
			progress, offsetQ := txIHaveProgress(&group)
			ttMode := &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true}
			jobs := make([]*nntp.CHTTJob, len(ids))
			for i := range ids {
				jobs[i] = txIHaveJob(&group, ids[i:i+1], progress, offsetQ)
				jobs[i].JobID = uint64(i + 1)
				jobs[i].TTMode = ttMode
			}
			for _, job := range jobs[:3] {
				txSettleQueue(t, job)
			}
			txWaitFor(t, "three CHECKs are sent", func() bool { sent, _ := txSettleCounts(progress); return sent == 3 })
			rs.ConnMux.Lock()
			close(release)
			// the first job is with the TAKETHIS worker, the second fills its queue of one
			txWaitFor(t, "three articles are wanted", func() bool { _, wanted := txSettleCounts(progress); return wanted == 3 })
			txSettleQueue(t, jobs[3])
			txWaitFor(t, "the CHECK sender waits for the full queue", func() bool {
				return strings.Contains(logs.String(), "takeThisChan full")
			})

			if !tc.room {
				conn.ForceCloseConn()
				txWaitFor(t, "the connection is closed", func() bool { return !conn.IsConnected() })
				rs.ConnMux.Unlock() // the TAKETHIS send fails: that worker exits and signals the end
				txSettleExit(t, rs)
				return
			}
			rs.ConnMux.Unlock() // the TAKETHIS worker sends and takes the queued jobs
			for _, job := range jobs {
				select {
				case resp := <-job.ResponseChan:
					if resp == nil || resp.Err != nil {
						t.Fatalf("job #%d answered with %+v, want no error", job.JobID, resp)
					}
				case <-time.After(txIHaveWait):
					t.Fatalf("job #%d was not answered after the queue had room again", job.JobID)
				}
			}
		})
	}
}

// TestRRUnknownCheckReplyFailsJob: the peer answers the job's only CHECK with a code CHECK
// does not define (436 is an IHAVE code). The article was not offered: the job is answered
// with an error and a TX error is counted, as for an unknown TAKETHIS reply (it was answered
// as done, so the newsgroup counted as done and the next run skipped it).
func TestRRUnknownCheckReplyFailsJob(t *testing.T) {
	txIHaveMode(t, "never")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "rr.transfer.checkcode"
	t.Cleanup(func() { txSettleForget(group) })
	ids := txIHaveSeed(t, db, group, 1)
	s := fakeserver.New(t, fakeserver.Options{
		Handler:  fakeserver.PeerHandler(&fakeserver.PeerOptions{}),
		Deadline: txIHaveWait,
		Faults:   fakeserver.Faults{Override: map[string][]string{"CHECK": {"436 " + *ids[0] + " try again later"}}},
	})
	rr3Worker(t, db, s)
	progress, offsetQ := txIHaveProgress(&group)
	job := txIHaveJob(&group, ids, progress, offsetQ)
	job.TTMode = &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true}

	resp := txIHaveSendJob(t, job)
	if resp == nil || resp.Err == nil {
		t.Fatalf("job answered with %+v, want the unknown CHECK reply as error", resp)
	}
	progress.Mux.RLock()
	txErrors := progress.TxErrors
	progress.Mux.RUnlock()
	if txErrors != 1 {
		t.Fatalf("TX errors = %d, want 1", txErrors)
	}
}
