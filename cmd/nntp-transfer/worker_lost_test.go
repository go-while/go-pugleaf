package main

// A transfer connection that ends with work on it: the requeue of the jobs it did not send
// keeps the newsgroup's shared TakeThisMode (processBatch dereferences its Newsgroup), and
// the jobs whose replies were still due are answered instead of leaving their newsgroup
// waiting until shutdown. Databases live below t.TempDir(); txIHaveWait is a hang guard only.

import (
	"errors"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestRequeueJobKeepsGroupMode: requeueJob answers the unsent job with an error and leaves
// the newsgroup's TakeThisMode as it was, so processRequeuedJobs finds the copy and sends it.
func TestRequeueJobKeepsGroupMode(t *testing.T) {
	txIHaveQueues(t, 1)
	group := "tx.requeue.mode"
	t.Cleanup(func() {
		deassignWorker(group)
		jobRequeueMutex.Lock()
		for key := range jobRequeue {
			if key != nil && *key == group {
				delete(jobRequeue, key)
			}
		}
		jobRequeueMutex.Unlock()
	})
	ttMode := &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true}
	id := "<tx-requeue.1@tx-requeue.invalid>"
	job := &nntp.CHTTJob{
		JobID:        7,
		Newsgroup:    ttMode.Newsgroup,
		TTMode:       ttMode,
		MessageIDs:   []*string{&id},
		ResponseChan: nntp.GetTTResponseChan(),
	}

	requeueJob(0, job)

	if ttMode.Newsgroup != &group {
		t.Fatalf("the newsgroup's TakeThisMode lost its newsgroup: %v", ttMode.Newsgroup)
	}
	select {
	case resp := <-job.ResponseChan:
		if resp == nil || resp.Err == nil {
			t.Fatalf("requeued job answered with %+v, want an error", resp)
		}
	default:
		t.Fatal("the requeued job was not answered")
	}

	QueuesMutex.RLock()
	queue := CheckQueues[0]
	QueuesMutex.RUnlock()
	sent := make(chan *nntp.CHTTJob, 1)
	go func() {
		select {
		case j := <-queue:
			sent <- j
		case <-time.After(txIHaveWait):
		}
	}()
	setups := make(chan *nntp.TTSetup, 2)
	n, err := processRequeuedJobs(group, ttMode, setups, nil)
	if err != nil || n != 1 {
		t.Fatalf("processRequeuedJobs = %d, %v; want the requeued job sent again", n, err)
	}
	select {
	case j := <-sent:
		if len(j.MessageIDs) != 1 || *j.MessageIDs[0] != id {
			t.Fatalf("resent job carries %v, want %s", j.MessageIDs, id)
		}
	case <-time.After(txIHaveWait):
		t.Fatal("the requeued job did not reach the worker queue")
	}
}

// TestCHTTWorkerAnswersJobOnLostConnection: the peer answers the first CHECK of a job and
// then closes the connection. The job's other CHECK replies never come: the worker answers
// it with an error when it exits, so transferNewsgroup's collector does not wait until
// shutdown.
func TestCHTTWorkerAnswersJobOnLostConnection(t *testing.T) {
	txIHaveMode(t, "never")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "tx.chtt.lost"
	ids := txIHaveSeed(t, db, group, 3)
	s := txIHavePeer(t, &fakeserver.PeerOptions{DropAfterChecks: 1})
	pool := txIHavePool(t, s)
	conn, _, err := transferGetConn(pool, s.Host())
	if err != nil {
		t.Fatalf("transferGetConn: %v", err)
	}
	rs := &ReturnSignal{
		ExitChan:   make(chan *ReturnSignal, 1),
		jobsQueued: make(map[*nntp.CHTTJob]uint64),
		jobsReadOK: make(map[*nntp.CHTTJob]uint64),
		jobMap:     make(map[*string]*nntp.CHTTJob),
		jobs:       make([]*nntp.CHTTJob, 0, MaxQueuedJobs),
	}
	go CHTTWorker(db, 0, conn, rs)
	progress, offsetQ := txIHaveProgress(&group)
	job := txIHaveJob(&group, ids, progress, offsetQ)
	job.TTMode = &nntp.TakeThisMode{Newsgroup: &group, CheckMode: true}

	resp := txIHaveSendJob(t, job)
	if resp == nil || !errors.Is(resp.Err, errConnLost) {
		t.Fatalf("job answered with %+v, want errConnLost", resp)
	}
	select {
	case <-rs.ExitChan:
	case <-time.After(txIHaveWait):
		t.Fatal("CHTTWorker did not exit after the peer closed the connection")
	}
}
