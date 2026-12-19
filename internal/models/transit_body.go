package models

import (
	"bytes"
	"io"
	"strconv"
	"strings"
)

// TransitBody stores dot-stuffed CRLF lines without the terminating dot.
// Only intake appends. All peers borrow the same immutable chunks until
// final settlement. prefix is the total size of the fully occupied chunks.
type TransitBody struct {
	data                      []byte
	full                      [][]byte
	prefix, estimate          int
	encoded                   bool
	lines, unstuffed, longest int
}

// Bound idle payload to 2 MiB of small buffers and 18 MiB of chunks.
const transitChunkBytes = 256 << 10
const smallBodyBytes = 8 << 10

var smallBodies = make(chan []byte, 256)
var bodyChunks = make(chan []byte, 48)

// Keep the same aggregate idle limit as the fixed-size implementation.
// The 256 and 224 KiB blocks serve most of the sampled binary traffic.
type tailClass struct {
	size int
	free chan []byte
}

var tailClasses = [...]tailClass{
	{2 << 10, make(chan []byte, 16)},
	{4 << 10, make(chan []byte, 16)},
	{8 << 10, make(chan []byte, 40)},
	{16 << 10, make(chan []byte, 8)},
	{32 << 10, make(chan []byte, 8)},
	{48 << 10, make(chan []byte, 4)},
	{64 << 10, make(chan []byte, 8)},
	{96 << 10, make(chan []byte, 3)},
	{128 << 10, make(chan []byte, 3)},
	{192 << 10, make(chan []byte, 2)},
	{224 << 10, make(chan []byte, 16)},
}

func tailPool(size int) *tailClass {
	for i := range tailClasses {
		if size <= tailClasses[i].size {
			return &tailClasses[i]
		}
	}
	return nil
}

func getBodyBlock(pool chan []byte, size int) []byte {
	select {
	case b := <-pool:
		if cap(b) == size {
			return b
		}
	default:
	}
	return make([]byte, 0, size)
}

func NewTransitBody(hint int) *TransitBody {
	// A cold connection starts small. A bad prediction costs at most one
	// extra chunk and never causes an existing payload to be recopied.
	if hint <= 0 {
		hint = smallBodyBytes
	}
	if hint <= smallBodyBytes {
		return &TransitBody{data: getSmallBlock(hint)}
	}
	return &TransitBody{data: getBodyBlock(bodyChunks, transitChunkBytes)}
}

func getSmallBlock(size int) []byte {
	if c := tailPool(size); c != nil && c.size == size {
		return getBodyBlock(c.free, size)
	}
	return getBodyBlock(smallBodies, size)
}

func recycleBodyBlock(b []byte) {
	pool := bodyChunks
	if cap(b) != transitChunkBytes {
		pool = smallBodies
		if c := tailPool(cap(b)); c != nil && c.size == cap(b) {
			pool = c.free
		}
	}
	if len(pool) == cap(pool) {
		return
	}
	clear(b)
	select {
	case pool <- b[:0]:
	default:
	}
}

// Recycle is safe only once all readers have released their references.
func (b *TransitBody) Recycle() {
	for _, v := range b.full {
		recycleBodyBlock(v)
	}
	recycleBodyBlock(b.data)
	*b = TransitBody{}
}

// Hints affect only the next block choice. Never use them for framing,
// admission, validation or the number of bytes charged to a queue.
func (b *TransitBody) SetSizeHints(headers []string) {
	var lines int
	for _, h := range headers {
		name, value, ok := strings.Cut(h, ":")
		if !ok {
			continue
		}
		switch {
		case strings.EqualFold(name, "Bytes"):
			if n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 30); err == nil && n > 0 {
				b.estimate = int(n)
				return
			}
		case strings.EqualFold(name, "Lines"):
			if n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 22); err == nil {
				lines = int(n)
			}
		}
	}
	b.estimate = lines * 130
}

// A multipart yEnc range describes this part, unlike the total file size
// in =ybegin. Approximate escaping and line breaks with 1/32 plus 1 KiB.
func (b *TransitBody) partHint(line []byte) {
	if bytes.HasPrefix(line, []byte("=ybegin ")) {
		b.encoded = true
		return
	}
	if !b.encoded || !bytes.HasPrefix(line, []byte("=ypart begin=")) {
		return
	}
	first, last, ok := bytes.Cut(bytes.TrimSpace(line[len("=ypart begin="):]), []byte(" end="))
	if !ok {
		return
	}
	start, err := strconv.ParseUint(string(first), 10, 64)
	if err != nil || start == 0 {
		return
	}
	end, err := strconv.ParseUint(string(last), 10, 64)
	if err != nil || end < start || end-start >= 1<<30 {
		return
	}
	size := int(end-start) + 1
	b.estimate = size + size/32 + 1024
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
			b.data = getSmallBlock(smallBodyBytes - b.prefix)
		} else if c := tailPool(b.estimate - b.prefix); b.estimate > b.prefix && c != nil {
			b.data = getBodyBlock(c.free, c.size)
		} else {
			b.data = getBodyBlock(bodyChunks, transitChunkBytes)
		}
	}
	b.data = append(b.data, p...)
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
	if b.lines < 3 && len(raw) <= 1024 && len(raw) > 0 && raw[0] == '=' {
		b.partHint(raw)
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
	for _, p := range b.full {
		if bytes.IndexByte(p, 0) >= 0 {
			return true
		}
	}
	return bytes.IndexByte(b.data, 0) >= 0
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
	n, err := w.Write(b.data)
	if err == nil && n != len(b.data) {
		err = io.ErrShortWrite
	}
	return total + int64(n), err
}
