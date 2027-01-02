package main

import (
	"testing"

	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/redis/go-redis/v9"
)

func TestCheckBatchOffersIDsWhenRedisFails(t *testing.T) {
	queue := make(chan *nntp.CHTTJob, 1)
	before, beforeLengths := CheckQueues, WorkerQueueLength
	WorkerQueueLength = []int{0}
	CheckQueues = []chan *nntp.CHTTJob{queue}
	group, id := "test.redis.failure", "<verify@fixture.invalid>"
	t.Cleanup(func() { deassignWorker(group); CheckQueues, WorkerQueueLength = before, beforeLengths })

	cache := redis.NewClient(&redis.Options{})
	if err := cache.Close(); err != nil {
		t.Fatal(err)
	}
	offset := &nntp.OffsetQueue{Newsgroup: &group}
	offset.Add(1)
	mode := &nntp.TakeThisMode{Newsgroup: &group}
	if _, err := processBatch(mode, []*string{&id}, cache, 0, offset, &nntp.NewsgroupTransferProgress{}, false); err != nil {
		t.Fatal(err)
	}
	select {
	case job := <-queue:
		if len(job.MessageIDs) != 1 || *job.MessageIDs[0] != id {
			t.Fatalf("CHECK job has IDs %v", job.MessageIDs)
		}
	default:
		t.Fatal("CHECK job never reached a worker")
	}
}
