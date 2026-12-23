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
	capture                   *capture
	start                     int
	attempted                 bool
	data                      []byte
	full                      [][]byte
	prefix                    int
	lines, unstuffed, longest int
	hasNUL                    bool
}

// Bound idle payload to 2 MiB of small buffers and 18 MiB of chunks.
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
var singleBodies = newBodyPool(12)

// The previous article is a sizing hint only. The limits and line scanner
// still use actual received bytes, including any fallback tail chunks.
func NewSpanBody(hint int) *TransitBody {
	if firstBlock != 0 && (hint >= 384<<10 || keepBlock && hint > 0) {
		return &TransitBody{data: getBodyBlock(singleBodies, firstBlock)}
	}
	return NewTransitBody(hint)
}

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

	case 768 << 10, 800 << 10, 832 << 10, 1024 << 10:
		pool = singleBodies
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

// Recycle is safe only once all readers have released their references.
func (b *TransitBody) Recycle() {
	if b == nil || b.data == nil {
		return
	}
	if b.capture != nil {
		b.capture.drop()
	}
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
		} else if multiPipe && b.capture != nil && firstBlock != 0 && b.prefix >= 512<<10 {
			b.data = getBodyBlock(singleBodies, firstBlock)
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
	b.start = b.Size() + prefix
	before := 0
	if cp := b.capture; cp != nil {
		cp.room(n - prefix)
		before = cp.stored
	}
	for {
		got, e := r.Read(raw[prefix:])
		end := prefix + got
		consumed, added, stuffed := b.scanWireBatch(raw[:end:end], maxLines-lines, true)
		used += consumed
		lines += added
		dots += stuffed
		rest = raw[consumed:end:end]
		if pipeMode == "" || got == 0 || e != nil || consumed == 0 || lines >= maxLines || len(rest) > 1024 || len(raw)-end < r.Size() || bytes.IndexByte(rest, '\n') >= 0 {
			if cp := b.capture; cp != nil && cp.stored > before {
				valid := max(0, min(cp.stored-before, b.Size()-b.start))
				if valid > 0 {
					last := endSpan && valid == b.Size()-b.start && cp.stored-before >= valid+3 && len(rest) >= 3 && rest[0] == '.' && rest[1] == '\r' && rest[2] == '\n'
					cp.segs = append(cp.segs, Span{ReadFD: cp.p.rd, Offset: b.start, Amount: valid, Drop: before - cp.sentEnd, Final: last})
					cp.sentEnd = before + valid
				}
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
		if wideScan || varScan {
			if len(line) >= 130 {
				var used, n, width int
				if pairScan && twinScan {
					used, n, width = runTwinBW(line, maxLines-lines)
				} else if pairScan && aheadScan {
					used, n, width = runAhead(line, maxLines-lines)
				} else if pairScan {
					used, n, width = runPair(line, maxLines-lines)
				} else if varScan {
					used, n, width = runVar(line, maxLines-lines)
				} else {
					used, n, width = runBW(line, maxLines-lines)
				}
				consumed += used
				lines += n
				longest = max(longest, width)
				if consumed == len(raw) || lines >= maxLines {
					break
				}
				line = raw[consumed:]
			}
		} else if n := binaryRun(line, maxLines-lines); n != 0 {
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
	if b.capture != nil {
		return b.prefix + cap(b.data) + (1+len(b.capture.prior))*wideSize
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
