package models

import (
	"net"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// No pipe cache. A slow or abandoned delivery holds at most one pair
// until settlement, and can never leave bytes for another article.
var transitPipes = make(chan struct{}, 32)

type transitPipe struct {
	fd           [2]int
	offset, size int
	finished     bool
	taken        atomic.Bool
}

func (p *transitPipe) close() {
	unix.Close(p.fd[0])
	unix.Close(p.fd[1])
	<-transitPipes
}

func NewTransitSocketBody(hint int, conn net.Conn) *TransitBody {
	if _, ok := conn.(*net.TCPConn); !ok || !binaryScan || hint < 384<<10 {
		return NewTransitBody(hint)
	}
	select {
	case transitPipes <- struct{}{}:
	default:
		return NewTransitBody(hint)
	}
	p := new(transitPipe)
	if unix.Pipe2(p.fd[:], unix.O_NONBLOCK|unix.O_CLOEXEC) != nil {
		<-transitPipes
		return NewTransitBody(hint)
	}
	if n, err := unix.FcntlInt(uintptr(p.fd[1]), unix.F_SETPIPE_SZ, pipeBytes); err != nil || n != pipeBytes {
		p.close()
		return NewTransitBody(hint)
	}
	return &TransitBody{data: getBodyBlock(wideBodies, wideBytes), pipe: p}
}

// ReadTransitSocket is used only during the direct read into the first
// chunk. The connection has a single reader. Only splice consumes bytes,
// so a short splice commits just that much of the peek to the scanner.
func (b *TransitBody) ReadTransitSocket(conn net.Conn, dst []byte) (int, error) {
	p := b.pipe
	if p == nil || b.prefix != 0 || p.finished {
		return conn.Read(dst)
	}
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return conn.Read(dst)
	}
	rc, err := tcp.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	err = rc.Read(func(fd uintptr) bool {
		for {
			want, _, e := unix.Recvfrom(int(fd), dst, unix.MSG_PEEK|unix.MSG_DONTWAIT)
			if e == unix.EINTR {
				continue
			}
			if e == unix.EAGAIN {
				return false
			}
			if e != nil || want == 0 {
				return true
			}
			got, e := unix.Splice(int(fd), nil, p.fd[1], nil, want, unix.SPLICE_F_NONBLOCK)
			if got > 0 {
				n = int(got)
			}
			return true
		}
	})
	if n > 0 {
		p.size += n
		return n, err
	}
	p.finished = true
	if err != nil {
		return 0, err
	}
	return conn.Read(dst)
}
