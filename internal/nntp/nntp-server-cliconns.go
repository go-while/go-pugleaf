package nntp

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/models"
)

// DefaultNNTPcliconnTimeout is the idle timeout of a client connection and the
// write timeout per flush (RFC 3977 §3.1: an inactivity timer of at least 3 minutes).
var DefaultNNTPcliconnTimeout = 3 * time.Minute

// ClientConnection represents a client connection to the NNTP server
type ClientConnection struct {
	oh             ohHistory
	conn           net.Conn
	textConn       *textproto.Conn
	server         *NNTPServer
	isTLS          bool
	authenticated  bool
	user           *models.NNTPUser // Currently authenticated NNTP user
	authUsername   string           // Username from AUTHINFO USER command
	peer           *models.Peer     // the peer of a peer connection (plan nntp-peering), else nil
	peerLoggedIn   bool             // a peer login succeeded on this connection (AUTHINFO is done)
	peerSlot       *models.Peer     // the peer whose inbound connection slot this connection holds (takePeerSlot)
	currentGroup   string
	currentFirst   int64
	currentLast    int64
	currentArticle int64

	// Hint only. Each body owns its buffer until all senders let it go.
	transitHint   int
	pipeBody      *models.TransitBody
	transitTail   []byte // unread suffix of a direct read, at most one body chunk
	transitOffset int
	transitErr    error
	drainingReply bool // the close drain owns the read deadline
	// pstats are the peer statistics of this connection, nil until it counts for a peer.
	pstats *connPeerStats
}

// NewClientConnection creates a new client connection
func NewClientConnection(conn net.Conn, server *NNTPServer, isTLS bool) *ClientConnection {
	c := &ClientConnection{
		conn:     conn,
		textConn: textproto.NewConn(conn),
		server:   server,
		isTLS:    isTLS,
	}
	c.setupTransitReader()
	return c
}

// UpdateDeadlines refreshes the read (idle) deadline before the next command.
// Write deadlines are set per flush by setWriteDeadline.
func (c *ClientConnection) UpdateDeadlines() {
	if c.conn == nil {
		return
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(c.ioTimeout()))
}

// Handle processes the client connection. It returns nil for a normal end
// (QUIT, client EOF, closed by Stop, overlong line closed with 400) and the
// error otherwise.
func (c *ClientConnection) Handle() error {
	defer c.oh.close()
	if pin && c.server != nil && c.server.PureTransit {
		defer pinIngress()()
	}
	// Evaluated at the end, not now: STARTTLS replaces c.textConn, and closing the
	// current one sends the TLS close_notify (T-rfc-commands-2).
	defer func() { _ = c.textConn.Close() }()

	// The peer statistics of this connection end with it (plan peering-stats): Closed
	// reports the totals of this one connection, or nothing when it never counted.
	defer c.peerStatsClose()
	defer c.releasePeerSlot()

	// A peer without a login is recognised by its address before the greeting (plan
	// nntp-peering); peers with a login follow in handleAuthInfo. A peer over its
	// inbound limit (peers.max_conns_in) gets a 400 greeting and the close, like the server's connection limit.
	if !c.resolvePeer() {
		_ = c.sendResponse(400, "Too many connections for this peer, try again later")
		return nil
	}
	c.peerStatsPeer()

	// Send welcome message
	if err := c.sendWelcome(); err != nil {
		if errors.Is(err, net.ErrClosed) {
			return nil // closed by Stop before the greeting went out
		}
		return fmt.Errorf("failed to send welcome: %w", err)
	}

	// Process commands
	for {
		line, err := c.readCommandLine()
		switch {
		case errors.Is(err, errCommandTooLong):
			// RFC 3977 §3.1: 512 octets including CRLF; the session continues
			c.rateLimitOnError()
			if err := c.sendResponse(501, "Command line too long"); err != nil {
				return err
			}
			c.UpdateDeadlines()
			continue
		case errors.Is(err, errCommandOverflow):
			// no line end within the read buffer: stop reading this client
			_ = c.sendResponse(400, "Command line too long")
			return nil
		case err != nil:
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("failed to read command: %w", err)
		}
		// transitReader refreshes on every actual read, including
		// partial reads. A buffered CHECK needs no extra timer update.
		if !c.server.PureTransit || c.oh.sock == nil {
			c.UpdateDeadlines()
		}

		// A handler error (usually a failed write) ends the connection without a 500.
		err = c.handleCommand(line)
		// A peer login happened inside the handler (AUTHINFO): from here on the
		// connection counts for that peer (plan peering-stats).
		c.peerStatsPeer()
		if err != nil {
			if errors.Is(err, errQuit) || errors.Is(err, net.ErrClosed) {
				return nil // QUIT, or the socket was closed by Stop mid-reply
			}
			return err
		}
	}
}

// sendWelcome sends the initial greeting: 200 when this client may post, else
// 201 (RFC 3977 §5.1.1), with the configured hostname.
func (c *ClientConnection) sendWelcome() error {
	hostname := "go-pugleaf"
	if c.server != nil && c.server.Config != nil && c.server.Config.Hostname != "" {
		hostname = c.server.Config.Hostname
	}
	code := 201
	if c.postingAllowed() {
		code = 200
	}
	if c.isTLS {
		return c.sendResponse(code, fmt.Sprintf("%s NNTP server ready (TLS)", hostname))
	}
	return c.sendResponse(code, fmt.Sprintf("%s NNTP server ready", hostname))
}

// handleCommand parses and dispatches a command
func (c *ClientConnection) handleCommand(line string) error {
	var parts []string
	var pair [2]string
	if overlapCommit && len(line) == 52 && strings.HasPrefix(line, "CHECK <") && line[51] == '>' {
		valid := true
		for i := 7; i < 51; i++ {
			if line[i] <= 32 || line[i] >= 127 {
				valid = false
				break
			}
		}
		if valid {
			pair = [2]string{"CHECK", line[6:]}
			parts = pair[:]
		}
	}
	if parts == nil {
		parts = strings.Fields(line)
	}
	if len(parts) == 0 {
		c.rateLimitOnError()
		return c.sendResponse(500, "Empty command")
	}

	command := strings.ToUpper(parts[0])
	args := parts[1:]

	// Track command execution (unknown words are folded into one bucket, SEC-4)
	c.server.Stats.CommandExecuted(command)

	if !c.argCountOK(command, args) {
		c.rateLimitOnError()
		return c.sendResponse(501, "Syntax error: too many arguments")
	}
	if c.server.PureTransit {
		switch command {
		case "POST":
			return c.sendResponse(440, "Posting not permitted")
		case "ARTICLE", "BODY", "HEAD", "STAT":
			return c.sendResponse(430, "Article not stored")
		case "MODE":
			if len(args) == 1 && strings.EqualFold(args[0], "READER") {
				return c.sendResponse(502, "Reader service unavailable")
			}
		default:
			if readerCommands[command] {
				return c.sendResponse(502, "Reader service unavailable")
			}
		}
	}
	if !c.readGateOK(command) {
		return c.sendResponse(480, "Authentication required")
	}

	// Dispatch to appropriate handler
	switch command {
	case "CAPABILITIES":
		return c.handleCapabilities()
	case "MODE":
		if len(args) > 0 && strings.EqualFold(args[0], "STREAM") {
			return c.handleModeStream(args[1:])
		}
		return c.handleMode(args)
	case "AUTHINFO":
		return c.handleAuthInfo(args, line)
	case "QUIT":
		return c.handleQuit(args)
	case "HELP":
		return c.handleHelp()
	case "LIST":
		if len(args) > 0 {
			switch kw := strings.ToUpper(args[0]); kw {
			case "OVERVIEW.FMT":
				return c.handleListOverviewFmt(args[1:])
			case "HEADERS":
				return c.handleListHeaders(args[1:])
			case "ACTIVE", "NEWSGROUPS":
				if len(args) > 1 {
					return c.handleListWildmat(kw, args[1:])
				}
			}
		}
		return c.handleList(args)
	case "GROUP":
		return c.handleGroup(args)
	case "LISTGROUP":
		return c.handleListGroup(args)
	case "STAT":
		return c.handleStat(args)
	case "HEAD":
		return c.handleHead(args)
	case "BODY":
		return c.handleBody(args)
	case "ARTICLE":
		return c.handleArticle(args)
	case "XOVER":
		return c.handleXOver(args)
	case "XHDR":
		return c.handleXHdr(args)
	case "POST":
		return c.handlePost()
	case "IHAVE":
		return c.handleIHave(args)
	case "TAKETHIS":
		return c.handleTakeThis(args)
	case "DATE":
		return c.handleDate(args)
	case "NEXT":
		return c.handleNext(args)
	case "LAST":
		return c.handleLast(args)
	case "NEWGROUPS":
		return c.handleNewGroups(args)
	case "OVER":
		return c.handleOver(args)
	case "HDR":
		return c.handleHdr(args)
	case "CHECK":
		return c.handleCheck(args)
	case "STARTTLS":
		return c.handleStartTLS(args)
	// NEWNEWS stays unknown (500): decision D3 of nntp-rfc-commands.
	default:
		c.rateLimitOnError()
		return c.sendResponse(500, "Command not recognized")
	}
}

// sendResponse sends a single-line response
func (c *ClientConnection) sendResponse(code int, message string) error {
	// A buffered CHECK may have failed a normal gate before ohQueue.
	if c.oh.count != 0 {
		if err := c.ohFlush(); err != nil {
			return err
		}
	}
	if err := c.flushCommit(); err != nil {
		return err
	}
	c.setWriteDeadline()
	return c.textConn.PrintfLine("%d %s", code, message)
}

// getServerCapabilities returns the capability list for the current connection state
// (RFC 3977 §5.2: the list may change with state; RFC 4643 §2.1: no AUTHINFO after login).
// implementationCapability is the optional IMPLEMENTATION line (RFC 3977 §3.3.2):
// free text for humans, never for programmatic use by clients.
func implementationCapability() string {
	if v := config.AppVersion; v != "" && v != "-unset-" {
		return "IMPLEMENTATION go-pugleaf " + v
	}
	return "IMPLEMENTATION go-pugleaf"
}

func (c *ClientConnection) getServerCapabilities() []string {
	capabilities := []string{"VERSION 2", "READER", implementationCapability()}
	if c.server.PureTransit {
		capabilities = []string{"VERSION 2", implementationCapability()}
	}
	if c.authinfoAdvertised() {
		capabilities = append(capabilities, "AUTHINFO USER")
	}
	if !c.server.PureTransit {
		capabilities = append(capabilities, "LIST ACTIVE NEWSGROUPS OVERVIEW.FMT HEADERS", "XOVER", "XHDR", "OVER MSGID", "HDR")
	}
	if c.postingAllowed() {
		capabilities = append(capabilities, "POST")
	}
	// IHAVE and STREAMING are listed on a peer connection only (plan nntp-peering): a
	// client that may not feed must not be told to try.
	if c.feedAllowed() {
		capabilities = append(capabilities, "IHAVE")
	}
	if c.streamingAllowed() { // == feedAllowed(): RFC 4644 §2.2
		capabilities = append(capabilities, "STREAMING")
	}
	if c.starttlsAvailable() { // cert configured, plaintext, before AUTHINFO: RFC 4642 §2.2.2
		capabilities = append(capabilities, "STARTTLS")
	}
	// DATE, NEXT, LAST and NEWGROUPS are part of READER. NEWNEWS is not advertised (D3).
	return capabilities
}
