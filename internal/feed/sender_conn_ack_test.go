package feed

import (
	"errors"
	"testing"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// TestStreamReadResultPairsQueuedAnswerAfterDrop (issues.md 11): the peer answered "239 A" and
// then closed the connection before answering B. The demuxer queued the 239 before it signaled
// errChan, so the TAKETHIS answer loop must pair it: A is Done, only B is deferred. Both
// channels are ready on every round; the select must not let the error win over the queued
// answer, so the rounds are repeated.
func TestStreamReadResultPairsQueuedAnswerAfterDrop(t *testing.T) {
	a, b := "<ack1@test.invalid>", "<ack2@test.invalid>"
	for round := 0; round < 64; round++ {
		tr := &streamTransport{errChan: make(chan struct{}, 1), rrTake: make(chan *nntp.ReadRequest, 2), peerName: "fakepeer"}
		respChan := make(chan *nntp.ResponseData, 2)
		tr.rrTake <- nntp.GetReadRequest(1, nil, &a, 0, 2)
		tr.rrTake <- nntp.GetReadRequest(2, nil, &b, 1, 2)
		respChan <- nntp.GetResponseData(1, 239, "239 "+a, nil)
		common.SignalErrChan(tr.errChan) // EOF after the 239

		res := []Result{{MessageID: a, Outcome: OutcomeDefer}, {MessageID: b, Outcome: OutcomeDefer}}
		taken := []int{0, 1}
		for n, i := range taken {
			id, code, _, err := tr.readResult(tr.rrTake, respChan)
			if err != nil {
				if !errors.Is(err, errConnLost) {
					t.Fatalf("round %d: answer %d: %v, want errConnLost", round, n, err)
				}
				failResults(res, taken[n:], err)
				break
			}
			res[i] = Result{MessageID: id, Code: code, Outcome: OutcomeDone, Transferred: true}
		}
		if r := res[0]; r.MessageID != a || r.Code != 239 || r.Outcome != OutcomeDone {
			t.Fatalf("round %d: A = %+v, want Done with 239 (acknowledged before the drop)", round, r)
		}
		if r := res[1]; r.MessageID != b || r.Outcome != OutcomeDefer || r.Err == "" {
			t.Fatalf("round %d: B = %+v, want deferred with a reason", round, r)
		}
	}
}
