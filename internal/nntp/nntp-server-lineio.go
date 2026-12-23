package nntp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

const (
	// DefaultMaxCommandLineBytes is the longest accepted command line including
	// CRLF (RFC 3977 §3.1). A longer line that ends within commandLineHardLimit
	// gets 501 and the session continues.
	DefaultMaxCommandLineBytes = 512
	// commandLineHardLimit is the size of the bufio.Reader of textproto.NewConn:
	// a line without LF within it gets 400 and the connection is closed.
	commandLineHardLimit = 4096
	// DefaultMaxArticleBytes is the article size limit when Config.NNTP.MaxArtSize <= 0.
	DefaultMaxArticleBytes int64 = 1 << 20
)

var (
	errQuit            = errors.New("client quit")
	errCommandTooLong  = errors.New("command line too long")
	errCommandOverflow = errors.New("command line without line end within the read buffer")

	// ErrArticleTooLarge: the article exceeded the byte limit or the line caps; it
	// was read up to its terminator and discarded, the connection is in sync.
	ErrArticleTooLarge = errors.New("article too large")
	// ErrArticleDrainLimit: the article exceeded the drain bound before its
	// terminator; the connection is not in sync and must be closed.
	ErrArticleDrainLimit = errors.New("article too large to drain")
)

// maxArticleDrainBytes is how many bytes readArticleBlock reads (and discards)
// for an oversized article before giving up: max(4×limit, 1 MiB), at most 64 MiB.
func maxArticleDrainBytes(limit int64) int64 {
	const floor, ceiling = 1 << 20, 64 << 20
	if limit > ceiling/4 {
		return ceiling
	}
	d := 4 * limit
	if d < floor {
		d = floor
	}
	return d
}

// MaxArticleBytes is the article size limit of this server: the value of the size source
// (SetArticleSizeSource) when it has one, else Config.NNTP.MaxArtSize, or
// DefaultMaxArticleBytes when that is <= 0 or there is no config.
func (s *NNTPServer) MaxArticleBytes() int64 {
	if s == nil {
		return DefaultMaxArticleBytes
	}
	if fn := s.artSize.Load(); fn != nil {
		if n, ok := (*fn)(); ok && n > 0 {
			return n
		}
	}
	if s.Config != nil && s.Config.NNTP.MaxArtSize > 0 {
		return int64(s.Config.NNTP.MaxArtSize)
	}
	return DefaultMaxArticleBytes
}

// SetArticleSizeSource makes MaxArticleBytes follow fn (nntp-server: the admin setting
// "Article Size Limit" when -maxartsize is not given). fn is called for every article, so it
// must be cheap (the config cache); when it reports false, Config.NNTP.MaxArtSize applies.
// nil removes the source.
func (s *NNTPServer) SetArticleSizeSource(fn func() (int64, bool)) {
	if fn == nil {
		s.artSize.Store(nil)
		return
	}
	s.artSize.Store(&fn)
}

// feedArticleBytes is the size limit of an article a peer feeds on this connection (IHAVE,
// TAKETHIS): the peer's in_max_size when it has one, else the server limit.
func (c *ClientConnection) feedArticleBytes() int64 {
	if c.peer != nil && c.peer.InMaxSize > 0 {
		return c.peer.InMaxSize
	}
	return c.server.MaxArticleBytes()
}

// Refresh the idle deadline on each socket read, including for a line
// split over multiple reads. Do not touch the socket for a buffered line.
type transitReader struct{ c *ClientConnection }

func (r transitReader) Read(p []byte) (int, error) {
	if len(r.c.transitTail) > 0 {
		n := copy(p, r.c.transitTail[r.c.transitOffset:])
		r.c.transitOffset += n
		if r.c.transitOffset == len(r.c.transitTail) {
			r.c.transitTail = r.c.transitTail[:0]
			r.c.transitOffset = 0
		}
		return n, nil
	}
	if err := r.c.transitErr; err != nil {
		r.c.transitErr = nil
		return 0, err
	}
	if !r.c.drainingReply {
		r.c.UpdateDeadlines()
	}
	if b := r.c.pipeBody; b != nil {
		if tcp, ok := r.c.conn.(*net.TCPConn); ok {
			if ohMeasure {
				defer ohRecord(ohPipe, time.Now())
			}
			return b.PipeRead(tcp, p)
		}
	}
	return r.c.conn.Read(p)
}

// Called only on a fresh connection, including immediately after STARTTLS.
var readerSize = map[string]int{"4": 4097, "8": 8192, "16": 16384}[os.Getenv("PUG_READER")]
var carryBytes atomic.Int64

func (c *ClientConnection) setupTransitReader() {
	if c.server != nil && c.server.PureTransit {
		c.transitTail, c.transitOffset, c.transitErr = nil, 0, nil
		if tcp, ok := c.conn.(*net.TCPConn); ok {
			mode := os.Getenv("OH_OPT")
			n := 0
			switch {
			case strings.Contains(mode, "d"):
				n = 128 << 10
			case strings.Contains(mode, "n"):
				n = 512 << 10
			case strings.Contains(mode, "o"):
				n = 2 << 20
			}
			if n > 0 {
				if err := tcp.SetReadBuffer(n); err != nil {
					panic(err)
				}
			}
		}
		// ReadWireBatch can fill article storage directly when at least
		// one reader buffer fits. Keep the staging area small so more of
		// the bytes near each chunk boundary can bypass it.
		size := readerSize
		if size == 0 {
			size = 16 << 10
		}
		c.textConn.R = bufio.NewReaderSize(transitReader{c}, size)
	}
}

// A large article buffer must not increase the command limit or wait
// beyond 4096 unbroken bytes before closing the session.
func readBoundedCommand(r *bufio.Reader) ([]byte, error) {
	if r.Size() <= commandLineHardLimit {
		return r.ReadSlice('\n')
	}
	var prefix []byte
	for {
		n := min(r.Buffered(), commandLineHardLimit-len(prefix))
		if n == 0 {
			if _, err := r.Peek(1); err != nil {
				return nil, err
			}
			n = min(r.Buffered(), commandLineHardLimit-len(prefix))
		}
		data, err := r.Peek(n)
		if err != nil {
			return nil, err
		}
		i := bytes.IndexByte(data, '\n')
		if i >= 0 && len(prefix) == 0 {
			// The slice is valid until the next reader call. Materialize
			// the command string in readCommandLine before then.
			raw, e := r.ReadSlice('\n')
			return raw, e
		}
		if i >= 0 {
			data = data[:i+1]
		}
		prefix = append(prefix, data...)
		if _, err = r.Discard(len(data)); err != nil {
			return nil, err
		}
		if i >= 0 {
			return prefix, nil
		}
		if len(prefix) >= commandLineHardLimit {
			return nil, errCommandOverflow
		}
	}
}

// readCommandLine reads one command line without its CR/LF. It returns
// errCommandTooLong for a line over DefaultMaxCommandLineBytes (the line is
// consumed) and errCommandOverflow when no LF arrives within the read buffer.
func (c *ClientConnection) readCommandLine() (string, error) {
	raw, err := readBoundedCommand(c.textConn.R)
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return "", errCommandOverflow
		}
		return "", err
	}
	if len(raw) > commandLineHardLimit {
		return "", errCommandOverflow // defensive: the reader is never larger
	}
	if len(raw) > DefaultMaxCommandLineBytes {
		return "", errCommandTooLong
	}
	raw = bytes.TrimSuffix(raw, []byte("\n"))
	raw = bytes.TrimSuffix(raw, []byte("\r"))
	return string(raw), nil
}

// readArticleBlock reads a dot-terminated article (RFC 3977 §3.1.1), undoes the
// dot-stuffing and splits it at the first empty line into head and body lines.
// Every byte including CRLF counts against maxBytes (<= 0: DefaultMaxArticleBytes)
// except the terminator and the stuffing dots this function strips, so the limit
// measures the article as it is stored and fed on (common.WireArticleSize), the same
// octets as a peer's in_max_size and a group's max_art_size (plan e2e-gap-tests,
// item (c)); maxArticleDrainBytes keeps counting the raw wire volume. 1024 head lines
// and 16384 lines are a secondary bound. An article over either bound is read up to
// its terminator and discarded (ErrArticleTooLarge, the connection stays usable);
// past maxArticleDrainBytes(maxBytes) it stops at once with ErrArticleDrainLimit.
// The read deadline is refreshed before every line, so a slow but steady upload is
// not cut off.
func (c *ClientConnection) readArticleBlock(maxBytes int64) (headLines, bodyLines []string, err error) {
	return c.readBlock(maxBytes, nil)
}

// A pure relay retains normalized wire chunks and uses the fetcher's
// ARTICLE line limit. Other paths keep the lower cap on separate line strings.
func (c *ClientConnection) readBlock(maxBytes int64, wire **models.TransitBody) (headLines, bodyLines []string, err error) {
	if ohMeasure {
		defer ohRecord(ohBlock, time.Now())
	}
	const maxHead = 1024
	maxLines := 16384
	if c.server == nil || !c.server.PureTransit {
		wire = nil
	} else if wire != nil {
		maxLines = MaxReadLinesArticle
	}
	var packed *models.TransitBody
	if maxBytes <= 0 {
		maxBytes = DefaultMaxArticleBytes
	}
	drainLimit := maxArticleDrainBytes(maxBytes)
	var total, stuffing int64 // raw wire octets, and the stuffing dots stripped from them
	tooLarge := false
	// Return chunks as soon as the article is rejected. Draining the
	// remaining wire data can take much longer than processing it.
	discard := func() {
		tooLarge = true
		packed.Recycle()
		packed, headLines, bodyLines = nil, nil, nil
	}
	inHeaders := true
	headCount, lineCount := 0, 0
	r := c.textConn.R

	for {
		// Once the first body line is packed, copy runs of ordinary wire
		// lines directly from the current socket buffer. Never read ahead
		// to fill a batch. Let ReadSlice handle the next boundary below.
		if packed != nil && !tooLarge && r.Size() > commandLineHardLimit {
			// Conservatively count all buffered dots toward the byte
			// limit until the scanner identifies the stuffed ones.
			n := min(int64(r.Buffered()), maxBytes-(total-stuffing), drainLimit-total)
			if n > 0 {
				// Both operations stay within Buffered(), so neither needs I/O.
				buf, _ := r.Peek(int(n))
				used, lines, dots := packed.AppendWireBatch(buf, maxLines-lineCount)
				_, _ = r.Discard(used)
				total += int64(used)
				stuffing += int64(dots)
				lineCount += lines
			}
			if c.conn != nil && len(c.transitTail) == 0 && c.transitErr == nil {
				budget := min(maxBytes-(total-stuffing), drainLimit-total)
				c.pipeBody = packed
				used, lines, dots, rest, e := packed.ReadWireBatch(r, budget, maxLines-lineCount)
				c.pipeBody = nil
				// Includes incomplete lines, the terminator and pipelined
				// commands. They must survive both appends and recycling.
				if len(rest) > cap(c.transitTail) {
					c.transitTail = make([]byte, 0, len(rest))
				}
				if len(rest) > 0 {
					carryBytes.Add(int64(len(rest)))
				}
				c.transitTail = append(c.transitTail[:0], rest...)
				c.transitErr = e
				total += int64(used)
				stuffing += int64(dots)
				lineCount += lines
			}
		}
		if c.conn != nil && (wire == nil || r.Size() <= commandLineHardLimit) {
			_ = c.conn.SetReadDeadline(time.Now().Add(c.ioTimeout()))
		}
		var raw, last []byte
		long := false // the line spanned more than one buffer fill
		first := true // the chunk that starts this line
		for {
			chunk, rerr := r.ReadSlice('\n')
			total += int64(len(chunk))
			if first {
				first = false
				// the second dot of a stuffed line is stripped below, so it does not
				// count against maxBytes (INN counts the Bytes of the article as stored)
				if len(chunk) >= 2 && chunk[0] == '.' && chunk[1] == '.' {
					stuffing++
				}
			}
			if total > drainLimit {
				packed.Recycle()
				return nil, nil, ErrArticleDrainLimit
			}
			if rerr == nil {
				last = chunk
				break
			}
			if !errors.Is(rerr, bufio.ErrBufferFull) {
				packed.Recycle()
				return nil, nil, fmt.Errorf("failed to read article line: %w", rerr)
			}
			long = true
			if !tooLarge && total-stuffing > maxBytes {
				discard()
			}
			if tooLarge {
				raw = nil
			} else {
				raw = append(raw, chunk...)
			}
		}

		// The terminator itself does not count against maxBytes.
		if !long && (bytes.Equal(last, []byte(".\r\n")) || bytes.Equal(last, []byte(".\n"))) {
			break
		}
		if !tooLarge && total-stuffing > maxBytes {
			discard()
		}
		if tooLarge {
			continue
		}

		// ReadSlice already holds the complete line in the common case.
		// Copy it into a retained string or wire chunk before the next read.
		if long {
			raw = append(raw, last...)
		} else {
			raw = last
		}
		if wire != nil && !inHeaders {
			if packed == nil {
				packed = models.NewSpanBody(min(c.transitHint, int(min(maxBytes, 1<<20))))
			}
			packed.AppendWireLine(raw)
		} else {
			line := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
			if strings.HasPrefix(line, "..") {
				line = line[1:]
			}
			if inHeaders {
				if line == "" {
					inHeaders = false
				} else {
					headLines = append(headLines, line)
					headCount++
				}
			} else {
				bodyLines = append(bodyLines, line)
			}
		}
		lineCount++
		if headCount > maxHead || lineCount > maxLines {
			discard()
		}
	}
	if tooLarge {
		return nil, nil, ErrArticleTooLarge
	}
	if wire != nil {
		*wire = packed
		c.transitHint = min(packed.Size(), 1<<20)
	}
	return headLines, bodyLines, nil
}
