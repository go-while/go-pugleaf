package nntp

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

type ohCapture struct {
	net.Conn
	out    bytes.Buffer
	writes int
}

func (c *ohCapture) SetDeadline(time.Time) error { return nil }
func (c *ohCapture) Write(p []byte) (int, error) { c.writes++; return c.out.Write(p) }
func TestOhioOrderedBatch(t *testing.T) {
	for _, commit := range []bool{false, true} {
		for n := 0; n <= 8; n++ {
			c := &ohCapture{}
			h := ohHistory{sock: c, count: n}
			want := ""
			if commit {
				h.ack = "ok"
				h.ticket = "18446744073709551615"
				want = "C " + h.ticket + "\n"
			}
			if n > 0 {
				want += "Q "
				for i := range n {
					h.checks[i] = "<" + strings.Repeat(string(byte('a'+i)), 44) + ">"
					want += h.checks[i]
				}
				want += "\n"
			}
			h.writeBatch()
			if c.out.String() != want || c.writes > 1 {
				t.Fatalf("commit=%v n=%d writes=%d", commit, n, c.writes)
			}
		}
	}
}
func TestOhioBoundedCommands(t *testing.T) {
	for _, n := range []int{0, 52, 510, 511, 4094, 4095, 4096, 4097, 8200} {
		line := strings.Repeat("x", n) + "\n"
		r := bufio.NewReaderSize(io.MultiReader(strings.NewReader(line[:n/2]), strings.NewReader(line[n/2:]+"NEXT\r\n")), 4097)
		raw, err := readBoundedCommand(r)
		if n >= 4096 {
			if err != errCommandOverflow {
				t.Fatal(n, err)
			}
			continue
		}
		if err != nil || string(raw) != line {
			t.Fatal(n, err)
		}
		if raw, err = readBoundedCommand(r); err != nil || string(raw) != "NEXT\r\n" {
			t.Fatal(n, err)
		}
	}
}
