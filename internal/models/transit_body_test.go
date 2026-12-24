package models

import (
	"bytes"
	"io"
	"testing"
)

func TestTransitBodyPool(t *testing.T) {
	p := newBodyPool(2)
	first, last := make([]byte, 16), make([]byte, 16)
	p.put(first)
	p.put(last)
	p.put(make([]byte, 16))
	a, b := getBodyBlock(p, 16), getBodyBlock(p, 16)
	if len(a) != 0 || len(b) != 0 || &a[:1][0] != &last[0] || &b[:1][0] != &first[0] {
		t.Fatal("expected the last two retained blocks in reverse order")
	}
	if slots := p.free[:cap(p.free)]; len(slots) != 2 || slots[0] != nil || slots[1] != nil {
		t.Fatal("pool grew or kept a reference to a borrowed block")
	}
}

func TestTransitBufferReuse(t *testing.T) {
	for _, size := range []int{4096, 65536, 768 << 10} {
		b := NewTransitBody(size)
		b.AppendWireLine([]byte("previous body\x00\r\n"))
		old := b.data
		b.Recycle()
		next := NewTransitBody(size)
		expected := transitChunkBytes
		if size <= smallBodyBytes {
			expected = size
		}
		if next.Size() != 0 || next.Lines() != 0 || next.RetainedBytes() != expected || &next.data[:1][0] != &old[0] {
			t.Fatalf("reuse for %d", size)
		}
		next.AppendWireLine([]byte("abc\r\n"))
		if next.HasNUL() || next.LongestLine() != 3 || next.UnstuffedBytes() != 5 {
			t.Fatal("stale tail affected validation")
		}
		vec := next.AppendBuffers(nil)
		if len(vec) != 1 || string(vec[0]) != "abc\r\n" || cap(vec[0]) != 5 {
			t.Fatal("reused buffer exposed stale tail in write vector")
		}
		var dst transitCapture
		if n, err := next.WriteTo(&dst); err != nil || n != 5 || dst.capacity != 5 || dst.String() != "abc\r\n" {
			t.Fatal("reused buffer exposed stale tail to writer")
		}
	}
	if cap(bodyChunks.free)*transitChunkBytes+cap(smallBodies.free)*smallBodyBytes+cap(body224.free)*(224<<10)+cap(body64.free)*(64<<10) != 20<<20 {
		t.Fatal("idle pool bound")
	}
}

type transitCapture struct {
	bytes.Buffer
	capacity int
}

func (w *transitCapture) Write(p []byte) (int, error) {
	w.capacity = cap(p)
	return w.Buffer.Write(p)
}

func TestTransitBinarySequence(t *testing.T) {
	for _, tc := range []struct{ size, capacity int }{
		{512, 512}, {513, 736}, {736, 736}, {737, 800}, {768, 800}, {800, 800}, {801, 1056},
	} {
		b := NewTransitBody(1 << 20)
		payload := bytes.Repeat([]byte{1}, tc.size<<10)
		b.put(payload)
		if b.RetainedBytes() != tc.capacity<<10 || !bytes.Equal(bytes.Join(b.AppendBuffers(nil), nil), payload) {
			t.Fatalf("size %d retained %d", tc.size, b.RetainedBytes())
		}
		b.Recycle()
	}
}

func TestTransitColdCapacity(t *testing.T) {
	b := NewTransitBody(0)
	defer b.Recycle()
	b.put(make([]byte, 9<<10))
	if got := b.RetainedBytes(); got != 264<<10 {
		t.Fatalf("cold 9 KiB retains %d bytes", got)
	}
}

func TestTransitSmallHint(t *testing.T) {
	b := NewTransitBody(3)
	defer b.Recycle()
	b.AppendWireLine([]byte("ab\r\n"))
	if b.Size() != 4 || b.RetainedBytes() > smallBodyBytes || string(bytes.Join(b.AppendBuffers(nil), nil)) != "ab\r\n" {
		t.Fatal("a small increase in text size should stay within the small buffer budget")
	}
}

func TestTransitWireBatchBoundaries(t *testing.T) {
	const prefix = "first\r\n..stuffed\r\n\r\n"
	for _, tail := range []string{".\r\nNEXT\r\n", ".\n", ".single\r\n", "bare\n", "extra\r\r\n", "partial\r"} {
		b := NewTransitBody(3)
		raw := []byte(prefix + tail)
		n, lines, dots := b.AppendWireBatch(raw, 10)
		if n != len(prefix) || lines != 3 || dots != 1 || b.Lines() != 3 ||
			b.LongestLine() != len(".stuffed") || b.UnstuffedBytes() != len(prefix)-1 {
			t.Fatalf("tail %q: consumed %d, lines %d, dots %d", tail, n, lines, dots)
		}
		clear(raw)
		if !bytes.Equal(bytes.Join(b.AppendBuffers(nil), nil), []byte(prefix)) {
			t.Fatal("batch retained reader memory or changed wire bytes")
		}
		b.Recycle()
	}
}

func TestTransitBinaryRun(t *testing.T) {
	line := append(bytes.Repeat([]byte{'x'}, 128), '\r', '\n')
	base := bytes.Repeat(line, 40)
	if binaryScan && (binaryRun(base, 41) != 40 || binaryRun(base, 17) != 17) {
		t.Fatal("binary scanner missed complete lines or exceeded the line budget")
	}
	check := func(raw []byte, limit int) {
		t.Helper()
		expected := NewTransitBody(8192)
		offset, dots := 0, 0
		for offset < len(raw) && expected.Lines() < limit {
			p := raw[offset:]
			i := bytes.IndexByte(p, '\n')
			if i <= 0 || p[i-1] != '\r' || i > 1 && p[i-2] == '\r' {
				break
			}
			if p[0] == '.' {
				if i < 3 || p[1] != '.' {
					break
				}
				dots++
			}
			expected.AppendWireLine(p[:i+1])
			offset += i + 1
		}
		got := NewTransitBody(8192)
		n, count, stuffing := got.AppendWireBatch(raw, limit)
		if n != offset || count != expected.Lines() || stuffing != dots ||
			got.LongestLine() != expected.LongestLine() || got.UnstuffedBytes() != expected.UnstuffedBytes() ||
			got.HasNUL() != bytes.Contains(raw[:offset], []byte{0}) || !bytes.Equal(got.data, raw[:offset]) {
			t.Fatalf("got %d/%d/%d want %d/%d/%d", n, count, stuffing, offset, expected.Lines(), dots)
		}
		got.Recycle()
		expected.Recycle()
	}
	for _, limit := range []int{0, 1, 7, 31, 32, 33, 40, 41} {
		check(base, limit)
	}
	for pos := range 130 {
		for _, replacement := range []string{"\r\n.\r\n\x00", "\x00", "\n", "\r", ".", ".."} {
			input := bytes.Clone(base)
			copy(input[3*130+pos:], replacement)
			check(input, 40)
		}
		check(base[:2*130+pos], 40)
	}
}

func TestTransitChunks(t *testing.T) {
	b := NewTransitBody(transitChunkBytes)
	// Fill the first block up to the CRLF, then split the next CRLF.
	line := append(bytes.Repeat([]byte{'a'}, 126), '\r', '\n')
	line[0] = 0
	b.AppendWireLine(line)
	line[0] = 'x'
	for i := 1; i < transitChunkBytes/128-1; i++ {
		b.AppendWireLine(line)
	}
	b.AppendWireLine(append(bytes.Repeat([]byte{'y'}, 127), '\n'))
	b.AppendWireLine([]byte(".end\n"))
	if !b.HasNUL() || b.LongestLine() != 127 || b.UnstuffedBytes() != transitChunkBytes+7 || b.Size() != transitChunkBytes+8 || b.RetainedBytes() != 2*transitChunkBytes {
		t.Fatalf("size=%d unstuffed=%d retained=%d", b.Size(), b.UnstuffedBytes(), b.RetainedBytes())
	}
	parts := b.AppendBuffers(nil)
	if len(parts) != 2 || parts[0][0] != 0 || parts[0][transitChunkBytes-1] != '\r' || string(parts[1]) != "\n..end\r\n" {
		t.Fatal("wire boundary")
	}
	other := b.AppendBuffers(nil)
	clear(other)
	var dst bytes.Buffer
	if n, err := b.WriteTo(&dst); err != nil || n != int64(b.Size()) || !bytes.Equal(dst.Bytes(), bytes.Join(parts, nil)) {
		t.Fatal("shared payload changed")
	}
	if n, err := b.WriteTo(shortTransitWriter{}); err != io.ErrShortWrite || n != transitChunkBytes-1 {
		t.Fatalf("short write: %d, %v", n, err)
	}
	b.Recycle()
	if b.Size() != 0 || b.RetainedBytes() != 0 {
		t.Fatal("retained after recycle")
	}
}

type shortTransitWriter struct{}

func (shortTransitWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }
