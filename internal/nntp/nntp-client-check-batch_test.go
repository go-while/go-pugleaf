package nntp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"strings"
	"testing"
)

type checkBatchWire struct {
	bytes.Buffer
	writes int
	fail   int
}

func (w *checkBatchWire) Close() error { return nil }
func (w *checkBatchWire) Write(p []byte) (int, error) {
	w.writes++
	if w.fail == w.writes {
		return 0, io.ErrClosedPipe
	}
	return w.Buffer.Write(p)
}

func TestStreamCheckBatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		width, fail int
	}{{"one-write", 2, 0}, {"split", 218, 0}, {"first", 232, 1}, {"middle", 232, 2}, {"last", 232, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			wire := &checkBatchWire{fail: tc.fail}
			c := &BackendConn{TextConn: textproto.NewConn(wire), isConnected: make(chan struct{}, 1), hasClosed: make(chan struct{})}
			c.isConnected <- struct{}{}
			d := NewResponseDemuxerSize(c, make(chan struct{}, 1), 32)
			job := &CHTTJob{}
			rr := make(chan *ReadRequest, 32)
			ids := make([]*string, 32)
			for i := range ids {
				id := fmt.Sprintf("<%02d%s@test.invalid>", i, strings.Repeat("x", tc.width))
				ids[i] = &id
			}
			bad := "<bad id@test.invalid>"
			if _, err := c.SendCheckBatch([]*string{ids[0], &bad}, rr, job, d); !errors.Is(err, ErrInvalidCommandArg) || wire.writes != 0 || len(rr) != 0 {
				t.Fatal("invalid batch wrote a prefix", err)
			}
			sent, err := c.SendCheckBatch(ids, rr, job, d)
			if tc.fail == 0 {
				if err != nil || sent != 32 || tc.width == 2 && wire.writes != 1 || tc.width > 2 && wire.writes < 2 {
					t.Fatalf("sent=%d writes=%d err=%v", sent, wire.writes, err)
				}
			} else {
				group := c.TextConn.W.Size() / (len(*ids[0]) + len("CHECK \r\n"))
				flush, ok := err.(interface{ Attempted() int })
				if !errors.Is(err, io.ErrClosedPipe) || sent != (tc.fail-1)*group || !ok || flush.Attempted() != min(len(ids), tc.fail*group) {
					t.Fatalf("partial sent=%d group=%d err=%v", sent, group, err)
				}
			}
			if len(rr) != sent || len(d.cmdIDChan) != sent || int(job.CheckSentCount) != sent {
				t.Fatal("registered unflushed commands")
			}
			var want strings.Builder
			for i := range sent {
				r, cmd := <-rr, <-d.cmdIDChan
				if r.MsgID != ids[i] || r.CmdID != d.LastID+1+uint(i) || cmd.CmdID != r.CmdID || cmd.RespType != TYPE_CHECK {
					t.Fatalf("bad pair %d", i)
				}
				r.ClearReadRequest(nil)
				fmt.Fprintf(&want, "CHECK %s\r\n", *ids[i])
			}
			if wire.String() != want.String() {
				t.Fatal("unexpected CHECK wire data")
			}
		})
	}
}
