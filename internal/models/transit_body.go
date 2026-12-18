package models

import (
	"bytes"
	"io"
)

// TransitBody owns the outgoing NNTP body, including CRLFs and dot stuffing
// but excluding the terminating dot. Only the intake reader appends to it.
// Once handed to the queue a single immutable buffer serves every peer.
type TransitBody struct {
	data                      []byte
	lines, unstuffed, longest int
}

// Bound idle storage independently of traffic and GC frequency. A text
// stream should never borrow a binary buffer and exhaust its queue budget.
// 2 MiB of small buffers, 2 MiB of medium buffers and 16 MiB of large ones.
var (
	smallBodies  = make(chan []byte, 256)
	mediumBodies = make(chan []byte, 16)
	largeBodies  = make(chan []byte, 16)
)

func bodyBuffers(size int) chan []byte {
	switch {
	case size < 1024:
		return nil
	case size <= 8<<10:
		return smallBodies
	case size <= 128<<10:
		return mediumBodies
	case size <= 1<<20:
		return largeBodies
	default:
		return nil
	}
}

func NewTransitBody(hint int) *TransitBody {
	select {
	case buf := <-bodyBuffers(hint):
		// Only reuse a matching allocation. An oversized buffer changes
		// admission at the byte limit, an undersized one grows and copies.
		if cap(buf) == hint {
			return &TransitBody{data: buf}
		}
	default:
	}
	return &TransitBody{data: make([]byte, 0, hint)}
}

// Recycle is called only after the final sender has stopped reading. Clear
// the payload outside the queue lock. Buffers above the cap go to the GC.
func (b *TransitBody) Recycle() {
	pool := bodyBuffers(cap(b.data))
	if pool == nil || len(pool) == cap(pool) {
		b.data = nil
		return
	}
	clear(b.data)
	select {
	case pool <- b.data[:0]:
	default:
	}
	b.data = nil
}

// AppendWireLine consumes one ReadSlice result ending in LF, excluding the
// terminator. Normalize bare LF and unescaped leading dots just as the
// reader + writer do. The common path copies the line verbatim.
func (b *TransitBody) AppendWireLine(raw []byte) {
	n := len(raw) - 1
	crlf := n > 0 && raw[n-1] == '\r'
	if crlf {
		n--
	}
	dot := n > 0 && raw[0] == '.'
	stuffed := dot && n >= 2 && raw[1] == '.'
	width := n
	if stuffed {
		width--
	}
	b.lines++
	b.unstuffed += width + 2
	b.longest = max(b.longest, width)
	if crlf && (!dot || stuffed) && (n == 0 || raw[n-1] != '\r') {
		b.data = append(b.data, raw...)
		return
	}
	if dot && !stuffed {
		b.data = append(b.data, '.')
	}
	if n > 0 && raw[n-1] == '\r' {
		n--
	}
	b.data = append(b.data, raw[:n]...)
	b.data = append(b.data, '\r', '\n')
}

func (b *TransitBody) Lines() int          { return b.lines }
func (b *TransitBody) UnstuffedBytes() int { return b.unstuffed }
func (b *TransitBody) LongestLine() int    { return b.longest }
func (b *TransitBody) HasNUL() bool        { return bytes.IndexByte(b.data, 0) >= 0 }
func (b *TransitBody) Size() int {
	if b == nil {
		return 0
	}
	return len(b.data)
}
func (b *TransitBody) RetainedBytes() int {
	if b == nil {
		return 0
	}
	return cap(b.data)
}
func (b *TransitBody) WriteTo(w io.Writer) (int64, error) {
	n, err := w.Write(b.data)
	if err == nil && n != len(b.data) {
		err = io.ErrShortWrite
	}
	return int64(n), err
}
