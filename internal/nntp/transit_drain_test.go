package nntp

import (
	"io"
	"net"
	"net/textproto"
	"testing"
	"time"
)

type transitDrainConn struct {
	net.Conn
	deadlines int
}

func (d *transitDrainConn) SetReadDeadline(time.Time) error  { d.deadlines++; return nil }
func (d *transitDrainConn) SetWriteDeadline(time.Time) error { return nil }
func (d *transitDrainConn) Write(p []byte) (int, error)      { return len(p), nil }
func (d *transitDrainConn) Read(p []byte) (int, error)       { return 0, io.EOF }
func (d *transitDrainConn) Close() error                     { return nil }
func TestTransitCloseDrain(t *testing.T) {
	d := &transitDrainConn{}
	c := &ClientConnection{conn: d, textConn: textproto.NewConn(d), server: &NNTPServer{PureTransit: true}}
	c.setupTransitReader()
	if err := c.closeAfterReply(400, "try later"); err != errQuit {
		t.Fatal(err)
	}
	if d.deadlines != 1 {
		t.Fatalf("drain set %d read deadlines, want only the closing deadline", d.deadlines)
	}
}
