package feed

import (
	"io"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
)

// sndLogHold passes log output through to out and holds the first write that contains every
// one of match until release is closed; stalled is closed when that write arrives. The
// demuxer's reader logs "LongWait ResponseDemuxer" after it has read an answer that took more
// than a second and before it queues the answer, so holding that line holds the reader
// exactly between its read and its queueing.
type sndLogHold struct {
	out     io.Writer
	match   []string
	once    sync.Once
	stalled chan struct{}
	release chan struct{}
}

func (h *sndLogHold) Write(p []byte) (int, error) {
	hit := true
	for _, m := range h.match {
		hit = hit && strings.Contains(string(p), m)
	}
	if hit {
		h.once.Do(func() {
			close(h.stalled)
			<-h.release
		})
	}
	return h.out.Write(p)
}

// TestFeedStreamReloadKeepsReadAck (issues.md 12): a reload closes the transport while the
// demuxer has read "239 <A>" but not yet queued it. The 239 must still be paired: A is Done,
// not deferred, so the recovered primary does not send it again.
func TestFeedStreamReloadKeepsReadAck(t *testing.T) {
	a := "<reload1@test.invalid>"
	s := fakeserver.New(t, fakeserver.Options{Handler: fakeserver.PeerHandler(&fakeserver.PeerOptions{
		BeforeReply: func(c *fakeserver.Conn, cmd, line, status string) {
			if cmd == "TAKETHIS" {
				// Past the demuxer's one-second LongWait line, which the test holds.
				c.Sleep(1500 * time.Millisecond)
			}
		},
	})})
	tr := sndDialReal(t, s, nil)

	hold := &sndLogHold{
		out:     log.Writer(),
		match:   []string{"LongWait ResponseDemuxer", "code=239", a},
		stalled: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(hold.release) }) }
	log.SetOutput(hold)
	// Cleanups run last-in first-out: release the held writer before restoring the output
	// (SetOutput waits for the logger's lock, which the held write keeps).
	t.Cleanup(func() { log.SetOutput(hold.out) })
	t.Cleanup(release)

	type sendOut struct {
		res []Result
		err error
	}
	done := make(chan sendOut, 1)
	go func() {
		res, _, err := tr.Send(sndOutgoing(a))
		done <- sendOut{res, err}
	}()

	select {
	case <-hold.stalled:
	case out := <-done:
		t.Fatalf("Send returned before the reader read the 239 late: %+v, %v", out.res, out.err)
	case <-time.After(sndWait):
		t.Fatal("the demuxer never read the 239")
	}

	tr.Close() // the reload, while the 239 is read but not queued

	// Before the fix readResult gave up at once here and Send returned with A deferred. The
	// pause only gives that old code its moment; the fixed code passes for any length of it,
	// because it waits for the reader, which the release below lets go on.
	var out sendOut
	got := false
	select {
	case out = <-done:
		got = true
	case <-time.After(200 * time.Millisecond):
	}
	release()
	if !got {
		select {
		case out = <-done:
		case <-time.After(sndWait):
			t.Fatal("Send hangs after the reload")
		}
	}
	if len(out.res) != 1 {
		t.Fatalf("%d result(s), want 1 (err %v)", len(out.res), out.err)
	}
	if r := out.res[0]; r.MessageID != a || r.Code != 239 || r.Outcome != OutcomeDone || !r.Transferred {
		t.Fatalf("A = %+v (err %v), want Done with 239: the peer acknowledged it before the reload", r, out.err)
	}
}
