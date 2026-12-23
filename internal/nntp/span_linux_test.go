package nntp

import (
	"bytes"
	"fmt"
	"github.com/go-while/go-pugleaf/internal/models"
	"golang.org/x/sys/unix"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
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
func TestPipeEarlyRelease(t *testing.T) {
	if os.Getenv("PUG_SPAN") == "" {
		t.Skip("pipe mode")
	}
	for _, size := range []int{1200, 6144, 9400} {
		var buf strings.Builder
		for i := 0; i < size; i++ {
			fmt.Fprintf(&buf, "%08d%s\r\n", i, strings.Repeat("x", 120))
		}
		body := buf.String()
		input := "Subject: test\r\n\r\n" + body + ".\r\nNEXT\r\n"
		a, b := pairTCP(t)
		done := make(chan error, 1)
		go func() { _, e := io.WriteString(a, input); done <- e }()
		c := pipeReader(b)
		var wire *models.TransitBody
		_, _, err := c.readBlock(2<<20, &wire)
		if err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got, e := c.readCommandLine(); got != "NEXT" || e != nil {
			t.Fatal(got, e)
		}
		if string(bytes.Join(wire.AppendBuffers(nil), nil)) != body {
			t.Fatal("scan")
		}
		x, y := pairTCP(t)
		// Drain neither endpoint until the first socket has queued the complete
		// small article, then overwrite the Go backing before reading any reply.
		if size == 1200 {
			x.SetWriteBuffer(1 << 20)
			y.SetReadBuffer(1 << 20)
			head := []string{"Path: test"}
			start := spanBytes.Load()
			want := []byte("Path: test\r\n\r\n" + body + ".\r\n")
			n, e := newDeadlineConn(x, 0, 5*time.Second).writeTransit(x, nil, head, wire)
			if e != nil || n != len(want) {
				t.Fatal(n, e)
			}
			if spanBytes.Load() <= start {
				t.Fatal("no spliced prefix")
			}
			for _, buf := range wire.AppendBuffers(nil) {
				clear(buf)
			}
			wire.Recycle()
			got := make([]byte, len(want))
			if _, e := io.ReadFull(y, got); e != nil || !bytes.Equal(got, want) {
				t.Fatal("changed queued data", e)
			}
			continue
		}
		// Race two independent fanout readers. Only one can take the pipe.
		start := spanSends.Load()
		x2, y2 := pairTCP(t)
		var wg sync.WaitGroup
		want := []byte("Path: test\r\n\r\n" + body + ".\r\n")
		for _, z := range [][2]*net.TCPConn{{x, y}, {x2, y2}} {
			z[0].SetWriteBuffer(32768)
			wg.Go(func() {
				n, e := newDeadlineConn(z[0], 0, 10*time.Second).writeTransit(z[0], nil, []string{"Path: test"}, wire)
				if e != nil || n != len(want) {
					t.Error("short write", n, e)
				}
			})
			wg.Go(func() {
				got := make([]byte, len(want))
				_, e := io.ReadFull(z[1], got)
				if e != nil || !bytes.Equal(got, want) {
					t.Error("fanout bytes", e)
				}
			})
		}
		wg.Wait()
		if spanSends.Load()-start != 1 {
			t.Fatal("fanout span count", spanSends.Load()-start)
		}
		wire.Recycle()
	}
}
func TestPipeBoundaries(t *testing.T) {
	sample := strings.Repeat(".."+strings.Repeat("k", 126)+"\r\n", 3200)
	for _, end := range []string{"", "x\n", "..y\r\n", ".z\r\n", "odd\r\r\n", strings.Repeat("v", 40000) + "\r\n"} {
		a, b := pairTCP(t)
		data := "Subject: test\r\n\r\n" + sample + end + ".\r\nNEXT\r\n"
		go func() { io.WriteString(a, data); a.CloseWrite() }()
		c := pipeReader(b)
		var wire *models.TransitBody
		_, _, err := c.readBlock(2<<20, &wire)
		if err != nil {
			t.Fatal(err)
		}
		wantEnd := end
		switch end {
		case "x\n":
			wantEnd = "x\r\n"
		case ".z\r\n":
			wantEnd = "..z\r\n"
		case "odd\r\r\n":
			wantEnd = "odd\r\n"
		}
		want := []byte("\r\n" + sample + wantEnd + ".\r\n")
		x, y := pairTCP(t)
		done := make(chan error, 1)
		go func() {
			_, e := newDeadlineConn(x, 0, 5*time.Second).writeTransit(x, nil, nil, wire)
			x.CloseWrite()
			done <- e
		}()
		got, e := io.ReadAll(y)
		if err := <-done; err != nil || e != nil || !bytes.Equal(got, want) {
			t.Fatal("normalization", len(got), len(want), e, err)
		}
		wire.Recycle()
		if cmd, e := c.readCommandLine(); e != nil || cmd != "NEXT" {
			t.Fatal(cmd, e)
		}
	}
}
func TestPipeStream(t *testing.T) {
	a, b := pairTCP(t)
	x, y := pairTCP(t)
	c := pipeReader(b)
	dc := newDeadlineConn(x, 0, 10*time.Second)
	const count = 3200
	var src bytes.Buffer
	for i := 0; i < 6144; i++ {
		line := fmt.Sprintf("%08d%s", i, strings.Repeat(string(byte('A'+i%26)), 120))
		if i%89 == 0 {
			line = ".." + line[2:]
		}
		src.WriteString(line + "\r\n")
	}
	body := src.Bytes()
	input := append(append([]byte("Subject: test\r\n\r\n"), body...), ".\r\n"...)
	expect := input[len("Subject: test\r\n"):]
	got := make([]byte, len(expect))
	start := spanBytes.Load()
	fd, e := unix.MemfdCreate("static", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if e != nil {
		t.Fatal(e)
	}
	f := os.NewFile(uintptr(fd), "static")
	defer f.Close()
	if n, e := f.Write(input); e != nil || n != len(input) {
		t.Fatal(n, e)
	}
	if _, e := unix.FcntlInt(f.Fd(), unix.F_ADD_SEALS, unix.F_SEAL_WRITE|unix.F_SEAL_GROW|unix.F_SEAL_SHRINK|unix.F_SEAL_SEAL); e != nil {
		t.Fatal(e)
	}
	var ru0, ru1 syscall.Rusage
	if e := syscall.Getrusage(syscall.RUSAGE_SELF, &ru0); e != nil {
		t.Fatal(e)
	}
	before := time.Now()
	done := make(chan error, 2)
	go func() {
		for i := 0; i < count; i++ {
			if _, e := f.Seek(0, 0); e != nil {
				done <- e
				return
			}
			if n, e := a.ReadFrom(f); e != nil || n != int64(len(input)) {
				done <- fmt.Errorf("source %d %v", n, e)
				return
			}
		}
		done <- nil
	}()
	go func() {
		for i := 0; i < count; i++ {
			if _, e := io.ReadFull(y, got); e != nil || !bytes.Equal(got, expect) {
				done <- fmt.Errorf("read %d %v", i, e)
				return
			}
		}
		done <- nil
	}()
	for i := 0; i < count; i++ {
		var wire *models.TransitBody
		_, _, e := c.readBlock(2<<20, &wire)
		if e != nil || wire.Size() != len(body) || wire.Lines() != 6144 {
			t.Fatal("readBlock", i, e)
		}
		n, e := dc.writeTransit(x, nil, nil, wire)
		if e != nil || n != len(expect) {
			t.Fatal("write", n, e)
		}
		wire.Recycle()
	}
	for range 2 {
		if e := <-done; e != nil {
			t.Fatal(e)
		}
	}
	elapsed := time.Since(before).Seconds()
	if e := syscall.Getrusage(syscall.RUSAGE_SELF, &ru1); e != nil {
		t.Fatal(e)
	}
	fmt.Printf("COST %d %d %d %d\n", ru1.Utime.Nano()-ru0.Utime.Nano(), ru1.Stime.Nano()-ru0.Stime.Nano(), ru1.Maxrss, ru1.Minflt-ru0.Minflt)
	total := count * len(body)
	fmt.Printf("STREAM %q %d %d %.5f %.3f\n", os.Getenv("PUG_SPAN"), total, spanBytes.Load()-start, elapsed, float64(total)*8/elapsed/1e9)
}

func TestPipeDropAndLimit(t *testing.T) {
	a, b := pairTCP(t)
	c := pipeReader(b)
	data := strings.Repeat(strings.Repeat("z", 128)+"\r\n", 1200)
	const N = 40
	frame := "Subject: test\r\n\r\n" + data + ".\r\n"
	go func() {
		for range N + 1 {
			if _, e := io.WriteString(a, frame); e != nil {
				return
			}
		}
		io.WriteString(a, "NEXT\r\n")
		a.CloseWrite()
	}()
	kept := make([]*models.TransitBody, N)
	for i := range kept {
		_, _, e := c.readBlock(1<<20, &kept[i])
		if e != nil || kept[i].Size() != len(data) {
			t.Fatal(i, e)
		}
	}
	count := 0
	for _, b := range kept {
		if _, _, ok := b.PipeSpan(); ok {
			count++
		}
	}
	if count < 1 || count > 32 {
		t.Fatal("pipe limit", count)
	}
	for _, wire := range kept {
		wire.Recycle()
	}
	var more *models.TransitBody
	_, _, e := c.readBlock(128<<10, &more)
	if e != ErrArticleTooLarge || more != nil {
		t.Fatal("oversize", e)
	}
	if cmd, e := c.readCommandLine(); e != nil || cmd != "NEXT" {
		t.Fatal(cmd, e)
	}
	t.Log("pipes used", count, "of", N)
}
func TestPipeRetry(t *testing.T) {
	a, b := pairTCP(t)
	c := pipeReader(b)
	frame := "Subject: test\r\n\r\n" + strings.Repeat(strings.Repeat("j", 128)+"\r\n", 6144) + ".\r\n"
	go func() { io.WriteString(a, frame); a.CloseWrite() }()
	var body *models.TransitBody
	if _, _, e := c.readBlock(1<<20, &body); e != nil {
		t.Fatal(e)
	}
	defer body.Recycle()
	x, y := pairTCP(t)
	x.Close()
	y.Close()
	if _, e := newDeadlineConn(x, 0, 0).writeTransit(x, nil, nil, body); e == nil {
		t.Fatal("closed connection")
	}
	if _, _, ok := body.PipeSpan(); ok {
		t.Fatal("duplicate ownership")
	}
	u, v := pairTCP(t)
	ch := make(chan error, 1)
	go func() {
		_, e := newDeadlineConn(u, 0, 5*time.Second).writeTransit(u, nil, nil, body)
		u.CloseWrite()
		ch <- e
	}()
	got, e := io.ReadAll(v)
	if err := <-ch; err != nil || e != nil || string(got) != frame[len("Subject: test\r\n"):] {
		t.Fatal("retry", e, err)
	}
}

func TestPipeTail(t *testing.T) {
	a, b := pairTCP(t)
	c := pipeReader(b)
	var frames []string
	var stream strings.Builder
	for i, n := range []int{5200, 6049, 6299, 6302, 6303, 6304, 6553, 7200, 1, 1, 9500, 5800} {
		body := strings.Repeat(strings.Repeat(string(byte('a'+i)), 128)+"\r\n", n)
		frames = append(frames, body)
		stream.WriteString("Subject: tail\r\n\r\n" + body + ".\r\n")
	}
	stream.WriteString("NEXT\r\n")
	go func() { io.WriteString(a, stream.String()); a.CloseWrite() }()
	x, y := pairTCP(t)
	for i, want := range frames {
		var wire *models.TransitBody
		_, _, err := c.readBlock(2<<20, &wire)
		if err != nil || wire.Size() != len(want) || wire.Lines() != len(want)/130 || wire.RetainedBytes() < wire.Size() {
			t.Fatal("parsed", i, err)
		}
		if got := bytes.Join(wire.AppendBuffers(nil), nil); string(got) != want {
			t.Fatal("backing bytes", i)
		}
		out := []byte("\r\n" + want + ".\r\n")
		result := make(chan error, 1)
		go func() { _, e := newDeadlineConn(x, 0, 5*time.Second).writeTransit(x, nil, nil, wire); result <- e }()
		got := make([]byte, len(out))
		if _, e := io.ReadFull(y, got); e != nil || !bytes.Equal(got, out) {
			t.Fatal("wire bytes", i, e)
		}
		if e := <-result; e != nil {
			t.Fatal(i, e)
		}
		wire.Recycle()
	}
	if cmd, e := c.readCommandLine(); e != nil || cmd != "NEXT" {
		t.Fatal(cmd, e)
	}
}
