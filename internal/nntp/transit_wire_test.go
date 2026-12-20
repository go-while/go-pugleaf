package nntp

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

func TestTransitSubmitOwnership(t *testing.T) {
	for _, code := range []int{history.CasePass, history.CaseDupes, history.CaseRetry, history.CaseError} {
		proc := &hFakeProcessor{processResult: code}
		if code == history.CaseRetry {
			proc.processErr = common.ErrIntakeTemporary
		}
		c := &ClientConnection{server: &NNTPServer{PureTransit: true, Processor: proc}}
		wire := models.NewTransitBody(4096)
		wire.AppendWireLine([]byte("payload\r\n"))
		a := &models.Article{TransitBody: wire}
		got, err := c.submitFeedArticle(a, &wire)
		if got != code || err != proc.processErr || wire != nil {
			t.Fatalf("unexpected handoff: %d %v", got, err)
		}
		if code == history.CasePass {
			if a.TransitBody.Size() != 9 {
				t.Fatal("accepted payload was recycled")
			}
			a.TransitBody.Recycle()
		} else if a.TransitBody.RetainedBytes() != 0 {
			t.Fatal("unaccepted payload was retained")
		}
	}
}

func TestTransitErrorDelay(t *testing.T) {
	for _, pure := range []bool{false, true} {
		reg, _ := hPeerIP("")
		hs := newTestServer(t, hServerOpts{Proc: &hFakeProcessor{}, Peers: reg, PureTransit: pure, ErrorDelay: time.Millisecond})
		c := hs.dial(t)
		want := int64(1)
		if pure {
			want = 0
		}
		for _, tc := range []struct {
			cmd    string
			code   int
			delays int64
		}{
			{"CHECK", 501, want},
			{"MODE STREAM", 203, 0},
			{"AUTHINFO", 501, 1},
		} {
			before := hs.S.ErrorDelayCount()
			code, line := c.Cmd("%s", tc.cmd)
			if got := hs.S.ErrorDelayCount() - before; code != tc.code || got != tc.delays {
				t.Errorf("pure=%t %s: got %d %q and %d delays, want %d and %d", pure, tc.cmd, code, line, got, tc.code, tc.delays)
			}
		}
	}
}

func TestTransitWireBody(t *testing.T) {
	for body, want := range map[string]string{
		"":            "",
		".":           "..\r\n",
		".a\r\n..b\n": "..a\r\n...b\r\n\r\n",
		"\n":          "\r\n\r\n",
		"\xff\x80\r":  "\xff\x80\r\n",
	} {
		var buf bytes.Buffer
		w := bufio.NewWriterSize(&buf, 3)
		n, err := writeArticleLines(w, []string{"Path: test"}, body, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err = w.Flush(); err != nil {
			t.Fatal(err)
		}
		wire := "Path: test\r\n\r\n" + want + ".\r\n"
		if buf.String() != wire || n != len(wire) {
			t.Errorf("body %q got %q (%d bytes), want %q", body, buf.String(), n, wire)
		}
	}
}

// BenchmarkTransitWire measures framing to a buffered sink, excluding the
// network, CHECK negotiation, intake and other sender work.
func BenchmarkTransitWire(b *testing.B) {
	for name, lines := range map[string]int{"text": 32, "binary": 6144} {
		b.Run(name, func(b *testing.B) {
			body := strings.Repeat(strings.Repeat("x", 127)+"\n", lines)
			w := bufio.NewWriterSize(io.Discard, 64<<10)
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := writeArticleLines(w, []string{"Path: test"}, body, 0); err != nil {
					b.Fatal(err)
				}
				if err := w.Flush(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestTransitPackedInput(t *testing.T) {
	c, w := sessPipeConn(t)
	c.server.PureTransit = true
	c.setupTransitReader()
	go func() {
		_, _ = io.WriteString(w, "Subject: a\r\n\r\n..one\r\n\r\nlast\r\n.\r\n\r\nreplace\r\n.\r\n\r\n\r\n.\r\n\r\n.\r\nNEXT\r\n")
	}()
	check := func(wire *models.TransitBody, want string, lines, size int) {
		t.Helper()
		var b bytes.Buffer
		writer := bufio.NewWriterSize(&b, 5)
		n, err := writeTransfer(writer, nil, "", lines, wire)
		if err != nil || writer.Flush() != nil || b.String() != "\r\n"+want+".\r\n" || n != b.Len() {
			t.Fatalf("got %q (%d) want body %q, err=%v", b.String(), n, want, err)
		}
		if lines == 0 && wire != nil || lines != 0 && (wire == nil || wire.Lines() != lines || wire.UnstuffedBytes() != size) {
			t.Fatalf("line count or size, want %d/%d", lines, size)
		}
	}
	var first *models.TransitBody
	if _, _, err := c.readBlock(0, &first); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body  string
		lines int
	}{{"replace\r\n", 1}, {"\r\n", 1}, {"", 0}} {
		var next *models.TransitBody
		if _, _, err := c.readBlock(0, &next); err != nil {
			t.Fatal(err)
		}
		check(next, tc.body, tc.lines, len(tc.body))
	}
	check(first, "..one\r\n\r\nlast\r\n", 3, 14)
	if line, err := c.readCommandLine(); err != nil || line != "NEXT" {
		t.Fatalf("next command %q %v", line, err)
	}
}

func TestTransitBufferedBody(t *testing.T) {
	const head = "Subject: test\r\n\r\n"
	const tail = ".single\r\nbare\nextra\r\r\n"
	const normalized = "..single\r\nbare\r\nextra\r\n"
	// Span multiple socket refills and body chunks. Count stuffing dots
	// against the drain limit only, even when the last batch is cut short.
	const repeats = 3000
	body := strings.Repeat(".."+strings.Repeat("x", 125)+"\r\n", repeats)
	input := head + body + tail + ".\r\nNEXT\r\n"
	limit := int64(len(head) + len(body) - repeats + len(tail))
	for _, maxBytes := range []int64{limit, limit - 1} {
		c := &ClientConnection{server: &NNTPServer{PureTransit: true}, textConn: new(textproto.Conn)}
		c.textConn.R = bufio.NewReaderSize(strings.NewReader(input), 128<<10)
		var wire *models.TransitBody
		_, _, err := c.readBlock(maxBytes, &wire)
		if maxBytes == limit {
			if err != nil || wire == nil || wire.Lines() != repeats+3 || wire.LongestLine() != 126 ||
				string(bytes.Join(wire.AppendBuffers(nil), nil)) != body+normalized {
				t.Fatalf("buffered intake at byte limit: %v", err)
			}
			wire.Recycle()
		} else if err != ErrArticleTooLarge || wire != nil {
			t.Fatalf("over byte limit: %v", err)
		}
		if next, err := c.readCommandLine(); err != nil || next != "NEXT" {
			t.Fatalf("next command %q, err=%v", next, err)
		}
	}
}

type transitInputConn struct {
	transitDrainConn
	src    *strings.Reader
	direct bool
}

func (c *transitInputConn) Read(p []byte) (int, error) {
	c.direct = c.direct || len(p) > 64<<10
	n, err := c.src.Read(p)
	if c.src.Len() == 0 {
		err = io.EOF // including the final read with data
	}
	return n, err
}

func TestTransitDirectInput(t *testing.T) {
	const head = "Subject: test\r\n\r\n"
	line := ".." + strings.Repeat("x", 126) + "\r\n"
	for _, pad := range []int{0, 1, 2, 63, 107, 108, 109, 110, 111, 128} {
		body := strings.Repeat("x", pad) + "\r\n" + strings.Repeat(line, 850)
		input := head + body + ".\r\nTAKETHIS <next@invalid>\r\n" + head + strings.Repeat(line, 1000) + ".bare\n.\r\nQUIT\r\n"
		conn := &transitInputConn{src: strings.NewReader(input)}
		c := NewClientConnection(conn, &NNTPServer{PureTransit: true}, false)
		c.transitHint = 1 << 20
		for i, want := range []string{body, strings.Repeat(line, 1000) + "..bare\r\n"} {
			var b *models.TransitBody
			_, _, err := c.readBlock(1<<20, &b)
			if err != nil || b == nil || !conn.direct || string(bytes.Join(b.AppendBuffers(nil), nil)) != want {
				t.Fatalf("pad %d body %d direct=%v err=%v", pad, i, conn.direct, err)
			}
			b.Recycle()
			wantCmd := []string{"TAKETHIS <next@invalid>", "QUIT"}[i]
			if cmd, err := c.readCommandLine(); err != nil || cmd != wantCmd {
				t.Fatalf("pad %d command %q err=%v", pad, cmd, err)
			}
		}
		if _, err := c.readCommandLine(); err != io.EOF {
			t.Fatalf("lost read error: %v", err)
		}
	}
}

func TestTransitArticleLineLimit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pure        bool
		head, total int
		wantErr     error
	}{
		{"transit at limit", true, 1, MaxReadLinesArticle, nil},
		{"transit over limit", true, 1, MaxReadLinesArticle + 1, ErrArticleTooLarge},
		{"too many headers", true, 1025, 1027, ErrArticleTooLarge},
		{"ordinary at limit", false, 1, 16384, nil},
		{"ordinary over limit", false, 1, 16385, ErrArticleTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The blank separator counts toward the article limit, the final dot does not.
			n := tc.total - tc.head - 1
			input := strings.Repeat("X: a\r\n", tc.head) + "\r\n" + strings.Repeat("x\r\n", n) + ".\r\nNEXT\r\n"
			c := &ClientConnection{server: &NNTPServer{PureTransit: tc.pure}, textConn: new(textproto.Conn)}
			if tc.pure {
				c.textConn.R = bufio.NewReaderSize(strings.NewReader(input), 128<<10)
			} else {
				c.textConn.R = bufio.NewReader(strings.NewReader(input))
			}
			var wire *models.TransitBody
			_, body, err := c.readBlock(1<<20, &wire)
			if err != tc.wantErr {
				t.Fatalf("readBlock: got %v, want %v", err, tc.wantErr)
			}
			if err == nil && tc.pure && (wire == nil || wire.Lines() != n) {
				t.Fatalf("expected %d packed body lines", n)
			}
			if err == nil && !tc.pure && len(body) != n {
				t.Fatalf("got %d body lines, want %d", len(body), n)
			}
			if line, err := c.readCommandLine(); err != nil || line != "NEXT" {
				t.Fatalf("next command %q, err=%v", line, err)
			}
		})
	}
}

func TestTransitBoundedCommand(t *testing.T) {
	r := bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", commandLineHardLimit)+"NEXT\r\n"), 128<<10)
	if _, err := readBoundedCommand(r); err != errCommandOverflow {
		t.Fatal(err)
	}
	if got, err := readBoundedCommand(r); err != nil || string(got) != "NEXT\r\n" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestTransitBodyChecks(t *testing.T) {
	b := models.NewTransitBody(0)
	b.AppendWireLine([]byte(".." + strings.Repeat("x", 997) + "\r\n"))
	if b.LongestLine() != 998 || b.HasNUL() {
		t.Fatal("legal stuffed line")
	}
	b.AppendWireLine([]byte(strings.Repeat("x", 998) + "\x00\n"))
	if b.LongestLine() != 999 || !b.HasNUL() {
		t.Fatal("invalid body")
	}
}

func TestTransitBodyFraming(t *testing.T) {
	b := models.NewTransitBody(0)
	for _, line := range []string{"a\n", ".a\n", "...b\r\n", "\r\n", "\xff\r\n"} {
		b.AppendWireLine([]byte(line))
	}
	var dst bytes.Buffer
	n, err := b.WriteTo(&dst)
	if err != nil || int(n) != b.Size() || dst.String() != "a\r\n..a\r\n...b\r\n\r\n\xff\r\n" {
		t.Fatalf("wire body %q, n=%d err=%v", dst.String(), n, err)
	}
}

// Write the same multi-chunk article twice. Consuming the first vector must
// not change the body shared with another sender.
func TestTransitWriteVector(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	sock, err := net.DialTimeout("tcp", l.Addr().String(), hDeadline)
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	peer, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.SetReadDeadline(time.Now().Add(hDeadline)); err != nil {
		t.Fatal(err)
	}
	dc := newDeadlineConn(sock, 0, hDeadline)
	var ctr byteCounters
	dc.setCounters(&ctr)
	c := &BackendConn{dconn: dc, TextConn: textproto.NewConn(dc)}
	line := []byte(".." + strings.Repeat("x", 127) + "\r\n")
	body := models.NewTransitBody(768 << 10)
	defer body.Recycle()
	for range 6000 {
		body.AppendWireLine(line)
	}
	article := &models.Article{TransitBody: body}
	headers := []string{"Path: test", ".test: value"}
	want := []byte("Path: test\r\n..test: value\r\n\r\n" + strings.Repeat(string(line), 6000) + ".\r\n")
	done := make(chan error, 1)
	got := make([]byte, 2*len(want))
	go func() { _, e := io.ReadFull(peer, got); done <- e }()
	checkReleased := func() {
		t.Helper()
		if len(dc.writeVec) < 4 {
			t.Fatal("expected multiple chunks plus headers and terminator")
		}
		for _, p := range dc.writeVec {
			if p != nil {
				t.Fatal("writer retained article")
			}
		}
	}
	for range 2 {
		n, e := c.writeFeedTransfer(headers, article)
		if e != nil || n != len(want) {
			t.Fatalf("write: %d, %v", n, e)
		}
		checkReleased()
	}
	if err := <-done; err != nil || !bytes.Equal(got, bytes.Repeat(want, 2)) {
		t.Fatalf("wire mismatch: %v", err)
	}
	if ctr.txRaw.Load() != int64(len(got)) || ctr.txWire.Load() != int64(len(got)) {
		t.Fatal("wrong byte counters")
	}
	article.MessageID = "<body@invalid>"
	cmd := "TAKETHIS " + article.MessageID + CRLF
	frame := append([]byte(cmd), want...)
	receive := make([]byte, len(frame))
	go func() { _, e := io.ReadFull(peer, receive); done <- e }()
	id, n, err := c.writeTakeThis(headers, article)
	if err != nil || n != len(want) || id != 0 {
		t.Fatalf("TAKETHIS command %d article bytes %d: %v", id, n, err)
	}
	if err := <-done; err != nil || !bytes.Equal(receive, frame) {
		t.Fatalf("TAKETHIS wire mismatch: %v", err)
	}
	checkReleased()
	if total := int64(len(got) + len(frame)); ctr.txRaw.Load() != total || ctr.txWire.Load() != total {
		t.Fatal("TAKETHIS byte counters omitted the command")
	}

	// A pending command must stay ahead of the transfer, even on bare TCP.
	// After a transport upgrade, every byte must pass through the wrapper.
	tiny := models.NewTransitBody(64)
	defer tiny.Recycle()
	tiny.AppendWireLine([]byte("body\r\n"))
	article.TransitBody = tiny
	for _, prefix := range []string{"command\r\n", ""} {
		if prefix == "" {
			dc.swapConn(struct{ net.Conn }{sock})
		}
		dc.writeVec = nil
		w := c.TextConn.W
		if _, err := w.WriteString(prefix); err != nil {
			t.Fatal(err)
		}
		frame := prefix + "\r\nbody\r\n.\r\n"
		if _, err := c.writeFeedTransfer(nil, article); err != nil || dc.writeVec != nil || w.Buffered() != len(frame) {
			t.Fatalf("expected buffered transfer: %v", err)
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(peer, got[:len(frame)]); err != nil || string(got[:len(frame)]) != frame {
			t.Fatalf("buffered wire mismatch: %v", err)
		}
		if _, err := w.WriteString(prefix); err != nil {
			t.Fatal(err)
		}
		id++
		next, n, err := c.writeTakeThis(nil, article)
		if err != nil || next != id || n != len(frame)-len(prefix) || dc.writeVec != nil {
			t.Fatalf("buffered TAKETHIS %d bytes %d: %v", next, n, err)
		}
		wantFrame := prefix + cmd + frame[len(prefix):]
		if _, err := io.ReadFull(peer, got[:len(wantFrame)]); err != nil || string(got[:len(wantFrame)]) != wantFrame {
			t.Fatalf("buffered TAKETHIS wire mismatch: %v", err)
		}
	}

	// Force writev itself to fail, before it consumes any descriptors.
	sock.Close()
	dc = newDeadlineConn(sock, 0, 0)
	c = &BackendConn{dconn: dc, TextConn: textproto.NewConn(dc)}
	article.TransitBody = body
	if n, err := c.writeFeedTransfer(headers, article); err == nil || n != 0 {
		t.Fatalf("write on closed socket: %d, %v", n, err)
	}
	checkReleased()
}
