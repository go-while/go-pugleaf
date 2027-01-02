package models

import (
	"bufio"
	"bytes"
	"io"
	"sync"
)

// TransitBody stores dot-stuffed CRLF lines without the terminating dot.
// Only intake appends. All peers borrow the same immutable chunks until
// final settlement. prefix is the total size of the fully occupied chunks.
type TransitBody struct {
	pipe                      *transitPipe
	data                      []byte
	full                      [][]byte
	prefix                    int
	lines, unstuffed, longest int
	hasNUL                    bool
}

// In addition to 2 MiB of small buffers and 18 MiB of chunks, keep
// at most 12 wide blocks for the Linux socket path.
const wideBytes = 800 << 10
const pipeBytes = 1 << 20

var wideBodies = newBodyPool(12)

const transitChunkBytes = 256 << 10
const smallBodyBytes = 8 << 10

// Prefer recently used storage without cycling through every cold block
// retained since a burst. Each size class has its own fixed idle limit.
type bodyPool struct {
	mu   sync.Mutex
	free [][]byte
}

func newBodyPool(limit int) *bodyPool {
	return &bodyPool{free: make([][]byte, 0, limit)}
}

var smallBodies = newBodyPool(256)
var bodyChunks = newBodyPool(48)
var body224 = newBodyPool(16)
var body64 = newBodyPool(40)

func getBodyBlock(pool *bodyPool, size int) []byte {
	var b []byte
	pool.mu.Lock()
	if n := len(pool.free); n > 0 {
		b = pool.free[n-1]
		pool.free[n-1] = nil
		pool.free = pool.free[:n-1]
	}
	pool.mu.Unlock()
	if cap(b) == size {
		return b
	}
	return make([]byte, 0, size)
}

func (pool *bodyPool) put(b []byte) {
	pool.mu.Lock()
	if len(pool.free) < cap(pool.free) {
		pool.free = append(pool.free, b[:0])
	}
	pool.mu.Unlock()
}

func NewTransitBody(hint int) *TransitBody {
	// A cold connection starts small. A bad prediction costs at most one
	// extra chunk and never causes an existing payload to be recopied.
	if hint <= 0 {
		hint = smallBodyBytes
	}
	if hint <= smallBodyBytes {
		return &TransitBody{data: getBodyBlock(smallBodies, hint)}
	}
	return &TransitBody{data: getBodyBlock(bodyChunks, transitChunkBytes)}
}

func recycleBodyBlock(b []byte) {
	pool := bodyChunks
	switch cap(b) {
	case wideBytes:
		pool = wideBodies
	case 224 << 10:
		pool = body224
	case 64 << 10:
		pool = body64
	case transitChunkBytes:
	default:
		pool = smallBodies
	}
	// Intake only appends to empty slices. Keep stale tail bytes outside
	// every reader's length and capacity instead of wiping the payload.
	pool.put(b)
}

// FinishIntake drops an unused reservation before queue accounting.
// A small article following a binary should not pin a wide block.
func (b *TransitBody) FinishIntake() {
	if b == nil || b.pipe == nil {
		return
	}
	if b.Size() <= transitChunkBytes {
		old := b.data
		b.data = append(getBodyBlock(bodyChunks, transitChunkBytes), old...)
		recycleBodyBlock(old)
	}
	if b.Size() <= transitChunkBytes || b.pipe.size < 16<<10 {
		b.DiscardPipe()
		b.pipe = nil
	}
}

// Recycle is safe only once all readers have released their references.
func (b *TransitBody) Recycle() {
	if b == nil || b.data == nil {
		return
	}
	b.DiscardPipe()
	for _, v := range b.full {
		recycleBodyBlock(v)
	}
	recycleBodyBlock(b.data)
	*b = TransitBody{}
}

func (b *TransitBody) put(p []byte) {
	for len(p) > cap(b.data)-len(b.data) {
		n := cap(b.data) - len(b.data)
		b.data = append(b.data, p[:n]...)
		p = p[n:]
		if b.full == nil {
			b.full = make([][]byte, 0, 8)
		}
		b.full = append(b.full, b.data)
		b.prefix += len(b.data)
		// If a text article barely exceeds the previous size hint, finish
		// its small allocation before charging a whole binary chunk.
		if b.prefix < smallBodyBytes {
			b.data = getBodyBlock(smallBodies, smallBodyBytes-b.prefix)
		} else if b.prefix == 512<<10 {
			// Cover common binary sizes at 736 and 800 KiB without
			// copying a partially filled block after the dot arrives.
			b.data = getBodyBlock(body224, 224<<10)
		} else if b.prefix == 736<<10 {
			b.data = getBodyBlock(body64, 64<<10)
		} else {
			b.data = getBodyBlock(bodyChunks, transitChunkBytes)
		}
	}
	b.data = append(b.data, p...)
}

// AppendWireBatch copies complete, normalized body lines together. It stops
// before the terminator, a partial line or a line needing normalization.
// The caller bounds raw by the remaining byte and drain budgets.
func (b *TransitBody) AppendWireBatch(raw []byte, maxLines int) (consumed, lines, stuffing int) {
	return b.scanWireBatch(raw, maxLines, false)
}

// ReadWireBatch can bypass a socket buffer refill if the next incomplete
// line and a large read fit in this chunk. The caller must put rest back
// before any further use of b, and preserve an error following those bytes.
func (b *TransitBody) ReadWireBatch(r *bufio.Reader, budget int64, maxLines int) (used, lines, dots int, rest []byte, err error) {
	prefix := r.Buffered()
	n := min(cap(b.data)-len(b.data), int(min(budget, int64(cap(b.data)))))
	if maxLines <= 0 || n-prefix < r.Size() || prefix > 1024 {
		return
	}
	raw := b.data[len(b.data) : len(b.data)+n]
	if prefix > 0 {
		tail, _ := r.Peek(prefix)
		if bytes.IndexByte(tail, '\n') >= 0 {
			return // never wait for more data past a complete line
		}
		copy(raw, tail)
		_, _ = r.Discard(prefix)
	}
	// With no buffered bytes and at least r.Size() bytes of space, Read
	// passes the destination directly to the underlying reader.
	// Capture one contiguous range in the first block. The prefix is
	// already consumed. Never wait beyond a complete unprocessed line.
	capture := b.pipe != nil && b.pipe.size == 0 && b.prefix == 0
	if capture {
		b.pipe.offset = b.Size() + prefix
	}
	for {
		got, e := r.Read(raw[prefix:])
		end := prefix + got
		consumed, added, stuffed := b.scanWireBatch(raw[:end:end], maxLines-lines, true)
		used += consumed
		lines += added
		dots += stuffed
		rest = raw[consumed:end:end]
		if !capture || b.pipe.finished || got == 0 || e != nil || consumed == 0 || lines >= maxLines ||
			len(rest) > 1024 || len(raw)-end < r.Size() || bytes.IndexByte(rest, '\n') >= 0 {
			if p := b.pipe; capture && p != nil {
				// Exclude the dot and any pipelined input from the pipe send.
				p.finished = true
				p.size = max(0, min(p.size, b.Size()-p.offset))
			}
			return used, lines, dots, rest, e
		}
		raw = raw[consumed:]
		prefix = len(rest)
	}
}

func (b *TransitBody) scanWireBatch(raw []byte, maxLines int, inPlace bool) (consumed, lines, stuffing int) {
	longest := b.longest
	for consumed < len(raw) && lines < maxLines {
		line := raw[consumed:]
		// The fast path proves each line is an ordinary NUL-free
		// 128-byte line. Handle every exception with the regular parser.
		if n := binaryRun(line, maxLines-lines); n != 0 {
			consumed += n * 130
			lines += n
			longest = max(longest, 128)
			continue
		}
		lf := bytes.IndexByte(line, '\n')
		if lf < 1 || line[lf-1] != '\r' || (lf > 1 && line[lf-2] == '\r') {
			break
		}
		width := lf - 1
		if line[0] == '.' {
			if width < 2 || line[1] != '.' {
				break
			}
			stuffing++
			width--
		}
		if binaryScan {
			b.hasNUL = b.hasNUL || bytes.IndexByte(line[:lf], 0) >= 0
		}
		longest = max(longest, width)
		consumed += lf + 1
		lines++
	}
	if consumed > 0 {
		if !binaryScan {
			b.hasNUL = b.hasNUL || bytes.IndexByte(raw[:consumed], 0) >= 0
		}
		if inPlace {
			b.data = b.data[:len(b.data)+consumed]
		} else {
			b.put(raw[:consumed])
		}
		b.lines += lines
		b.unstuffed += consumed - stuffing
		b.longest = longest
	}
	return consumed, lines, stuffing
}

// AppendWireLine consumes one ReadSlice result ending in LF, excluding the
// terminator. Normalize bare LF and unescaped leading dots just as the
// reader + writer do. The common path copies the line verbatim.
func (b *TransitBody) AppendWireLine(raw []byte) {
	b.hasNUL = b.hasNUL || bytes.IndexByte(raw, 0) >= 0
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
		if len(raw) <= cap(b.data)-len(b.data) {
			b.data = append(b.data, raw...)
		} else {
			b.put(raw)
		}
		return
	}
	if dot && !stuffed {
		b.put([]byte{'.'})
	}
	if n > 0 && raw[n-1] == '\r' {
		n--
	}
	b.put(raw[:n])
	b.put([]byte{'\r', '\n'})
}

func (b *TransitBody) Lines() int { return b.lines }

func (b *TransitBody) UnstuffedBytes() int { return b.unstuffed }

func (b *TransitBody) LongestLine() int { return b.longest }

func (b *TransitBody) HasNUL() bool {
	return b.hasNUL
}

func (b *TransitBody) Size() int {
	if b == nil {
		return 0
	}
	return b.prefix + len(b.data)
}

func (b *TransitBody) RetainedBytes() int {
	if b == nil {
		return 0
	}
	if b.pipe != nil {
		return b.prefix + cap(b.data) + pipeBytes
	}
	return b.prefix + cap(b.data)
}

// AppendBuffers appends read-only views to a sender's private vector. The
// sender may consume the descriptors, but must release them before settlement.
func (b *TransitBody) AppendBuffers(dst [][]byte) [][]byte {
	dst = append(dst, b.full...)
	return append(dst, b.data[:len(b.data):len(b.data)])
}

func (b *TransitBody) WriteTo(w io.Writer) (int64, error) {
	var total int64
	for _, p := range b.full {
		n, err := w.Write(p)
		total += int64(n)
		if err != nil {
			return total, err
		}
		if n != len(p) {
			return total, io.ErrShortWrite
		}
	}
	n, err := w.Write(b.data[:len(b.data):len(b.data)])
	if err == nil && n != len(b.data) {
		err = io.ErrShortWrite
	}
	return total + int64(n), err
}
