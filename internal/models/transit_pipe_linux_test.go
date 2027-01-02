package models

import (
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTransitPipeBudget(t *testing.T) {
	tcp := new(net.TCPConn)
	for _, conn := range []net.Conn{nil, struct{ net.Conn }{tcp}} {
		b := NewTransitSocketBody(wideBytes, conn)
		if b.pipe != nil || b.RetainedBytes() != transitChunkBytes {
			t.Fatal("wrapped transport captured")
		}
		b.Recycle()
	}
	for range cap(transitPipes) {
		transitPipes <- struct{}{}
	}
	b := NewTransitSocketBody(wideBytes, tcp)
	for range cap(transitPipes) {
		<-transitPipes
	}
	if b.pipe != nil || b.RetainedBytes() != transitChunkBytes {
		t.Fatal("exhaustion did not fall back")
	}
	b.Recycle()
	b = NewTransitSocketBody(wideBytes, tcp)
	if b.pipe == nil {
		if len(transitPipes) != 0 || b.RetainedBytes() != transitChunkBytes {
			t.Fatal("fallback charge")
		}
		b.Recycle()
		t.Skip("no AVX2 or pipe capacity")
	}
	if b.RetainedBytes() != wideBytes+pipeBytes {
		t.Fatal("wrong pipe charge")
	}
	b.AppendWireLine([]byte("small\r\n"))
	b.FinishIntake()
	if b.RetainedBytes() != transitChunkBytes || len(transitPipes) != 0 || string(b.data) != "small\r\n" {
		t.Fatal("small body pinned pipe")
	}
	b.Recycle()
	b = NewTransitSocketBody(wideBytes, tcp)
	if b.pipe == nil {
		t.Fatal("pipe unavailable after release")
	}
	fd := b.pipe.fd
	if _, err := unix.Write(fd[1], []byte("abandoned data")); err != nil {
		t.Fatal(err)
	}
	b.DiscardPipe()
	if len(transitPipes) != 0 || b.RetainedBytes() != wideBytes+pipeBytes {
		t.Fatal("escaped reader lost backing or pipe leaked")
	}
	b.Recycle()
	b.Recycle()
	if len(transitPipes) != 0 || b.RetainedBytes() != 0 {
		t.Fatal("leaked reservation")
	}
	for _, f := range fd {
		if _, err := unix.FcntlInt(uintptr(f), unix.F_GETFD, 0); err != unix.EBADF {
			t.Fatalf("fd %d: %v", f, err)
		}
	}
}
