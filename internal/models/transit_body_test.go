package models

import (
	"bytes"
	"io"
	"testing"
)

func TestTransitBufferReuse(t *testing.T) {
	for len(bodyChunks) > 0 {
		<-bodyChunks
	}
	for len(smallBodies) > 0 {
		<-smallBodies
	}
	for _, c := range tailClasses {
		for len(c.free) > 0 {
			<-c.free
		}
	}
	for _, size := range []int{4096, 65536, 768 << 10} {
		b := NewTransitBody(size)
		b.AppendWireLine([]byte("previous body\r\n"))
		old := b.data
		b.Recycle()
		if !bytes.Equal(old, make([]byte, len(old))) {
			t.Fatal("payload retained in idle buffer")
		}
		next := NewTransitBody(size)
		expected := transitChunkBytes
		if size <= smallBodyBytes {
			expected = size
		}
		if next.Size() != 0 || next.Lines() != 0 || next.RetainedBytes() != expected || &next.data[:1][0] != &old[0] {
			t.Fatalf("reuse for %d", size)
		}
		next.AppendWireLine([]byte("abc\r\n"))
		if string(next.data) != "abc\r\n" {
			t.Fatal("reused payload changed")
		}
	}
	idle := cap(bodyChunks)*transitChunkBytes + cap(smallBodies)*smallBodyBytes
	for _, c := range tailClasses {
		idle += c.size * cap(c.free)
	}
	if idle != 20<<20 {
		t.Fatal("idle pool bound")
	}
}

func TestTransitHints(t *testing.T) {
	for _, tc := range []struct {
		header, part       string
		estimate, capacity int
	}{
		{"Bytes: 740000", "", 740000, 736},
		{"lInEs: 6100", "", 793000, 776},
		{"Bytes: 410000", "=ypart begin=1 end=716800", 740224, 736},
		{"Bytes: 410000", "=ypart begin=768001 end=1536000", 793024, 776},
		{"Bytes: -1", "=ypart begin=3 end=1", 0, 768},
		{"Bytes: 0", "=ypart begin=0 end=200", 0, 768},
		{"Lines: 999999999999", "=ypart begin=1 end=18446744073709551615", 0, 768},
	} {
		b := NewTransitBody(1 << 20)
		b.SetSizeHints([]string{tc.header})
		b.AppendWireLine([]byte("=ybegin part=2 line=128 size=9000000 name=test\r\n"))
		if tc.part != "" {
			b.AppendWireLine([]byte(tc.part + "\r\n"))
		}
		if b.estimate != tc.estimate {
			t.Fatalf("estimate %d want %d", b.estimate, tc.estimate)
		}
		payload := bytes.Repeat([]byte{1}, (tc.capacity-1)<<10)
		b.put(payload[b.Size():])
		if b.RetainedBytes() != tc.capacity<<10 {
			t.Fatalf("retained %d want %d KiB", b.RetainedBytes(), tc.capacity)
		}
		// Exhaust even an underestimated tail and check the full wire payload.
		before := bytes.Join(b.AppendBuffers(nil), nil)
		b.put(payload)
		if !bytes.Equal(bytes.Join(b.AppendBuffers(nil), nil), append(before, payload...)) {
			t.Fatal("wire changed after estimate overflow")
		}
		b.Recycle()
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
	for _, p := range parts {
		if !bytes.Equal(p, make([]byte, len(p))) {
			t.Fatal("payload retained in idle chunk")
		}
	}
}

type shortTransitWriter struct{}

func (shortTransitWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }
