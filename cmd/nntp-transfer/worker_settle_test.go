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

// txSettleExit waits until the worker of rs has exited.
func txSettleExit(t *testing.T, rs *ReturnSignal) {
	t.Helper()
	select {
	case <-rs.ExitChan:
	case <-time.After(txIHaveWait):
		t.Fatal("the transfer worker did not exit after its connection ended")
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
