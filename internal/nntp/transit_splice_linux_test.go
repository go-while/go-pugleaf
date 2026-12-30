package nntp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

func pairTCP(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	l, e := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	a, e := net.DialTCP("tcp4", nil, l.Addr().(*net.TCPAddr))
	if e != nil {
		t.Fatal(e)
	}
	b, e := l.AcceptTCP()
	if e != nil {
		a.Close()
		t.Fatal(e)
	}
	for _, c := range []*net.TCPConn{a, b} {
		c.SetDeadline(time.Now().Add(45 * time.Second))
		t.Cleanup(func() { c.Close() })
	}
	return a, b
}
func pipeReader(c *net.TCPConn) *ClientConnection {
	client := NewClientConnection(c, &NNTPServer{PureTransit: true}, false)
	client.transitHint = 1 << 20
	return client
}

// Exercise a failure after successful output including part of a captured span.
// The next reader must see the same article even while the first writer fails.
func TestTransitInterruptedFanout(t *testing.T) {
	for scenario, nlines := range []int{8201, 6200} {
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
				if e := x.SetWriteBuffer(bytes); e != nil {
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
			other, reader := send(128 << 10)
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

func TestTransitSocketBoundaries(t *testing.T) {
	a, b := pairTCP(t)
	c := pipeReader(b)
	const head = "Subject: test\r\n\r\n"
	line := strings.Repeat("x", 128) + "\r\n"
	large := strings.Repeat(line, 5700)
	tail := "..stuffed\r\n" + strings.Repeat("z", 1200) + "\x00\r\n"
	const next = "CHECK <next@example.invalid>"
	// Rejection must discard the entire first article. A following valid
	// article in the same read must survive release of the first pipe.
	input := head + large + ".\r\n" + head + large + tail + ".\r\n" + next + "\r\n" + head + large
	sent := make(chan error, 1)
	go func() {
		_, err := io.WriteString(a, input)
		if err == nil {
			err = a.CloseWrite()
		}
		sent <- err
	}()
	var body *models.TransitBody
	if _, _, err := c.readBlock(512<<10, &body); !errors.Is(err, ErrArticleTooLarge) || body != nil {
		t.Fatalf("reject: %v", err)
	}
	if _, _, err := c.readBlock(1<<20, &body); err != nil {
		t.Fatal(err)
	}
	if !body.HasNUL() || body.LongestLine() != 1201 || body.UnstuffedBytes() != len(large+tail)-1 {
		t.Fatal("body validation")
	}
	if !bytes.Equal(bytes.Join(body.AppendBuffers(nil), nil), []byte(large+tail)) {
		t.Fatal("body changed")
	}
	body.Recycle()
	if cmd, err := c.readCommandLine(); err != nil || cmd != next {
		t.Fatal(cmd, err)
	}
	body = nil
	if _, _, err := c.readBlock(1<<20, &body); err == nil || body != nil {
		t.Fatal("accepted truncated article")
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
}

func TestTransitSocketDelivery(t *testing.T) {
	a, b := pairTCP(t)
	c := pipeReader(b)
	raw := strings.Repeat(strings.Repeat("a", 128)+"\r\n", 5900)
	const next = "CHECK <next@example.invalid>"
	sent := make(chan error, 1)
	go func() {
		_, err := io.WriteString(a, "Subject: test\r\n\r\n"+raw+".\r\n"+next+"\r\n")
		sent <- err
	}()
	var body *models.TransitBody
	if _, _, err := c.readBlock(1<<20, &body); err != nil {
		t.Fatal(err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	defer body.Recycle()
	t.Logf("retained %d bytes", body.RetainedBytes())
	want := "Path: test\r\n\r\n" + raw + ".\r\n"
	for range 2 {
		x, y := pairTCP(t)
		go func() {
			n, err := newDeadlineConn(x, 0, 15*time.Second).writeTransit(x, nil, []string{"Path: test"}, body)
			if err == nil && n != len(want) {
				err = io.ErrShortWrite
			}
			x.CloseWrite()
			sent <- err
		}()
		got, err := io.ReadAll(io.LimitReader(y, int64(len(want)+1)))
		if e := <-sent; e != nil {
			t.Fatal(e)
		}
		if err != nil || string(got) != want {
			t.Fatalf("wrong frame %d: %v", len(got), err)
		}
	}
	if cmd, err := c.readCommandLine(); err != nil || cmd != next {
		t.Fatal(cmd, err)
	}
}

// A deadline owned by the close drain must not be reset by a direct read.
// Use an already expired deadline, never a race against elapsed time.
func TestTransitSocketReadStop(t *testing.T) {
	_, tcp := pairTCP(t)
	c := pipeReader(tcp)
	c.drainingReply = true
	b := models.NewTransitSocketBody(c.transitHint, tcp)
	defer b.Recycle()
	c.transitRead = b
	if err := tcp.SetReadDeadline(time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.textConn.R.Read(make([]byte, 64<<10)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
	if err := tcp.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.textConn.R.Read(make([]byte, 64<<10)); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("closed: %v", err)
	}
}
