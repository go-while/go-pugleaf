package nntp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/peerstats"
)

// Test-only hook. A service fault invalidates the run, including any
// ambiguous failure after queue submission. Never retry a pending claim.
var overlapCommit = strings.Contains(os.Getenv("OH_OPT"), "l")
var flushWithCheck = strings.Contains(os.Getenv("OH_OPT"), "f")

type ohHistory struct {
	ack        string
	frame      [2 + 20 + 1 + 2 + 8*46 + 1]byte
	sock       net.Conn
	in         *bufio.Reader
	id, ticket string
	checks     [8]string
	offers     [8]bool
	count      int
}

func (h *ohHistory) close() {
	if h.sock != nil {
		h.sock.Close()
	}
}
func (h *ohHistory) call(s string) string {
	h.send(s)
	return h.read()
}
func (h *ohHistory) send(s string) {
	h.write(append(append(h.frame[:0], s...), '\n'))
}
func (h *ohHistory) write(frame []byte) {
	if h.sock == nil {
		conn, err := net.DialTimeout("unix", os.Getenv("HIST_SOCKET"), 5*time.Second)
		if err != nil {
			panic(err)
		}
		h.sock = conn
		h.in = bufio.NewReaderSize(conn, 256)
	}
	if err := h.sock.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		panic(err)
	}
	if ohMeasure {
		defer ohRecord(ohWrite, time.Now())
	}
	n, err := h.sock.Write(frame)
	if err != nil {
		panic(err)
	}
	if n != len(frame) {
		panic(io.ErrShortWrite)
	}
}
func (h *ohHistory) read() string {
	l, err := h.in.ReadSlice('\n')
	if err != nil {
		panic(err)
	}
	return string(l[:len(l)-1])
}
func (c *ClientConnection) ohDecision(id string, take bool) int {
	if !c.server.PureTransit || os.Getenv("HIST_SOCKET") == "" {
		return c.server.Processor.CheckMessageID(id)
	}
	h := &c.oh
	if take && h.id == id && h.ticket != "" {
		return history.CasePass
	}
	return h.result(id, h.call("R "+id))
}
func (h *ohHistory) result(id, reply string) int {
	switch reply {
	case "P":
		return history.CaseRetry
	case "D":
		return history.CaseDupes
	}
	ticket, ok := strings.CutPrefix(reply, "W ")
	n, err := strconv.ParseUint(ticket, 10, 64)
	if !ok || err != nil || n == 0 || h.ticket != "" {
		panic("unexpected history reply or second wanted CHECK")
	}
	h.id, h.ticket = id, ticket
	return history.CasePass
}
func (h *ohHistory) finish() {
	if ohMeasure {
		defer ohRecord(ohCommit, time.Now())
	}
	if h.call("C "+h.ticket) != "OK" {
		panic("history commit failed")
	}
	h.id, h.ticket = "", ""
}

// Look only at a complete buffered candidate. The normal command reader,
// dispatch, permission and ID checks still run on every line.
func (c *ClientConnection) ohBuffered() bool {
	r := c.textConn.R
	if r.Buffered() < 54 {
		return false
	}
	p, err := r.Peek(54)
	if err != nil || !bytes.Equal(p[:7], []byte("CHECK <")) || !bytes.Equal(p[51:], []byte(">\r\n")) {
		return false
	}
	for _, b := range p[7:51] {
		if b <= 32 || b >= 127 {
			return false
		}
	}
	return true
}

var readBurst = strings.Contains(os.Getenv("OH_FAST"), "c")

// Only take complete, valid commands already in the reader. A short,
// malformed or different next line belongs to the normal dispatcher.
func copyChecks(r *bufio.Reader, dst []string) int {
	const line = 54
	n := min(len(dst), r.Buffered()/line)
	if n == 0 {
		return 0
	}
	raw, _ := r.Peek(n * line)
	frame := string(raw)
	k := 0
	for ; k < n; k++ {
		v := frame[k*line:][:line]
		if v[:6] != "CHECK " || v[52:] != "\r\n" || !common.ValidMessageID(v[6:52]) {
			break
		}
		dst[k] = v[6:52]
	}
	if k > 0 {
		_, _ = r.Discard(k * line)
	}
	return k
}

func (c *ClientConnection) ohQueue(id string, offer bool) error {
	h := &c.oh
	if len(id) != 46 {
		return errors.New("unexpected fixture ID length")
	}
	h.checks[h.count] = id
	h.offers[h.count] = offer
	h.count++
	if readBurst && c.feedAllowed() && c.readGateOK("CHECK") && c.argCountOK("CHECK", []string{id}) {
		n := copyChecks(c.textConn.R, h.checks[h.count:])
		if n > 0 {
			s := c.server.Stats
			s.mux.Lock()
			s.commandCounts["CHECK"] += int64(n)
			s.mux.Unlock()
			for i := 0; i < n; i++ {
				h.offers[h.count] = c.peerStatsOffer(true, h.checks[h.count])
				h.count++
			}
		}
		return c.ohFlush()
	}
	if h.count < len(h.checks) && c.ohBuffered() {
		return nil
	}
	return c.ohFlush()
}

// Defer only while we have a complete CHECK in hand. A normal gate
// failure through sendResponse also calls flushCommit without a Q.
func (h *ohHistory) writeBatch() {
	b := h.frame[:0]
	if h.ack != "" {
		b = append(b, "C "...)
		b = append(b, h.ticket...)
		b = append(b, '\n')
	}
	if h.count != 0 {
		b = append(b, "Q "...)
		for _, id := range h.checks[:h.count] {
			b = append(b, id...)
		}
		b = append(b, '\n')
	}
	if len(b) > 0 {
		h.write(b)
	}
}

// The C frame precedes the Q frame on this same ordered stream. Wait
// for the actual commit result before writing the 239 or any CHECK reply.
func (c *ClientConnection) flushCommit() error {
	h := &c.oh
	if h.ack == "" {
		return nil
	}
	if h.count == 0 {
		h.writeBatch()
	}
	var started time.Time
	if ohMeasure {
		started = time.Now()
	}
	if h.read() != "OK" {
		panic("history commit failed")
	}
	if ohMeasure {
		ohRecord(ohCommit, started)
	}
	h.id, h.ticket = "", ""
	c.setWriteDeadline()
	_, err := c.textConn.W.WriteString("239 " + h.ack + "\r\n")
	h.ack = ""
	return err
}
func (c *ClientConnection) ohFlush() error {
	h := &c.oh
	if h.count == 0 {
		return nil
	}
	h.writeBatch()
	if err := c.flushCommit(); err != nil {
		return err
	}
	var started time.Time
	if ohMeasure {
		started = time.Now()
	}
	rest := h.read()
	if ohMeasure {
		ohRecord(ohQuery, started)
	}
	c.setWriteDeadline()
	w := c.textConn.W
	var totals peerstats.Counters
	defer func() { c.peerStatsAdd(totals) }()
	for i, id := range h.checks[:h.count] {
		part, tail, more := strings.Cut(rest, ",")
		if more != (i+1 < h.count) {
			return errors.New("invalid history result count")
		}
		rest = tail
		var code int
		var reason string
		switch h.result(id, part) {
		case history.CasePass:
			code, reason = 238, "Send article"
		case history.CaseDupes:
			code, reason = 438, "Not wanted"
		case history.CaseRetry:
			code, reason = 431, "Retry later"
		default:
			return errors.New("invalid history status")
		}
		totals.Add(peerFeedCounters(h.offers[i], code, 0, false))
		if flushWithCheck {
			b := strconv.AppendInt(w.AvailableBuffer(), int64(code), 10)
			b = append(b, ' ')
			b = append(b, id...)
			b = append(b, ' ')
			b = append(b, reason...)
			b = append(b, '\r', '\n')
			if _, err := w.Write(b); err != nil {
				return err
			}
		} else if _, err := fmt.Fprintf(w, "%d %s %s\r\n", code, id, reason); err != nil {
			return err
		}
		h.checks[i] = ""
	}
	h.count = 0
	return w.Flush()
}
