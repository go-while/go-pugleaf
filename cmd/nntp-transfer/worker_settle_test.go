package main

// Review r1 findings 1-4 of the lost-connection change: a transfer connection that ends
// with work on it settles every job (no job reported transferred without its reply, no
// worker stuck, every OffsetQueue slot given back once) and a batch is requeued at most
// once. Kit peers, databases below t.TempDir(); txIHaveWait is a hang guard only, no
// assertion depends on wall-clock time.

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/processor"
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

// txSettleRequeued counts the requeued copies waiting for group.
func txSettleRequeued(group string) int {
	jobRequeueMutex.RLock()
	defer jobRequeueMutex.RUnlock()
	n := 0
	for key, jobs := range jobRequeue {
		if key != nil && *key == group {
			n += len(jobs)
		}
	}
	return n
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

// txSettleCounts returns the CHECKs sent and the articles wanted so far.
func txSettleCounts(p *nntp.NewsgroupTransferProgress) (sent, wanted uint64) {
	p.Mux.RLock()
	defer p.Mux.RUnlock()
	return p.CheckSentCount, p.Wanted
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

// TestWorkerExitGivesBackUnsentSlots (findings 2 and 3): the CHECK sender waits for the
// connection (held here as a long TAKETHIS send holds it), so the other jobs stay in
// rs.jobs with the OffsetQueue slots the producer reserved for them; with queue-full the
// last job waits for room in rs.jobs. The connection ends: the worker exits, and
// requeueing its jobs as BootConnWorkers does gives every slot back, so the producer's
// Wait returns and it can send the copies.
func TestWorkerExitGivesBackUnsentSlots(t *testing.T) {
	for _, tc := range []struct {
		name string
		jobs int
	}{
		{"unsent", 3},
		{"queue-full", MaxQueuedJobs + 2},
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

// TestCHTTWorkerHandoffEndsOnLostConnection (finding 3): the peer wants every article, the
// TAKETHIS worker took the first job and waits for the connection (held here as a long
// TAKETHIS send holds it), the second job fills its queue and the CHECK reader waits to
// hand over the third. The connection ends: the reader stops waiting, the worker exits and
// the jobs it could not send are answered with errConnLost instead of hanging their
// newsgroup.
func TestCHTTWorkerHandoffEndsOnLostConnection(t *testing.T) {
	txIHaveMode(t, "never")
	txIHaveQueues(t, 1)
	QueuesMutex.Lock()
	TakeThisQueues[0] = make(chan *nntp.CHTTJob, 1)
	QueuesMutex.Unlock()
	db := txIHaveOpenDB(t)
	group := "tx.chtt.handoff"
	t.Cleanup(func() { txSettleForget(group) })
	ids := txIHaveSeed(t, db, group, 3)
	release := make(chan struct{})
	var held atomic.Bool
	s := txIHavePeer(t, &fakeserver.PeerOptions{
		BeforeReply: func(c *fakeserver.Conn, cmd, line, status string) {
			if cmd == "CHECK" && held.CompareAndSwap(false, true) {
				c.Wait(release) // no CHECK reply before all three CHECKs were sent
			}
		},
	})
	conn := txSettleConn(t, txIHavePool(t, s), s)
	rs := txSettleRS()
	go CHTTWorker(db, 0, conn, rs)
	progress, offsetQ := txIHaveProgress(&group)
	ttMode := &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true}
	jobs := make([]*nntp.CHTTJob, len(ids))
	for i := range ids {
		jobs[i] = txIHaveJob(&group, ids[i:i+1], progress, offsetQ)
		jobs[i].JobID = uint64(i + 1)
		jobs[i].TTMode = ttMode
		txSettleQueue(t, jobs[i])
	}
	txWaitFor(t, "three CHECKs are sent", func() bool { sent, _ := txSettleCounts(progress); return sent == 3 })
	rs.ConnMux.Lock()
	close(release)
	txWaitFor(t, "three articles are wanted", func() bool { _, wanted := txSettleCounts(progress); return wanted == 3 })
	conn.ForceCloseConn()
	txWaitFor(t, "the connection is closed", func() bool { return !conn.IsConnected() })
	rs.ConnMux.Unlock() // the TAKETHIS send fails: that worker exits and signals the end
	txSettleExit(t, rs)

	for _, job := range jobs[1:] {
		select {
		case resp := <-job.ResponseChan:
			if resp == nil || !errors.Is(resp.Err, errConnLost) {
				t.Fatalf("job #%d answered with %+v, want errConnLost", job.JobID, resp)
			}
		default:
			t.Fatalf("job #%d was not answered", job.JobID)
		}
	}
	// the answered jobs are out of the slot's TAKETHIS queue, which the next worker on the
	// slot reads (review r2 finding 3)
	QueuesMutex.RLock()
	left := len(TakeThisQueues[0])
	QueuesMutex.RUnlock()
	if left != 0 {
		t.Fatalf("%d answered jobs are still queued for the slot's TAKETHIS worker", left)
	}
}

// TestRequeuedBatchIsRequeuedOnce (finding 4): an IHAVE peer that closes the connection on
// every IHAVE. The batch's job is requeued and sent again; when that second send loses its
// connection too, the batch is not requeued again (the requeue loop of transferNewsgroup
// went on as long as the peer failed): it is answered with an error, so its newsgroup fails
// and the next run offers it again.
func TestRequeuedBatchIsRequeuedOnce(t *testing.T) {
	txIHaveMode(t, "always")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "tx.ihave.requeue.once"
	t.Cleanup(func() { txSettleForget(group) })
	ids := txIHaveSeed(t, db, group, 1)
	s := txIHavePeer(t, &fakeserver.PeerOptions{
		BeforeReply: func(c *fakeserver.Conn, cmd, line, status string) {
			if cmd == "IHAVE" {
				_ = c.Raw().Close()
			}
		},
	})
	pool := txIHavePool(t, s)
	ttMode := &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true}
	progress, offsetQ := txIHaveProgress(&group)
	job := txIHaveJob(&group, ids, progress, offsetQ)
	job.TTMode = ttMode

	rs := txIHaveStartWorker(t, db, txSettleConn(t, pool, s), nil)
	txSettleQueue(t, job)
	txSettleRequeue(t, rs)
	if n := txSettleRequeued(group); n != 1 {
		t.Fatalf("after the first lost connection %d copies wait, want 1", n)
	}

	rs = txIHaveStartWorker(t, db, txSettleConn(t, pool, s), nil)
	setups := make(chan *nntp.TTSetup, 2)
	if n, err := processRequeuedJobs(group, ttMode, setups, nil); n != 1 || err != nil {
		t.Fatalf("processRequeuedJobs = %d, %v; want the copy sent", n, err)
	}
	txSettleRequeue(t, rs)
	if n := txSettleRequeued(group); n != 0 {
		t.Fatalf("the batch was requeued again after its second send failed (%d copies wait)", n)
	}
	setup := <-setups
	select {
	case resp := <-setup.ResponseChan:
		if resp == nil || resp.Err == nil {
			t.Fatalf("second send answered with %+v, want an error", resp)
		}
	default:
		t.Fatal("the second send was not answered")
	}
}

// TestTakeThisReplyQueueFullEndsOnLostConnection (review r2 finding 1): the reply reader of
// the TAKETHIS worker is gone and its queue is full (a peer that reads the articles and
// withholds the replies) when the connection ends. Queueing the next reply request returns
// an error instead of blocking for good with the connection locked, which kept the worker
// from exiting.
func TestTakeThisReplyQueueFullEndsOnLostConnection(t *testing.T) {
	txIHaveMode(t, "never")
	db := txIHaveOpenDB(t)
	group := "tx.tt.replyqueue"
	ids := txIHaveSeed(t, db, group, 1)
	articles, err := db.GetArticlesByIDs(&group, ids)
	if err != nil || len(articles) != 1 {
		t.Fatalf("GetArticlesByIDs = %d articles, %v", len(articles), err)
	}
	s := txIHavePeer(t, &fakeserver.PeerOptions{})
	conn := txSettleConn(t, txIHavePool(t, s), s)
	errChan := make(chan struct{}, 9)
	demuxer := nntp.NewResponseDemuxer(conn, errChan) // not started: no reply is read
	replies := make(chan *nntp.ReadRequest, 1)
	replies <- &nntp.ReadRequest{} // full: the reader waits for an older reply
	t.Cleanup(func() {
		for len(replies) > 0 {
			<-replies // a send still blocked completes and unlocks the connection
		}
	})
	common.SignalErrChan(errChan) // the connection ended
	progress, offsetQ := txIHaveProgress(&group)
	job := txIHaveJob(&group, ids, progress, offsetQ)
	done := make(chan error, 1)
	go func() {
		conn.Lock() // as sendArticlesBatchViaTakeThis holds it
		_, _, err, _ := conn.SendTakeThisArticleStreaming(articles[0], &processor.LocalNNTPHostname, group, demuxer, replies, job, 0, 1)
		conn.Unlock()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the reply request was queued although the connection had ended")
		}
	case <-time.After(txIHaveWait):
		t.Fatal("SendTakeThisArticleStreaming still blocks on the full reply queue after the connection ended")
	}
}

// TestCHTTWorkerTakeThis400FailsJob (review r2 finding 4): the peer answers the job's only
// TAKETHIS with 400. The article was not taken: the job is answered with an error, so its
// newsgroup fails and the run exits 1 (it was answered as done, and the run exited 0).
func TestCHTTWorkerTakeThis400FailsJob(t *testing.T) {
	txIHaveMode(t, "never")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "tx.chtt.tt400"
	t.Cleanup(func() { txSettleForget(group) })
	ids := txIHaveSeed(t, db, group, 1)
	s := txIHavePeer(t, &fakeserver.PeerOptions{
		BeforeReply: func(c *fakeserver.Conn, cmd, line, status string) {
			if cmd == "TAKETHIS" {
				// this reply comes first; the peer's own one is never read
				_, _ = c.Raw().Write([]byte("400 Service temporarily unavailable\r\n"))
			}
		},
	})
	rs := txSettleRS()
	go CHTTWorker(db, 0, txSettleConn(t, txIHavePool(t, s), s), rs)
	progress, offsetQ := txIHaveProgress(&group)
	job := txIHaveJob(&group, ids, progress, offsetQ)
	job.TTMode = &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true}

	resp := txIHaveSendJob(t, job)
	if resp == nil || resp.Err == nil {
		t.Fatalf("job answered with %+v, want an error", resp)
	}
	txSettleExit(t, rs)
}

// TestCHTTWorkerTakeThisUnknownReplyFailsJob (issues.md 14): the peer answers the job's only
// TAKETHIS with a code TAKETHIS does not define. The article was not taken: the job is
// answered with an error, like a 400 (it was answered as done).
func TestCHTTWorkerTakeThisUnknownReplyFailsJob(t *testing.T) {
	txIHaveMode(t, "never")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "tx.chtt.ttunknown"
	t.Cleanup(func() { txSettleForget(group) })
	ids := txIHaveSeed(t, db, group, 2)
	s := fakeserver.New(t, fakeserver.Options{
		// the first CHECK is answered, the second ends the connection (and the worker)
		Handler:  fakeserver.PeerHandler(&fakeserver.PeerOptions{DropAfterChecks: 1}),
		Deadline: txIHaveWait,
		Faults:   fakeserver.Faults{Override: map[string][]string{"TAKETHIS": {"299 unexpected"}}},
	})
	rs := txSettleRS()
	go CHTTWorker(db, 0, txSettleConn(t, txIHavePool(t, s), s), rs)
	progress, offsetQ := txIHaveProgress(&group)
	job := txIHaveJob(&group, ids[:1], progress, offsetQ)
	job.TTMode = &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true}

	resp := txIHaveSendJob(t, job)
	if resp == nil || resp.Err == nil || errors.Is(resp.Err, errConnLost) {
		t.Fatalf("job answered with %+v, want the unexpected reply as error", resp)
	}

	job2 := txIHaveJob(&group, ids[1:], progress, offsetQ)
	job2.JobID = 2
	job2.TTMode = job.TTMode
	txIHaveSendJob(t, job2)
	txSettleExit(t, rs)
}
