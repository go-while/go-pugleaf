package models

import (
	"net"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// Experimental: no CPU saving measured over a real network yet (docs/pure-transit.md).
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

// DiscardPipe races with senders on peer removal and shutdown. The winner
// owns both descriptors. Never mutate the shared body or its queue charge.
func (b *TransitBody) DiscardPipe() {
	if b != nil && b.pipe != nil && b.pipe.taken.CompareAndSwap(false, true) {
		b.pipe.close()
	}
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
			got, _ := unix.Splice(int(fd), nil, p.fd[1], nil, want, unix.SPLICE_F_NONBLOCK)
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

// WriteTransit sends the caller's private [headers, chunks..., dot] vector.
// Exactly one sender can consume the pipe. All other senders and retries
// still have the original checked bytes, even after a partial write.
func (b *TransitBody) WriteTransit(tcp *net.TCPConn, v net.Buffers) (int64, error) {
	p := b.pipe
	if p == nil || p.size == 0 || !p.taken.CompareAndSwap(false, true) {
		return v.WriteTo(tcp)
	}
	defer p.close()
	rc, err := tcp.SyscallConn()
	if err != nil {
		return 0, err
	}
	first := v[1]
	prefix := net.Buffers{v[0], first[:p.offset]}
	n, err := prefix.WriteTo(tcp)
	if err != nil {
		return n, err
	}
	sent := 0
	var op error
	err = rc.Write(func(fd uintptr) bool {
		for sent < p.size {
			m, e := unix.Splice(p.fd[0], nil, int(fd), nil, p.size-sent, unix.SPLICE_F_NONBLOCK|unix.SPLICE_F_MORE)
			if m > 0 {
				sent += int(m)
				continue
			}
			switch e {
			case unix.EINTR:
				continue
			case unix.EAGAIN:
				return false
			case nil, unix.EINVAL, unix.ENOSYS, unix.EOPNOTSUPP, unix.EPERM:
				// The range is also present in memory. Resume at the first unsent byte.
			default:
				op = e
			}
			break
		}
		return true
	})
	n += int64(sent)
	if err != nil {
		return n, err
	}
	if op != nil {
		return n, op
	}
	v[1] = first[p.offset+sent:]
	tail := v[1:]
	m, err := tail.WriteTo(tcp)
	return n + m, err
}
