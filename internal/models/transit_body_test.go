package models

import (
	"bytes"
	"testing"
)

func TestTransitBufferReuse(t *testing.T) {
	for _, size := range []int{4096, 65536, 768 << 10} {
		b := NewTransitBody(size)
		b.AppendWireLine([]byte("previous body\r\n"))
		old := b.data
		b.Recycle()
		if !bytes.Equal(old, make([]byte, len(old))) {
			t.Fatal("payload retained in idle buffer")
		}
		next := NewTransitBody(size)
		if next.Size() != 0 || next.Lines() != 0 || next.RetainedBytes() != size || &next.data[:1][0] != &old[0] {
			t.Fatalf("buffer of %d bytes was not reused empty", size)
		}
		next.AppendWireLine([]byte("abc\r\n"))
		if string(next.data) != "abc\r\n" {
			t.Fatal("reused payload changed")
		}
	}
	if bodyBuffers(1<<20+1) != nil {
		t.Fatal("unbounded buffer cached")
	}
}
