package nntp

import (
	"fmt"
	"github.com/go-while/go-pugleaf/internal/models"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"os"
	"runtime"
	"sync/atomic"
	"time"
)

var spanRanges, spanBytes, spanSends, spanFinal atomic.Int64
var spanLog = os.Getenv("PUG_SPAN_LOG")

func emitSpan(tcp *net.TCPConn, head []byte, body *models.TransitBody, fd int, segs []models.Span) (int, error) {
	if ohMeasure {
		defer ohRecord(ohEmit, time.Now())
	}
	defer runtime.KeepAlive(body)
	var scratch [12][]byte
	all := body.AppendBuffers(scratch[:0])
	rc, err := tcp.SyscallConn()
	if err != nil {
		return 0, err
	}
	total, saved, pos := 0, 0, 0
	var op error
	final := false
	for idx, seg := range segs {
		fd = seg.ReadFD
		prefix := net.Buffers{}
		if pos == 0 {
			prefix = append(prefix, head)
		}
		if seg.Offset < pos || seg.Offset+seg.Amount > body.Size() {
			return total, io.ErrUnexpectedEOF
		}
		for pos < seg.Offset {
			if len(all) == 0 {
				return total, io.ErrUnexpectedEOF
			}
			k := min(len(all[0]), seg.Offset-pos)
			prefix = append(prefix, all[0][:k])
			pos += k
			all[0] = all[0][k:]
			if len(all[0]) == 0 {
				all = all[1:]
			}
		}
		// The retained span must be inside the chunk that was read directly.
		if len(all) == 0 || len(all[0]) < seg.Amount {
			return total, io.ErrUnexpectedEOF
		}
		all[0] = all[0][seg.Amount:]
		if len(all[0]) == 0 {
			all = all[1:]
		}
		pos += seg.Amount
		var tmp [1024]byte
		for drop := seg.Drop; drop > 0; {
			n, e := unix.Read(fd, tmp[:min(drop, len(tmp))])
			if e == unix.EINTR {
				continue
			}
			if e != nil || n <= 0 {
				return total, io.ErrUnexpectedEOF
			}
			drop -= n
		}
		left := seg.Amount
		flags := unix.SPLICE_F_NONBLOCK | unix.SPLICE_F_MORE
		if seg.Final && idx == len(segs)-1 && pos == body.Size() {
			left += 3
			flags = unix.SPLICE_F_NONBLOCK
			final = true
		}
		err = rc.Write(func(sock uintptr) bool {
			for len(prefix) > 0 || left > 0 {
				var n int
				if len(prefix) > 0 {
					n, op = unix.SendmsgBuffers(int(sock), prefix, nil, nil, unix.MSG_MORE|unix.MSG_NOSIGNAL)
					if n > 0 {
						k := n
						for len(prefix) > 0 && k >= len(prefix[0]) {
							k -= len(prefix[0])
							prefix = prefix[1:]
						}
						if k > 0 {
							prefix[0] = prefix[0][k:]
						}
					}
				} else {
					var m int64
					m, op = models.SpliceSpan(fd, nil, int(sock), nil, left, flags)
					n = int(m)
					if n > 0 {
						left -= n
					}
				}
				if n > 0 {
					total += n
				}
				if op == unix.EINTR {
					continue
				}
				if op == unix.EAGAIN {
					return false
				}
				if op != nil {
					return true
				}
				if n == 0 {
					op = io.ErrShortWrite
					return true
				}
			}
			op = nil
			return true
		})
		if err != nil {
			return total, err
		}
		if op != nil {
			return total, op
		}
		saved += seg.Amount
	}
	var n int64
	var e error
	if final {
		spanFinal.Add(1)
	} else {
		tail := net.Buffers(append(all, transitTerminator))
		n, e = tail.WriteTo(tcp)
	}
	if e == nil {
		spanRanges.Add(int64(len(segs)))
		spanBytes.Add(int64(saved))
		if k := spanSends.Add(1); k%10000 == 0 && spanLog != "" {
			if err := os.WriteFile(spanLog, []byte(fmt.Sprintf("SPAN %d %d\nDETAIL %d %d %d %s %s\nFINAL %d\n", k, spanBytes.Load(), k, spanRanges.Load(), carryBytes.Load(), os.Getenv("PUG_READER"), os.Getenv("PUG_BLOCK"), spanFinal.Load())), 0600); err != nil {
				panic(err)
			}
		}
	}
	return total + int(n), e
}
