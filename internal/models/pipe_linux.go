package models

import (
	"golang.org/x/sys/unix"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"unsafe"
)

const wideSize = 1 << 20

var firstBlock = map[string]int{"768": 768 << 10, "800": 800 << 10, "832": 832 << 10, "1024": 1024 << 10}[os.Getenv("PUG_BLOCK")]
var pipeMode = os.Getenv("PUG_SPAN")

var freePipes = make(chan *pair, 32)
var live = make(chan struct{}, 32)

type pair struct{ rd, wr int }

func closePair(p pair) { unix.Close(p.rd); unix.Close(p.wr); <-live }
func takePair() *pair {
	select {
	case p := <-freePipes:
		return p
	default:
	}
	select {
	case live <- struct{}{}:
	default:
		return nil
	}
	var f [2]int
	if unix.Pipe2(f[:], unix.O_CLOEXEC|unix.O_NONBLOCK) != nil {
		<-live
		return nil
	}
	p := &pair{f[0], f[1]}
	if n, e := unix.FcntlInt(uintptr(p.wr), unix.F_SETPIPE_SZ, wideSize); e != nil || n != wideSize {
		closePair(*p)
		return nil
	}
	runtime.AddCleanup(p, closePair, *p)
	return p
}

var rawDrain = strings.Contains(os.Getenv("OH_FAST"), "r")

func (p *pair) release() {
	// Drain the part beyond the scanned span, or an entire abandoned send.
	defer runtime.KeepAlive(p)
	var tmp [512]byte
	for {
		if rawDrain {
			got, _, errno := unix.RawSyscall(unix.SYS_READ, uintptr(p.rd), uintptr(unsafe.Pointer(&tmp[0])), uintptr(len(tmp)))
			runtime.KeepAlive(&tmp)
			if errno == unix.EAGAIN {
				break
			}
			if errno == unix.EINTR {
				continue
			}
			if errno != 0 || got == 0 {
				return
			}
			continue
		}
		n, e := unix.Read(p.rd, tmp[:])
		if e == unix.EINTR {
			continue
		}
		if e == unix.EAGAIN {
			break
		}
		if e != nil || n == 0 {
			return
		}
	}
	select {
	case freePipes <- p:
	default:
	}
}

var keepBlock = strings.Contains(os.Getenv("OH_OPT"), "b")
var multiPipe = strings.Contains(os.Getenv("OH_OPT"), "m")

type Span struct {
	ReadFD               int
	Offset, Amount, Drop int
	Final                bool
}
type capture struct {
	prior           []*pair
	base            int
	p               *pair
	stored, sentEnd int
	segs            []Span
	ended           bool
	taken           atomic.Bool
}

func (cp *capture) drop() {
	for _, p := range cp.prior {
		p.release()
	}
	cp.p.release()
}

// Switch only between batches. A validated span is always in exactly
// one pipe. Previous suffixes stay in their original pipes until release.
func (cp *capture) room(n int) {
	if !multiPipe || cp.ended || len(cp.segs) >= 8 || cp.stored-cp.base+n <= wideSize-16384 {
		return
	}
	if len(cp.prior) >= 7 {
		cp.ended = true
		return
	}
	next := takePair()
	if next == nil {
		cp.ended = true
		return
	}
	cp.prior = append(cp.prior, cp.p)
	cp.p = next
	cp.base = cp.stored
	cp.sentEnd = cp.stored
}
func (b *TransitBody) PipeSpan() (int, []Span, bool) {
	cp := b.capture
	if cp == nil || len(cp.segs) == 0 || cp.sentEnd < 16384 || !cp.taken.CompareAndSwap(false, true) {
		return -1, nil, false
	}
	return cp.p.rd, cp.segs, true
}
func (b *TransitBody) PipeRead(c *net.TCPConn, dst []byte) (int, error) {
	if cutRead > 0 && len(dst) > cutRead {
		dst = dst[:cutRead]
	}
	if (pipeMode != "tee" && pipeMode != "peek") || len(dst) < 16384 {
		return c.Read(dst)
	}
	if !b.attempted {
		b.attempted = true
		if p := takePair(); p != nil {
			b.capture = &capture{p: p}
		}
	}
	cp := b.capture
	if cp == nil || cp.ended || len(cp.segs) >= 8 {
		return c.Read(dst)
	}
	defer runtime.KeepAlive(cp)
	var temp *pair
	if pipeMode == "tee" {
		temp = takePair()
		if temp == nil {
			cp.ended = true
			return c.Read(dst)
		}
		defer temp.release()
	}
	rc, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	var op error
	err = rc.Read(func(fd uintptr) bool {
		out := cp.p.wr
		want := len(dst)
		if temp == nil {
			if leanRecv {
				got, _, errno := recvCall(unix.SYS_RECVFROM, fd, uintptr(unsafe.Pointer(&dst[0])), uintptr(len(dst)), unix.MSG_PEEK|unix.MSG_DONTWAIT, 0, 0)
				runtime.KeepAlive(dst)
				want = int(got)
				op = nil
				if errno != 0 {
					op = errno
				}
			} else {
				want, _, op = unix.Recvfrom(int(fd), dst, unix.MSG_PEEK|unix.MSG_DONTWAIT)
			}
			if op == unix.EAGAIN {
				return false
			}
			if op != nil || want <= 0 {
				return true
			}
		} else {
			out = temp.wr
		}
		var m int64
		m, op = SpliceSpan(int(fd), nil, out, nil, want, unix.SPLICE_F_NONBLOCK)
		n = int(m)
		// The tee scratch pipe is empty. EAGAIN here means no socket
		// data. The peek variant may have a full destination pipe.
		return temp == nil || op != unix.EAGAIN
	})
	if n <= 0 {
		cp.ended = true
		if err != nil {
			return 0, err
		}
		// No socket bytes consumed. Let net.TCPConn handle deadlines and EOF.
		return c.Read(dst)
	}
	if temp == nil {
		cp.stored += n
		return n, err
	}
	dup, _ := unix.Tee(temp.rd, cp.p.wr, n, unix.SPLICE_F_NONBLOCK)
	if dup > 0 {
		cp.stored += int(dup)
	}
	if int(dup) != n {
		cp.ended = true
	}
	for pos := 0; pos < n; {
		k, e := unix.Read(temp.rd, dst[pos:n])
		if e == unix.EINTR {
			continue
		}
		if e != nil || k == 0 {
			return pos, io.ErrUnexpectedEOF
		}
		pos += k
	}
	return n, err
}

var cutRead int
var endSpan = strings.Contains(os.Getenv("OH_OPT"), "e")
var rawIO = strings.Contains(os.Getenv("OH_OPT"), "z")
var recvCall = unix.Syscall6

func init() {
	if rawIO {
		recvCall = unix.RawSyscall6
	}
}

// Both ends here are nonblocking, and the length is bounded by the pipe.
func SpliceSpan(from int, _ *int64, to int, _ *int64, n, flags int) (int64, error) {
	if !rawIO {
		return unix.Splice(from, nil, to, nil, n, flags)
	}
	got, _, errno := unix.RawSyscall6(unix.SYS_SPLICE, uintptr(from), 0, uintptr(to), 0, uintptr(n), uintptr(flags))
	if errno != 0 {
		return -1, errno
	}
	return int64(got), nil
}

var leanRecv = strings.Contains(os.Getenv("OH_OPT"), "r")
var aligned = strings.Contains(os.Getenv("OH_OPT"), "a")

func init() {
	mode := os.Getenv("OH_OPT")
	if strings.Contains(mode, "g") {
		firstBlock = 832 << 10
	}
	if strings.Contains(mode, "x") {
		firstBlock = 768 << 10
	}
	fast := os.Getenv("OH_FAST")
	if strings.Contains(fast, "t") {
		cutRead = 320 << 10
	}
	if strings.Contains(fast, "s") {
		cutRead = 448 << 10
	}
	if strings.Contains(fast, "m") {
		cutRead = 384 << 10
	}
	if strings.Contains(fast, "n") {
		cutRead = 512 << 10
	}
	if strings.Contains(fast, "o") {
		cutRead = 640 << 10
	}
	if strings.Contains(mode, "k") {
		cutRead = 128 << 10
	}
	if strings.Contains(mode, "q") {
		cutRead = 256 << 10
	}
	if strings.Contains(mode, "u") && firstBlock != 0 {
		const size = 64 << 20
		b, e := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
		if e != nil {
			panic(e)
		}
		if e := unix.Madvise(b, unix.MADV_HUGEPAGE); e != nil {
			panic(e)
		}
		for j := 0; j < len(b); j += 4096 {
			b[j] = 1
		}
		singleBodies = newBodyPool(size / firstBlock)
		stride := firstBlock
		if aligned {
			stride = 1 << 20
		}
		for i := 0; i+firstBlock <= size; i += stride {
			singleBodies.put(b[i : i+firstBlock : i+firstBlock])
		}
	}
}
