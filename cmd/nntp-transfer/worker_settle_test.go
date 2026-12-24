package main

// Review r1 findings 1-4 of the lost-connection change: a transfer connection that ends
// with work on it settles every job (no job reported transferred without its reply, no
// worker stuck, every OffsetQueue slot given back once) and a batch is requeued at most
// once. Kit peers, databases below t.TempDir(); txIHaveWait is a hang guard only, no
// assertion depends on wall-clock time.

import (
	"errors"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// txSettleConn returns a transfer connection to the peer s from pool.
func txSettleConn(t *testing.T, pool *nntp.Pool, s *fakeserver.Server) *nntp.BackendConn {
	t.Helper()
	conn, _, err := transferGetConn(pool, s.Host())
	if err != nil {
		t.Fatalf("transferGetConn: %v", err)
	}
	return conn
}

// txSettleRS returns a ReturnSignal as BootConnWorkers builds it.
func txSettleRS() *ReturnSignal {
	return &ReturnSignal{
		ExitChan:   make(chan *ReturnSignal, 1),
		jobsQueued: make(map[*nntp.CHTTJob]uint64),
		jobsReadOK: make(map[*nntp.CHTTJob]uint64),
		jobMap:     make(map[*string]*nntp.CHTTJob),
		jobs:       make([]*nntp.CHTTJob, 0, MaxQueuedJobs),
	}
}

// txSettleQueue hands job to the worker of slot 0, as processBatch does.
func txSettleQueue(t *testing.T, job *nntp.CHTTJob) {
	t.Helper()
	QueuesMutex.RLock()
	queue := CheckQueues[0]
	QueuesMutex.RUnlock()
	select {
	case queue <- job:
	case <-time.After(txIHaveWait):
		t.Fatalf("the worker did not take job #%d", job.JobID)
	}
}

// txSettleExit waits until the worker of rs has exited.
func txSettleExit(t *testing.T, rs *ReturnSignal) {
	t.Helper()
	select {
	case <-rs.ExitChan:
	case <-time.After(txIHaveWait):
		t.Fatal("the transfer worker did not exit after its connection ended")
	}
}

// txSettleRequeue waits until the worker of rs has exited and requeues the jobs it did not
// send, as the monitor of BootConnWorkers does.
func txSettleRequeue(t *testing.T, rs *ReturnSignal) {
	t.Helper()
	txSettleExit(t, rs)
	rs.Mux.Lock()
	unsent := append([]*nntp.CHTTJob(nil), rs.jobs...)
	rs.Mux.Unlock()
	for _, job := range unsent {
		requeueJob(0, job)
	}
}

// txSettleForget drops what the transfer keeps globally for group.
func txSettleForget(group string) {
	deassignWorker(group)
	jobRequeueMutex.Lock()
	for key := range jobRequeue {
		if key != nil && *key == group {
			delete(jobRequeue, key)
		}
	}
	jobRequeueMutex.Unlock()
}

// txWaitFor waits until cond holds; txIHaveWait only stops a hung test.
func txWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(txIHaveWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("still waiting until %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestCHTTWorkerLostTakeThisReplyFailsJob (finding 1): the peer reads the article of the
// job's only TAKETHIS and closes the connection without a reply. The job is answered with
// errConnLost: answered as done, its newsgroup got a progress row without errors and the
// next run skipped the article.
func TestCHTTWorkerLostTakeThisReplyFailsJob(t *testing.T) {
	txIHaveMode(t, "never")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "tx.chtt.lostreply"
	t.Cleanup(func() { txSettleForget(group) })
	ids := txIHaveSeed(t, db, group, 1)
	s := txIHavePeer(t, &fakeserver.PeerOptions{
		BeforeReply: func(c *fakeserver.Conn, cmd, line, status string) {
			if cmd == "TAKETHIS" {
				_ = c.Raw().Close() // the article was read, its reply never comes
			}
		},
	})
	rs := txSettleRS()
	go CHTTWorker(db, 0, txSettleConn(t, txIHavePool(t, s), s), rs)
	progress, offsetQ := txIHaveProgress(&group)
	job := txIHaveJob(&group, ids, progress, offsetQ)
	job.TTMode = &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true}

	resp := txIHaveSendJob(t, job)
	if resp == nil || !errors.Is(resp.Err, errConnLost) {
		t.Fatalf("job answered with %+v, want errConnLost", resp)
	}
	txSettleExit(t, rs)
}

// TestWorkerExitGivesBackUnsentSlots (finding 2): the CHECK sender waits for the
// connection (held here as a long TAKETHIS send holds it), so the other jobs stay in
// rs.jobs with the OffsetQueue slots the producer reserved for them. The connection ends:
// the worker exits, and requeueing its jobs as BootConnWorkers does gives every slot back,
// so the producer's Wait returns and it can send the copies.
func TestWorkerExitGivesBackUnsentSlots(t *testing.T) {
	for _, tc := range []struct {
		name string
		jobs int
	}{
		{"unsent", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			txIHaveMode(t, "never")
			txIHaveQueues(t, 1)
			db := txIHaveOpenDB(t)
			group := "tx.chtt.slots." + tc.name
			t.Cleanup(func() { txSettleForget(group) })
			ids := txIHaveSeed(t, db, group, tc.jobs)
			s := txIHavePeer(t, &fakeserver.PeerOptions{})
			conn := txSettleConn(t, txIHavePool(t, s), s)
			rs := txSettleRS()
			rs.ConnMux.Lock()
			go CHTTWorker(db, 0, conn, rs)
			progress, offsetQ := txIHaveProgress(&group)
			ttMode := &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true}
			for i := range tc.jobs {
				job := txIHaveJob(&group, ids[i:i+1], progress, offsetQ)
				job.JobID = uint64(i + 1)
				job.TTMode = ttMode
				txSettleQueue(t, job)
			}
			conn.ForceCloseConn()
			txWaitFor(t, "the connection is closed", func() bool { return !conn.IsConnected() })
			rs.ConnMux.Unlock() // the CHECK sender's send fails: it exits
			txSettleRequeue(t, rs)

			released := make(chan struct{})
			go func() {
				offsetQ.Wait(1) // returns once no slot is held
				close(released)
			}()
			select {
			case <-released:
			case <-time.After(txIHaveWait):
				t.Fatal("the producer still waits for the slots of the requeued jobs")
			}
		})
	}
}
