package nntp

import (
	"bytes"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

// Exercise a failure after successful output including part of a captured span.
// The next reader must see the same article even while the first writer fails.
func TestOhioInterruptedFanout(t *testing.T) {
	for scenario, nlines := range []int{8201, 18000, 80000, 6200, 11500} {
		t.Run(fmt.Sprint(scenario), func(t *testing.T) {
			a, b := pairTCP(t)
			var wire strings.Builder
			for i := range nlines {
				width := 120
				if i%29 == 0 {
					width = 83
				}
				fmt.Fprintf(&wire, "%08d%s\r\n", i, strings.Repeat(string(byte('a'+(scenario+i)%26)), width))
			}
			raw := wire.String()
			input := "Subject: example\r\n\r\n" + raw + ".\r\nNEXT\r\n"
			sent := make(chan error, 1)
			go func() {
				for step := 0; len(input) > 0; step++ {
					k := min(len(input), []int{1, 8191, 130003, 65535, 65667, 400009}[step%6])
					n, e := io.WriteString(a, input[:k])
					if e != nil {
						sent <- e
						return
					}
					input = input[n:]
				}
				sent <- a.CloseWrite()
			}()
			c := pipeReader(b)
			var body *models.TransitBody
			_, _, err := c.readBlock(11<<20, &body)
			if err != nil {
				t.Fatal(err)
			}
			if e := <-sent; e != nil {
				t.Fatal(e)
			}
			if body.Size() != len(raw) || body.Lines() != nlines {
				t.Fatalf("size=%d lines=%d", body.Size(), body.Lines())
			}
			if cmd, e := c.readCommandLine(); e != nil || cmd != "NEXT" {
				t.Fatal(cmd, e)
			}
			headers := []string{"Path: interrupted.invalid"}
			expected := []byte(headers[0] + "\r\n\r\n" + raw + ".\r\n")
			send := func(bytes int) (chan error, io.ReadCloser) {
				x, y := pairTCP(t)
				if e := setTCPWriteBuffer(x, bytes); e != nil {
					t.Fatal(e)
				}
				if e := y.SetReadBuffer(32768); e != nil {
					t.Fatal(e)
				}
				done := make(chan error, 1)
				go func() {
					n, e := newDeadlineConn(x, 0, 15*time.Second).writeTransit(x, nil, headers, body)
					if e == nil && n != len(expected) {
						e = io.ErrShortWrite
					}
					x.CloseWrite()
					done <- e
				}()
				return done, y
			}
			failed, recipient := send(16384)
			prefix := make([]byte, 95003)
			if _, e := io.ReadFull(recipient, prefix); e != nil || !bytes.Equal(prefix, expected[:len(prefix)]) {
				t.Fatal("partial prefix", e)
			}
			if _, _, ok := body.PipeSpan(); ok {
				t.Fatal("second ownership of pipe")
			}
			other, reader := send(128 << 10)
			runtime.GC()
			recipient.Close()
			if err := <-failed; err == nil {
				t.Fatal("missing write failure")
			}
			check := func(ch chan error, r io.ReadCloser) {
				got, e := io.ReadAll(io.LimitReader(r, int64(len(expected)+1)))
				if err := <-ch; err != nil {
					t.Fatal(err)
				}
				if e != nil || !bytes.Equal(got, expected) {
					t.Fatalf("mismatch at %d bytes: %v", len(got), e)
				}
			}
			check(other, reader)
			check(send(128 << 10))
			if !bytes.Equal(bytes.Join(body.AppendBuffers(nil), nil), []byte(raw)) {
				t.Fatal("backing bytes changed")
			}
			body.Recycle()
		})
	}
}
