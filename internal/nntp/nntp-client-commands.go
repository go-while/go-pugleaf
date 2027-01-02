package nntp

// Package nntp provides NNTP command implementations for go-pugleaf.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/utils"
)

// Constants for maximum lines to read in various commands

// MaxReadLinesArticle Maximum lines for ARTICLE command, including headers and body
const MaxReadLinesArticle = 256 * 1024

// MaxReadLinesHeaders Maximum lines for HEAD command, which only retrieves headers
const MaxReadLinesHeaders = 1024

// MaxReadLinesXover Maximum lines for XOVER command, which retrieves overview lines
var MaxReadLinesXover int64 = 100 // XOVER command typically retrieves overview lines MaxBatch REFERENCES this in processor!!!

// MaxReadLinesBody Maximum lines for BODY command, which retrieves the body of an article
const MaxReadLinesBody = MaxReadLinesArticle - MaxReadLinesHeaders

// ErrResponseTooLarge is returned when a multi-line response exceeds its octet
// budget (BackendConfig.MaxArticleResponseBytes / MaxListResponseBytes) or an
// XHDR stream returns more lines than articles were requested. The connection
// is unusable afterwards and is force-closed.
var ErrResponseTooLarge = errors.New("nntp: response too large")

// authRequiredErr is the client's error for a 480 on a reader command: it wraps
// ErrAuthRequired (errors.Is works through the pool's %w wrapping) and keeps the
// command and the server's line. A 480 after a successful login means the server
// dropped the login (timed out, or the account changed); the pool closes that
// connection and the next Get dials and authenticates again. Before this every
// command but GROUP returned a plain error, so a caller could not tell an expired
// login from any other failure (plan fetcher-hostile-peer).
func authRequiredErr(cmd string, code int, message string) error {
	return fmt.Errorf("%w: %s: %d %s", ErrAuthRequired, cmd, code, strings.TrimSpace(message))
}

// ErrStrayReply: server data sat unread after the last reply when an XOVER or XHDR was about
// to start (selectGroupFor). The connection is out of step with its replies; nothing was sent
// and the pool closes it.
var ErrStrayReply = errors.New("nntp: stray reply lines on the connection")

// ErrWrongGroup: in SelectGroup, XOver or the fetcher's listing
// (Pool.XHdrFetchRangeStats) the 211 to GROUP named another group than the one asked for (a
// name that differs only in case is accepted). An
// XHDR under that selection would list the other group, and an empty answer would let the
// fetcher pass the numbers of the requested one. The pool closes the connection.
//
// Behaviour change (fetcher-empty-gap): a provider that answers GROUP with another group's
// name (an alias, a renamed or canonical name) now fails the fetcher's listing of that group
// with ErrWrongGroup on every run, so the group is not fetched from that provider until its
// name is fixed in the routing or on the provider; before, its counts were used and XHDR ran
// under whatever the provider had selected.
var ErrWrongGroup = errors.New("nntp: GROUP selected another group")

// selectedIs reports whether the group selected on c is groupName: remembered after a 211
// with exactly that name, or the last 211 named it in another case (RFC 3977 names are
// case-sensitive, but some providers echo another case; selectedAs). selectedAs is cleared
// wherever selected is, so a connection without a known selection never matches. The caller
// holds c.mux.
func (c *BackendConn) selectedIs(groupName string) bool {
	return (c.selected != nil && c.selected.Name == groupName) || strings.EqualFold(c.selectedAs, groupName)
}

// ErrNoArticlesInRange is wrapped into the XOver error when the server answers
// 423 (RFC 3977 §8.3.2: no articles in that range). The response line was read
// completely; callers may treat the range as empty.
var ErrNoArticlesInRange = errors.New("no articles in range")

// ErrXoverUnsupported is wrapped into the XOver error when the server answers the XOVER
// command itself with 500 or 501 (not the GROUP before it).
var ErrXoverUnsupported = errors.New("XOVER not supported")

// StatArticle checks if an article exists on the server
func (c *BackendConn) StatArticle(messageID string) (bool, error) {
	if err := validMessageIDArg(messageID); err != nil {
		return false, err
	}
	c.mux.Lock()
	defer c.mux.Unlock()

	if !c.IsConnected() {
		return false, fmt.Errorf("not connected")
	}

	c.lastUsed = time.Now()

	id, err := c.sendCmd("STAT %s", messageID)
	if err != nil {
		return false, fmt.Errorf("failed to send STAT command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id) // Always clean up response state

	code, _, err := c.TextConn.ReadCodeLine(223)
	if err != nil && code == 0 {
		return false, fmt.Errorf("failed to read STAT response: %w", err)
	}

	switch code {
	case ArticleExists:
		return true, nil
	case NoSuchArticle, DMCA:
		return false, nil
	case AuthRequired:
		return false, authRequiredErr("STAT "+messageID, code, "")
	default:
		return false, fmt.Errorf("unexpected STAT response: %d", code)
	}
}

// GetArticle retrieves a complete article from the server
func (c *BackendConn) GetArticle(messageID *string, bulkmode bool) (*models.Article, error) {
	if messageID == nil {
		return nil, fmt.Errorf("%w: nil message-id", ErrInvalidCommandArg)
	}
	if err := validMessageIDArg(*messageID); err != nil {
		return nil, err
	}
	c.mux.Lock()
	defer c.mux.Unlock()
	return c.articleLocked(*messageID, messageID, bulkmode)
}

// articleByNumber retrieves article num of group, which the server listed there as messageID.
// ErrArticleNotFound: it has no such number either. The caller compares the Message-ID header.
func (c *BackendConn) articleByNumber(messageID *string, group string, num int64, bulkmode bool) (article *models.Article, err error) {
	if _, _, err = c.selectGroupFor(group, num); err != nil {
		return nil, err
	}
	defer c.settleGroup(&err)
	c.mux.Lock()
	defer c.mux.Unlock()
	if !c.selectedIs(group) {
		return nil, fmt.Errorf("%w: GROUP %s answered for %q, ARTICLE %d not sent", ErrWrongGroup, group, c.selectedAs, num)
	}
	return c.articleLocked(strconv.FormatInt(num, 10), messageID, bulkmode)
}

// articleLocked sends ARTICLE arg (the message-id, or its number in the selected group) and
// reads the article. The caller holds c.mux.
func (c *BackendConn) articleLocked(arg string, messageID *string, bulkmode bool) (*models.Article, error) {
	if !c.IsConnected() {
		return nil, fmt.Errorf("not connected")
	}

	c.lastUsed = time.Now()
	// the whole exchange is bounded, not only each Read (BackendConfig.ArticleDeadline)
	if d, dc := c.Backend.ArticleDeadline(), c.dconn; d > 0 && dc != nil {
		dc.setHardDeadline(time.Now().Add(d))
		defer dc.setHardDeadline(time.Time{})
	}
	id, err := c.sendCmd("ARTICLE %s", arg)
	if err != nil {
		return nil, fmt.Errorf("failed to send ARTICLE '%s' command: %w", *messageID, err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id) // Always clean up response state

	code, message, err := c.TextConn.ReadCodeLine(ArticleFollows)
	if err != nil && code == 0 {
		log.Printf("[ERROR] failed to read ARTICLE '%s' code=%d message='%s' err: %v", *messageID, code, message, err)
		return nil, fmt.Errorf("failed to read ARTICLE '%s' code=%d message='%s' err: %w", *messageID, code, message, err)
	}

	if code == 423 && arg != *messageID {
		return nil, ErrArticleNotFound // no article with that number
	}
	if code != ArticleFollows {
		switch code {
		case NoSuchArticle:
			// ---> internal/nntp/nntp-backend-pool.go:158
			//log.Printf("[BECONN] GetArticle: not found: '%s' code=%d message='%s' err='%v'", *messageID, code, message, err)
			return nil, ErrArticleNotFound
		case DMCA:
			log.Printf("[BECONN] GetArticle: removed (DMCA): '%s' code=%d message='%s' err='%v'", *messageID, code, message, err)
			return nil, ErrArticleRemoved
		case AuthRequired:
			return nil, authRequiredErr("ARTICLE "+*messageID, code, message)
		case 400: // the server goes away and closes the connection (RFC 3977, 3.2.1)
			return nil, fmt.Errorf("ARTICLE '%s' code=%d message='%s': %w", *messageID, code, message, io.EOF)
		case 501:
			return nil, fmt.Errorf("unexpected ARTICLE '%s' code=%d message='%s': %w", *messageID, code, message, errIDRefused)
		default:
			return nil, fmt.Errorf("unexpected ARTICLE '%s' code=%d message='%s' err='%v'", *messageID, code, message, err)
		}
	}

	// Read the article content
	lines, err := c.readMultilineResponse("article")
	if err != nil {
		return nil, fmt.Errorf("failed to read article '%s' content: %w", *messageID, err)
	}

	// Parse article into headers and body
	article, err := ParseLegacyArticleLines(*messageID, lines, bulkmode)
	if err != nil {
		return nil, fmt.Errorf("failed to parse article '%s': %w", *messageID, err)
	}

	return article, nil
}

// GetHead retrieves only the headers of an article
func (c *BackendConn) GetHead(messageID string) (*models.Article, error) {
	if err := validMessageIDArg(messageID); err != nil {
		return nil, err
	}
	c.mux.Lock()
	defer c.mux.Unlock()

	if !c.IsConnected() {
		return nil, fmt.Errorf("not connected")
	}

	c.lastUsed = time.Now()

	id, err := c.sendCmd("HEAD %s", messageID)
	if err != nil {
		return nil, fmt.Errorf("failed to send HEAD command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id) // Always clean up response state

	code, message, err := c.TextConn.ReadCodeLine(HeadFollows)
	if err != nil && code == 0 {
		return nil, fmt.Errorf("failed to read HEAD response: %w", err)
	}

	if code != HeadFollows {
		switch code {
		case NoSuchArticle:
			log.Printf("[INFO] head not found: %s", messageID)
			return nil, ErrArticleNotFound
		case DMCA:
			log.Printf("[INFO] head removed (DMCA): %s", messageID)
			return nil, ErrArticleRemoved
		case AuthRequired:
			return nil, authRequiredErr("HEAD "+messageID, code, message)
		default:
			return nil, fmt.Errorf("unexpected HEAD response: %d %s", code, message)
		}
	}

	// Read the headers
	lines, err := c.readMultilineResponse("headers")
	if err != nil {
		return nil, fmt.Errorf("failed to read headers: %w", err)
	}

	// Parse headers only
	article := &models.Article{
		MessageID: messageID,
		Headers:   make(map[string][]string),
	}

	if err := ParseHeaders(article, lines); err != nil {
		return nil, fmt.Errorf("failed to parse headers: %w", err)
	}

	return article, nil
}

// GetBody retrieves only the body of an article
func (c *BackendConn) GetBody(messageID string) ([]byte, error) {
	if err := validMessageIDArg(messageID); err != nil {
		return nil, err
	}
	c.mux.Lock()
	defer c.mux.Unlock()

	if !c.IsConnected() {
		return nil, fmt.Errorf("not connected")
	}

	c.lastUsed = time.Now()

	id, err := c.sendCmd("BODY %s", messageID)
	if err != nil {
		return nil, fmt.Errorf("failed to send BODY command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id) // Always clean up response state

	code, message, err := c.TextConn.ReadCodeLine(BodyFollows)
	if err != nil && code == 0 {
		return nil, fmt.Errorf("failed to read BODY response: %w", err)
	}

	if code != BodyFollows {
		switch code {
		case NoSuchArticle:
			log.Printf("[INFO] body not found: %s", messageID)
			return nil, ErrArticleNotFound
		case DMCA:
			log.Printf("[INFO] body removed (DMCA): %s", messageID)
			return nil, ErrArticleRemoved
		case AuthRequired:
			return nil, authRequiredErr("BODY "+messageID, code, message)
		default:
			return nil, fmt.Errorf("unexpected BODY response: %d %s", code, message)
		}
	}

	// Read the body
	lines, err := c.readMultilineResponse("body")
	if err != nil {
		return nil, fmt.Errorf("failed to read body: %w", err)
	}

	// Join lines with CRLF
	body := strings.Join(lines, "\r\n")
	return []byte(body), nil
}

// boundExchange sets the total deadline of one GROUP, LIST, XOVER or XHDR exchange, the one
// ARTICLE has (BackendConfig.ArticleDeadline): the idle timeout is re-armed on every Read, so
// a reply that drips a byte now and then would hold the connection, and the fetcher, for as
// long as the server likes. The caller defers the returned func, which removes the deadline.
// Exchanges must not nest: the end of the inner one would remove the outer deadline.
func (c *BackendConn) boundExchange() func() {
	d, dc := c.Backend.ArticleDeadline(), c.dconn
	if d <= 0 || dc == nil {
		return func() {}
	}
	dc.setHardDeadline(time.Now().Add(d))
	return func() { dc.setHardDeadline(time.Time{}) }
}

// ListGroups retrieves a list of available newsgroups
func (c *BackendConn) ListGroups() ([]GroupInfo, error) {
	c.mux.Lock()
	defer c.mux.Unlock()

	if !c.IsConnected() {
		return nil, fmt.Errorf("not connected")
	}

	c.lastUsed = time.Now()
	defer c.boundExchange()()

	id, err := c.sendCmd("LIST")
	if err != nil {
		return nil, fmt.Errorf("failed to send LIST command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id) // Always clean up response state

	code, message, err := c.TextConn.ReadCodeLine(215)
	if err != nil {
		if code == AuthRequired {
			return nil, authRequiredErr("LIST", code, message)
		}
		return nil, fmt.Errorf("failed to read LIST response: %w", err)
	}

	if code != 215 {
		return nil, fmt.Errorf("unexpected LIST response: %d %s", code, message)
	}

	// Read the group list
	lines, err := c.readMultilineResponse("list")
	if err != nil {
		return nil, fmt.Errorf("failed to read group list: %w", err)
	}

	// Parse group information
	var groups = make([]GroupInfo, 0, len(lines))
	for _, line := range lines {
		group, err := ParseGroupLine(line)
		if err != nil {
			continue // Skip malformed lines
		}
		groups = append(groups, group)
	}

	return groups, nil
}

// SelectGroup selects a newsgroup for operation. It always sends GROUP: the caller asks for
// the group's current counts (the fetcher's check of a group). Commands that only need the
// group selected use selectGroupFor, which reuses the connection's selected group.
// A 211 that names another group (case aside, as in the fetcher's listing) is ErrWrongGroup:
// its counts are the other group's, and the fetcher would start the group at its First.
func (c *BackendConn) SelectGroup(groupName string) (*GroupInfo, int, error) {
	if err := validGroupArg(groupName); err != nil {
		return nil, 0, err
	}
	c.mux.Lock()
	defer c.mux.Unlock()

	if !c.IsConnected() {
		return nil, 0, fmt.Errorf("not connected")
	}
	gi, code, err := c.selectGroupLocked(groupName)
	if err == nil && !c.selectedIs(groupName) {
		return nil, code, fmt.Errorf("%w: GROUP %s answered for %q", ErrWrongGroup, groupName, c.selectedAs)
	}
	return gi, code, err
}

// selectGroupFor makes groupName the selected group of this connection for a command on
// article numbers up to need. It sends GROUP only when the connection has another group (or
// none) selected, or when need lies above the Last of the connection's last GROUP of that
// group (articles may have arrived since: a server answers for the numbers it knew at GROUP
// time, and xhdrStreamedBatch refuses a range above Last). Otherwise it returns a copy of
// the remembered GroupInfo with code 211 and sends nothing: a stream of XHDR or XOVER windows
// on one connection selects the group once, not once per window.
func (c *BackendConn) selectGroupFor(groupName string, need int64) (*GroupInfo, int, error) {
	if err := validGroupArg(groupName); err != nil {
		return nil, 0, err
	}
	c.mux.Lock()
	defer c.mux.Unlock()

	if !c.IsConnected() {
		return nil, 0, fmt.Errorf("not connected")
	}
	if n := c.unreadReplyBytes(); n > 0 {
		// The last reply had more lines than its command allows (a broken server: a 423
		// and then a "221 ..." line and a "."). The next status read on this connection
		// would be one of those lines: a reused selection would let the next XHDR take
		// them as an empty success. Nothing more is sent; the caller closes it.
		c.selected = nil
		c.selectedAs = ""
		return nil, 0, fmt.Errorf("%w: %d unread bytes after the last reply before GROUP %s", ErrStrayReply, n, groupName)
	}
	if gi := c.selected; gi != nil && gi.Name == groupName && need <= gi.Last {
		c.lastUsed = time.Now()
		cp := *gi
		return &cp, 211, nil
	}
	return c.selectGroupLocked(groupName)
}

// forgetGroup clears the connection's selected group: the next command that needs a group
// sends GROUP again. Callers must not hold c.mux.
func (c *BackendConn) forgetGroup() {
	c.mux.Lock()
	c.selected = nil
	c.selectedAs = ""
	c.mux.Unlock()
}

// settleGroup is deferred by XOVER/XHDR after their group is selected: it forgets the
// selected group when the command failed (keepsGroup) or panicked. A panic leaves the named
// error nil, so it is recovered here, the selection is cleared and the panic goes on
// unchanged (xhdrStreamed turns it into an error further up; elsewhere it stays a crash).
func (c *BackendConn) settleGroup(err *error) {
	if r := recover(); r != nil {
		c.forgetGroup()
		panic(r)
	}
	if !keepsGroup(*err) {
		c.forgetGroup()
	}
}

// keepsGroup reports whether the connection's selected group stays known after an XOVER or
// XHDR that needed it returned err: only on success. Every error forgets it, a 423 as well
// (round-2 finding A): a broken server may follow a 423 with lines no 423 has, written later
// in a second segment, which neither Put nor selectGroupFor sees in the buffer yet. Without
// the remembered selection the next XOVER/XHDR on the connection sends GROUP first, and the
// stray line read as its reply fails the 211 check instead of passing as an empty 221/224.
// A 423 thus costs one GROUP more (an empty window of the date search, a re-ask of the XHDR
// stream that finds nothing). Commands by message-id do not touch the selection (see
// BackendConn.selected).
//
// Accepted (council round 2): stray data after a complete 221/224 reply (after its
// terminator) that arrives in a later segment is caught only by the buffer checks of Put and
// selectGroupFor; before the remembered selection, the GROUP in front of every window
// caught it too.
func keepsGroup(err error) bool {
	return err == nil
}

// selectGroupLocked sends GROUP and remembers the answer as the connection's selected group;
// on any failure the selected group is cleared. A 211 that names another group than the one
// asked for (compared exactly: RFC 3977 newsgroup names are case-sensitive) still returns its
// counts as before, but is not remembered: the next XOVER/XHDR sends GROUP again. The caller
// holds c.mux.
func (c *BackendConn) selectGroupLocked(groupName string) (gi *GroupInfo, code int, err error) {
	c.selected = nil // until a 211 is parsed: a failed or unreadable GROUP leaves it unknown
	c.selectedAs = ""
	remember := false
	defer func() {
		if remember && err == nil && gi != nil {
			cp := *gi
			c.selected = &cp
		}
	}()

	c.lastUsed = time.Now()
	defer c.boundExchange()()

	id, err := c.sendCmd("GROUP %s", groupName)
	if err != nil {
		return nil, 0, err
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id) // Always clean up response state

	code, message, err := c.TextConn.ReadCodeLine(211)
	if err != nil {
		if code != 411 {
			log.Printf("[ERROR] failed to read GROUP '%s' code=%d message='%s' err: %v", groupName, code, message, err)
		}
		return nil, code, err
	}

	// Parse group information from response
	// RFC 3977: Response code is 211
	// message format is "count first last group"
	parts := strings.Fields(message)
	if len(parts) < 4 {
		return nil, code, fmt.Errorf(
			"malformed GROUP response (expected 'count first last group'): %s group %s",
			message, groupName,
		)
	}

	count, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return nil, code, fmt.Errorf("failed to parse count in GROUP '%s' response: %w", groupName, err)
	}
	first, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return nil, code, fmt.Errorf("failed to parse first in GROUP '%s' response: %w", groupName, err)
	}
	last, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return nil, code, fmt.Errorf("failed to parse last in GROUP '%s' response: %w", groupName, err)
	}
	if first < 0 || last < 0 || last > 1<<53 {
		// Far above any real article number: range ends near MaxInt64 would wrap (batchEnd+1).
		return nil, code, fmt.Errorf("GROUP '%s' response out of range: first=%d last=%d", groupName, first, last)
	}

	//log.Printf("Selected group '%s' with %d articles (range: %d-%d)", groupName, count, first, last)

	c.selectedAs = parts[3]
	if parts[3] == groupName {
		remember = true
	} else {
		logGroupNameMismatch(c.Backend.providerLabel(), groupName, parts[3])
	}

	return &GroupInfo{
		Name:  groupName,
		Count: count,
		First: first,
		Last:  last,
		//PostingOK: true, // Assume posting is OK unless we know otherwise
	}, code, nil
}

// groupMismatchLogged holds "provider\x00group" of the 211 replies with another group name
// that were logged already (once per provider and group); groupMismatchLogCap bounds it.
var (
	groupMismatchLogged sync.Map
	groupMismatchCount  atomic.Int64
)

const groupMismatchLogCap = 1000

// logGroupNameMismatch logs, once per provider and group (at most groupMismatchLogCap
// groups), that a GROUP reply named another group than the one asked for.
func logGroupNameMismatch(provider, asked, answered string) {
	if groupMismatchCount.Load() >= groupMismatchLogCap {
		return // the cap bounds the map as well
	}
	if _, seen := groupMismatchLogged.LoadOrStore(provider+"\x00"+asked, struct{}{}); seen {
		return
	}
	n := groupMismatchCount.Add(1) // counted only for a group not logged before
	if strings.EqualFold(asked, answered) {
		log.Printf("[NNTP-CLIENT] provider '%s': GROUP %s answered with group '%s' (case only): selection not remembered, every XOVER/XHDR sends GROUP again; the fetcher's XHDR listing accepts it", provider, asked, answered)
	} else {
		log.Printf("[NNTP-CLIENT] provider '%s': GROUP %s answered with group '%s': selection not remembered, every XOVER/XHDR sends GROUP again; the fetcher's XHDR listing of the group will stop (ErrWrongGroup)", provider, asked, answered)
	}
	if n == groupMismatchLogCap {
		log.Printf("[NNTP-CLIENT] %d GROUP name mismatches logged: further ones are not logged", n)
	}
}

// XOver retrieves overview data for a range of articles
// This is essential for efficiently building newsgroup databases
// enforceLimit controls whether to limit to max 1000 articles to prevent SQLite overload
func (c *BackendConn) XOver(groupName string, start, end int64, enforceLimit bool) (_ []OverviewLine, err error) {
	if groupName == "" {
		return nil, fmt.Errorf("error XOver: group name is required")
	}
	if err := validGroupArg(groupName); err != nil {
		return nil, err
	}
	//log.Printf("XOver group '%s' start=%d end=%d", groupName, start, end)
	if !c.IsConnected() {
		return nil, fmt.Errorf("not connected")
	}
	// Limit to 1000 articles maximum to prevent SQLite overload (only if enforceLimit is true)
	if enforceLimit && end > 0 && (end-start+1) > MaxReadLinesXover {
		end = start + MaxReadLinesXover - 1
	}
	need := end // the highest number asked for: the selected group must cover it
	if end <= 0 {
		need = start
	}
	_, code, err := c.selectGroupFor(groupName, need)
	if err != nil {
		if code == 411 {
			return nil, fmt.Errorf("XOVER group '%s': %w", groupName, ErrNewsgroupNotFound)
		}
		return nil, fmt.Errorf("failed to select group '%s': code=%d err=%w", groupName, code, err)
	}
	// A fresh GROUP on a pooled connection can disagree with the initial
	// selection. Never use another group's dates or sizes for this range.
	c.mux.Lock()
	ok, as := c.selectedIs(groupName), c.selectedAs
	c.mux.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: GROUP %s answered for %q, XOVER %d-%d not sent", ErrWrongGroup, groupName, as, start, end)
	}
	defer c.settleGroup(&err)
	c.lastUsed = time.Now()
	defer c.boundExchange()() // after the GROUP above, which has its own

	// The server may not return more lines than numbers requested (as XHdrStreamed checks): a broken or
	// hostile server answering "XOVER 5-5" with endless rows would otherwise fill up to the list
	// byte budget on every connection of the pool.
	var id uint
	var maxRows int64 = 1
	if end > 0 {
		id, err = c.sendCmd("XOVER %d-%d", start, end)
		if end >= start {
			maxRows = end - start + 1
		}
	} else {
		id, err = c.sendCmd("XOVER %d", start)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to send XOVER command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id) // Always clean up response state

	code, message, err := c.TextConn.ReadCodeLine(224)
	if err != nil {
		if code == 423 {
			return nil, fmt.Errorf("failed to read XOVER response: %w: %w", err, ErrNoArticlesInRange)
		}
		if code == AuthRequired {
			return nil, authRequiredErr("XOVER", code, message)
		}
		if code == 500 || code == 501 {
			return nil, fmt.Errorf("failed to read XOVER response: %w: %w", err, ErrXoverUnsupported)
		}
		return nil, fmt.Errorf("failed to read XOVER response: %w", err)
	}

	if code != 224 {
		if code == 423 {
			return nil, fmt.Errorf("XOVER failed: %d %s: %w", code, message, ErrNoArticlesInRange)
		}
		return nil, fmt.Errorf("XOVER failed: %d %s", code, message)
	}

	// Use your existing readMultilineResponse function!
	lines, err := c.readMultilineResponseMax("xover", maxRows)
	if err != nil {
		return nil, fmt.Errorf("failed to read XOVER data: %w", err)
	}

	// Parse overview lines
	added := 0
	// nolint
	var overviews []OverviewLine
	for _, line := range lines {
		overview, err := c.parseOverviewLine(line)
		if err != nil {
			continue // Skip malformed lines
		}
		overviews = append(overviews, overview)
		added++
	}
	//log.Printf("XOver found %d articles in group '%s' read lines=%d", added, groupName, len(lines))
	return overviews, nil
}

// XHdr retrieves specific header field for a range of articles
// Automatically limits to max 1000 articles to prevent SQLite overload
func (c *BackendConn) XHdr(groupName, field string, start, end int64) (_ []HeaderLine, err error) {
	if err := validGroupArg(groupName); err != nil {
		return nil, err
	}
	if err := validTokenArg(field, false); err != nil {
		return nil, fmt.Errorf("XHDR field: %w", err)
	}
	c.mux.Lock()
	if !c.IsConnected() {
		c.mux.Unlock()
		return nil, fmt.Errorf("not connected")
	}
	c.mux.Unlock()
	// Limit to 1000 articles maximum to prevent SQLite overload
	if end > 0 && (end-start+1) > MaxReadLinesXover {
		end = start + MaxReadLinesXover - 1
	}
	need := end // the highest number asked for: the selected group must cover it
	if end <= 0 {
		need = start
	}
	groupInfo, code, err := c.selectGroupFor(groupName, need)
	if err != nil {
		if code == 411 {
			return nil, fmt.Errorf("XHDR group '%s': %w", groupName, ErrNewsgroupNotFound)
		}
		return nil, fmt.Errorf("failed to select group '%s': code=%d err=%w", groupName, code, err)
	}
	_ = groupInfo // groupInfo is not used further, but we keep it for clarity
	defer c.settleGroup(&err)
	c.lastUsed = time.Now()
	defer c.boundExchange()() // after the GROUP above, which has its own
	log.Printf("XHdr group '%s' field '%s' start=%d end=%d", groupName, field, start, end)
	// No more rows than numbers asked for, as in XOver.
	var id uint
	var maxRows int64 = 1
	if end > 0 {
		id, err = c.sendCmd("XHDR %s %d-%d", field, start, end)
		if end >= start {
			maxRows = end - start + 1
		}
	} else {
		id, err = c.sendCmd("XHDR %s %d", field, start)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to send XHDR command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id) // Always clean up response state

	code, message, err := c.TextConn.ReadCodeLine(221)
	if err != nil {
		if code == AuthRequired {
			return nil, authRequiredErr("XHDR", code, message)
		}
		return nil, fmt.Errorf("failed to read XHDR response: %w", err)
	}

	if code != 221 {
		return nil, fmt.Errorf("XHDR failed: %d %s", code, message)
	}

	// Use your existing readMultilineResponse function!
	lines, err := c.readMultilineResponseMax("xhdr", maxRows)
	if err != nil {
		return nil, fmt.Errorf("failed to read XHDR data: %w", err)
	}

	// Parse header lines
	var headers = make([]HeaderLine, 0, len(lines))
	for _, line := range lines {
		header, err := c.parseHeaderLine(field, line)
		if err != nil {
			continue // Skip malformed lines
		}
		if header.ArticleNum > 0 {
			headers = append(headers, header)
		}
	}

	return headers, nil
}

var ErrOutOfRange error = fmt.Errorf("end range exceeds group last article number")

func (c *BackendConn) WantShutdown(shutdownChan <-chan struct{}) bool {
	select {
	case _, ok := <-shutdownChan:
		if !ok {
			// channel is closed
			return true
		}
	default:
	}
	return false
}

// XHdrStreamed performs XHDR command and streams results line by line through a channel
// Fetches max 1000 hdrs and starts a new fetch if the channel is less than 10% capacity.
// xhdrChan is always closed when it returns; a panic is turned into an error.
func (c *BackendConn) XHdrStreamed(groupName, field string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}) error {
	return c.xhdrStreamed(groupName, field, start, end, xhdrChan, shutdownChan, false, nil)
}

// XHdrRangeStats is what Pool.XHdrFetchRangeStats reports about the replies of a range besides
// the records it streamed.
type XHdrRangeStats struct {
	// Dropped counts reply lines that were read but not streamed: malformed, with an article
	// number <= 0, or outside the request (window or re-ask) that named it. Such a line may
	// stand for an article of the range, so a range with dropped lines is not shown empty where
	// it streamed nothing. A record outside its request is counted on purpose (conservative): a
	// provider whose reply to a-b also names b+1 does not answer a-b cleanly, so its empty
	// ranges are held, not passed.
	Dropped int64
	// Malformed counts the part of Dropped whose article number is unknown: a line that does
	// not parse, or a number <= 0. Such a line may stand for any number of the range, which is
	// what a partial checkpoint must not pass.
	Malformed int64
	// MisplacedMin is the lowest article number (0: none) of a dropped record that lies inside
	// the whole listed range but outside the request that named it (a broken answer to a
	// later window or re-ask, e.g. 1200 in the reply to 1500-2000): the listing may never name
	// it in its own window, so a partial checkpoint must stay below it. A record outside the
	// whole range names a number the checkpoint never passes and only counts in Dropped.
	MisplacedMin int64
	// OutsideMin is the lowest article number (0: none) of any dropped record outside the
	// request that named it, also outside the whole listed range (a record a reply to this
	// listing names below it, which an earlier listing may have missed).
	OutsideMin int64

	rangeStart, rangeEnd int64 // the whole listed range, set by xhdrStreamed
}

// drop counts one reply line that was read but not streamed; malformed: its article number is
// unknown (s may be nil).
func (s *XHdrRangeStats) drop(malformed bool) {
	if s != nil {
		s.Dropped++
		if malformed {
			s.Malformed++
		}
	}
}

// dropOutside counts a record whose number n lies outside the request that named it: in
// Dropped, and in MisplacedMin when n lies inside the whole listed range (s may be nil).
func (s *XHdrRangeStats) dropOutside(n int64) {
	if s == nil {
		return
	}
	s.Dropped++
	if s.OutsideMin == 0 || n < s.OutsideMin {
		s.OutsideMin = n
	}
	if n >= s.rangeStart && n <= s.rangeEnd && (s.MisplacedMin == 0 || n < s.MisplacedMin) {
		s.MisplacedMin = n
	}
}

// XHdrContinuationLimit reports the last article covered by complete replies
// when the fetcher exhausted its continuation budget.
type XHdrContinuationLimit struct {
	Last int64
}

func (e *XHdrContinuationLimit) Error() string {
	return fmt.Sprintf("XHDR continuation limit reached at article %d", e.Last)
}

func (c *BackendConn) xhdrStreamed(groupName, field string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}, fetchRange bool, stats *XHdrRangeStats) (err error) {
	defer close(xhdrChan)
	if stats != nil {
		stats.rangeStart, stats.rangeEnd = start, end
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[NNTP-CLIENT] XHdrStreamed panic ng='%s': %v", groupName, r)
			err = fmt.Errorf("XHdrStreamed panic: %v", r)
		}
	}()
	channelCap := cap(xhdrChan)
	lowWaterMark := channelCap / 10 // 10% threshold
	if lowWaterMark < 1 {
		lowWaterMark = 1
	}

	currentStart := start
	var isleep int64 = 10
	reask := 0        // requests of the current batch that continued a capped reply
	emptyEnd := false // the last request ended on a 423 or a complete reply without a record
	for currentStart <= end {
		// Check for shutdown signal
		if c.WantShutdown(shutdownChan) {
			log.Printf("XHdrStreamed: Worker received shutdown signal, stopping")
			return fmt.Errorf("shutdown requested")
		}

		// Wait if channel is not empty
		for len(xhdrChan) > lowWaterMark {
			time.Sleep(time.Duration(isleep) * time.Millisecond)
			if c.WantShutdown(shutdownChan) {
				log.Printf("XHdrStreamed: Worker received shutdown signal, stopping")
				return fmt.Errorf("shutdown requested")
			}
		}

		// Calculate batch end (max 1000 articles)
		batchEnd := currentStart + 999 // 1000 articles max
		if batchEnd > end {
			batchEnd = end
		}

		// Fetch this batch
		startStream := time.Now()
		highest, err := c.xhdrStreamedBatch(groupName, field, currentStart, batchEnd, xhdrChan, shutdownChan, fetchRange, stats)
		if err != nil {
			// A re-asked range the provider has no article in (423) is the end of this
			// batch, not a failure: the numbers above the last record really are gone.
			// For the fetcher's range (fetchRange) every 423 is that answer (by analogy with
			// HDR, RFC 3977 8.5.2: no article in that range; XHDR is RFC 2980), also to the
			// first ask of a batch: the batch lies within the group's Last
			// (xhdrStreamedBatch refuses it otherwise), so its numbers are empty and the
			// fetcher may pass them. Not when more of a reply sits unread behind the 423 (a
			// broken server): then it proves nothing.
			if (reask > 0 || fetchRange) && errors.Is(err, ErrNoArticlesInRange) {
				if fetchRange {
					c.mux.Lock()
					n := c.unreadReplyBytes()
					c.mux.Unlock()
					if n > 0 {
						return fmt.Errorf("%w: %d unread bytes after the 423 to XHDR %d-%d", ErrStrayReply, n, currentStart, batchEnd)
					}
				}
				currentStart = batchEnd + 1
				reask = 0
				emptyEnd = true
				continue
			}
			return fmt.Errorf("XHdrStreamedBatch failed for range %d-%d: %w", currentStart, batchEnd, err)
		}
		isleep = time.Since(startStream).Milliseconds() / 2
		if isleep < 10 {
			isleep = 10
		}
		emptyEnd = highest == 0 // a complete reply that streamed no record

		// Move to the next batch. A provider that caps the records of one request answers
		// with the terminating dot after its first N records although the range asked for
		// more (G15 of plan e2e-gap-tests): continuing at batchEnd+1 would skip the rest of
		// the range for good and still let the fetcher's progress pass it. So whenever the
		// reply held a record below the end of the request, the next request continues after
		// the last record instead of at the end of the batch. The re-ask ends the batch as
		// soon as the provider has no further article (no record, or a 423), and it always
		// starts above the current start, so the loop moves on.
		//
		// A range whose tail holds no articles any more costs one extra request per run that
		// way. MaxXHdrReasks bounds the continuations of one batch: a provider that serves
		// very few records per request would otherwise turn one batch into hundreds of round
		// trips. When the fetcher reaches the bound, it checkpoints the covered prefix.
		// Other callers retain the legacy behavior of moving to the next batch.
		next := batchEnd + 1
		if highest >= currentStart && highest < batchEnd {
			if reask < MaxXHdrReasks {
				next = highest + 1
				reask++
			} else {
				if fetchRange {
					return &XHdrContinuationLimit{Last: highest}
				}
				log.Printf("[NNTP-CLIENT] XHdrStreamed ng '%s': %d continuations in range %d-%d, last record %d: giving up on the rest of the batch (provider caps the records per request?)",
					groupName, reask, currentStart, batchEnd, highest)
			}
		}
		if next == batchEnd+1 {
			reask = 0 // this batch is done: the next one starts with a full budget
		}
		currentStart = next

	}
	if fetchRange && emptyEnd {
		if err := c.checkAfterEmptyEnd(groupName, start, end); err != nil {
			return err
		}
	}
	return nil // the deferred close ends the stream
}

// checkAfterEmptyEnd is the last step of a fetcher listing (fetchRange) whose final request
// ended on a 423 or on a complete reply without a record: no later command on the connection
// would read reply lines that a broken server sends after that answer in a later segment
// (unreadReplyBytes sees only what has arrived), and the fetcher would pass the numbers as
// empty. So the group is selected again with GROUP: the reply must be a 211 that names the
// group (ignoring case, as for every request of the listing: selectedIs), with nothing unread
// behind it. Data that is no GROUP answer (a 1xx-3xx line other than a parseable 211, or a
// line without a status code) is ErrStrayReply, a 211 for another group ErrWrongGroup, and a
// GROUP failure (411, 480, 5xx, a timeout) is returned as what it is; in every case the pool
// closes the connection and the listing does not count. The fetcher already sends GROUP to every
// provider (DATE may be missing on old XHDR servers). After a 423 to a request that is not the
// last, the next request selects the group first anyway (settleGroup); stray lines after a
// complete reply that arrive in a later segment otherwise stay the limit accepted at
// keepsGroup. What this check cannot see: bytes a server sends only after the 211.
func (c *BackendConn) checkAfterEmptyEnd(groupName string, start, end int64) error {
	c.mux.Lock()
	defer c.mux.Unlock()
	if !c.IsConnected() {
		return fmt.Errorf("not connected")
	}
	if n := c.unreadReplyBytes(); n > 0 {
		c.selected = nil
		c.selectedAs = ""
		return fmt.Errorf("%w: %d unread bytes after the empty end of XHDR %d-%d", ErrStrayReply, n, start, end)
	}
	_, code, err := c.selectGroupLocked(groupName)
	if err != nil {
		var pe textproto.ProtocolError
		if errors.As(err, &pe) || (code >= 100 && code < 400) {
			return fmt.Errorf("%w: GROUP %s after the empty end of XHDR %d-%d (code %d): %w", ErrStrayReply, groupName, start, end, code, err)
		}
		return fmt.Errorf("GROUP %s after the empty end of XHDR %d-%d (code %d): %w", groupName, start, end, code, err)
	}
	if !c.selectedIs(groupName) {
		return fmt.Errorf("%w: GROUP %s after the empty end of XHDR %d-%d named %q", ErrWrongGroup, groupName, start, end, c.selectedAs)
	}
	if n := c.unreadReplyBytes(); n > 0 {
		c.selected = nil
		c.selectedAs = ""
		return fmt.Errorf("%w: %d unread bytes after the GROUP %s that ended XHDR %d-%d", ErrStrayReply, n, groupName, start, end)
	}
	return nil
}

// MaxXHdrReasks bounds how often XHdrStreamed continues one batch after the last record of a
// reply that ended below the end of its request (a provider that caps the records per
// request). Past it the batch ends where it would have ended without the continuations.
var MaxXHdrReasks = 16

// xhdrMsgIDMaxLine caps one reply line of a Message-ID XHDR (xhdrStreamedBatch).
const xhdrMsgIDMaxLine = 4096

// XHdrStreamedBatch performs XHDR command and streams results line by line through a channel
func (c *BackendConn) XHdrStreamedBatch(groupName, field string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}) error {
	_, err := c.xhdrStreamedBatch(groupName, field, start, end, xhdrChan, shutdownChan, false, nil)
	return err
}

// xhdrStreamedBatch is XHdrStreamedBatch with the highest article number it streamed (0 when
// the reply held no usable record, so a positive value also means "at least one record"):
// XHdrStreamed needs it to continue a reply whose records end below the end of the request.
// Every reply line it reads but does not stream is counted in stats (nil: not counted).
func (c *BackendConn) xhdrStreamedBatch(groupName, field string, start, end int64, xhdrChan chan<- HeaderLine, shutdownChan <-chan struct{}, fetchRange bool, stats *XHdrRangeStats) (highest int64, err error) {
	if err := validGroupArg(groupName); err != nil {
		return highest, err
	}
	if err := validTokenArg(field, false); err != nil {
		return highest, fmt.Errorf("XHDR field: %w", err)
	}
	c.mux.Lock()
	if !c.IsConnected() {
		c.mux.Unlock()
		return highest, fmt.Errorf("not connected")
	}
	c.mux.Unlock()

	// Limit to 1000 articles maximum to prevent SQLite overload
	const maxFetchLimit = 1000
	if end > 0 && (end-start+1) > maxFetchLimit {
		end = start + maxFetchLimit - 1
	}
	// The group is selected once per connection, not once per window: xhdrStreamed asks a
	// range in windows of 1000 numbers, and before each one sent GROUP again (a provider's
	// log showed "GROUP g / XHDR 11-1010 / GROUP g / XHDR 1011-2010 / ..." on one connection).
	// A window above the remembered Last selects again for fresh counts.
	need := end
	if end <= 0 {
		need = start
	}
	groupInfo, code, err := c.selectGroupFor(groupName, need)
	if err != nil || groupInfo == nil {
		if code == 411 {
			return highest, fmt.Errorf("XHDR group '%s': %w", groupName, ErrNewsgroupNotFound)
		}
		return highest, fmt.Errorf("failed to select group '%s': code=%d err=%w", groupName, code, err)
	}
	if fetchRange {
		// the fetcher passes numbers the listing shows empty: the XHDR must run under the
		// group asked for, not under a 211 that named another one (case aside)
		c.mux.Lock()
		ok, as := c.selectedIs(groupName), c.selectedAs
		c.mux.Unlock()
		if !ok {
			return highest, fmt.Errorf("%w: GROUP %s answered for %q, XHDR %d-%d not sent", ErrWrongGroup, groupName, as, start, end)
		}
	}
	if end > groupInfo.Last {
		return highest, ErrOutOfRange
	}
	defer c.settleGroup(&err)
	if c.dconn != nil && strings.EqualFold(field, "message-id") {
		// A message-id has at most 250 octets: a reply line over 4 KiB fails with
		// ErrResponseLineTooLong and the pool closes the connection. The cap stays on a
		// failed connection; otherwise the configured one comes back.
		prev := int(c.dconn.maxLine.Load())
		if prev <= 0 || prev > xhdrMsgIDMaxLine {
			c.dconn.setMaxLine(xhdrMsgIDMaxLine)
		}
		defer func() {
			if !errors.Is(err, ErrResponseLineTooLong) {
				c.dconn.setMaxLine(prev)
			}
		}()
	}
	c.lastUsed = time.Now()
	// One window of at most 1000 lines is one exchange (after the GROUP above, which has its
	// own). The time its lines wait for the reader of xhdrChan counts; the wait for that
	// reader between two windows (xhdrStreamed) does not.
	defer c.boundExchange()()
	//log.Printf("XHdrStreamed group '%s' field '%s' start=%d end=%d", groupName, field, start, end)

	// The server may not return more lines than articles requested (A-nntp-client-1).
	maxLines := int64(1)
	var id uint
	if end > 0 {
		id, err = c.sendCmd("XHDR %s %d-%d", field, start, end)
		if end >= start {
			maxLines = end - start + 1
		}
	} else {
		id, err = c.sendCmd("XHDR %s %d-%d", field, start, start)
	}
	if err != nil {
		return highest, fmt.Errorf("failed to send XHDR command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id) // Always clean up response state

	// Check for shutdown before reading initial response
	if c.WantShutdown(shutdownChan) {
		log.Printf("XHdrStreamed: Worker received shutdown signal, stopping")
		return highest, fmt.Errorf("shutdown requested")
	}

	code, message, err := c.TextConn.ReadCodeLine(221)
	if err != nil {
		if code == AuthRequired {
			return highest, authRequiredErr("XHDR", code, message)
		}
		if code == 423 {
			// RFC 3977 8.3.2: no article in that range, and only this code says so. The
			// status line was read completely, so the connection is still in sync;
			// XHdrStreamed takes it as the end of a continued range and the pool keeps
			// the connection. A 420 ("no article selected") is not this answer and stays
			// an error.
			return highest, fmt.Errorf("XHDR ng '%s': %d %s: %w", groupName, code, strings.TrimSpace(message), ErrNoArticlesInRange)
		}
		return highest, fmt.Errorf("failed to read XHDR response: %w", err)
	}

	if code != 221 {
		return highest, fmt.Errorf("XHDR failed: ng: '%s' %d %s", groupName, code, message)
	}

	// Read multiline response line by line and send to channel immediately.
	// Every error return leaves the response unread: the pool wrapper
	// force-closes the connection on any error.
	var lineCount int64
	for {
		// Check for shutdown signal between reads
		if c.WantShutdown(shutdownChan) {
			log.Printf("XHdrStreamed: Worker received shutdown signal, stopping")
			return highest, fmt.Errorf("shutdown requested")
		}

		line, err := c.TextConn.ReadLine()
		if err != nil {
			// a cut-off stream is an error, not a complete result
			log.Printf("[ERROR] XHdrStreamed read error ng: '%s' err='%v'", groupName, err)
			return highest, fmt.Errorf("XHDR stream ng '%s': %w", groupName, err)
		}

		// Check for end marker
		if line == DOT {
			break
		}

		lineCount++
		if lineCount > maxLines {
			return highest, fmt.Errorf("%w: XHDR returned more lines than requested (%d) ng '%s'", ErrResponseTooLarge, maxLines, groupName)
		}

		// Parse the header line
		header, parseErr := c.parseHeaderLine(field, line)
		if parseErr != nil {
			log.Printf("[ERROR] XHdrStreamed parse error ng: '%s' err='%v'", groupName, parseErr)
			stats.drop(true)
			continue // Skip malformed lines
		}
		if header.ArticleNum <= 0 {
			stats.drop(true)
			continue // Skip invalid article numbers (A-nntp-client-7)
		}
		if fetchRange && (header.ArticleNum < start || header.ArticleNum > end) {
			log.Printf("[ERROR] XHdrStreamed ng: '%s' article number %d outside %d-%d: skipped", groupName, header.ArticleNum, start, end)
			stats.dropOutside(header.ArticleNum)
			continue // Skip records outside the requested range
		}

		if c.WantShutdown(shutdownChan) {
			log.Printf("XHdrStreamed: Worker received shutdown signal, stopping")
			return highest, fmt.Errorf("shutdown requested")
		}

		xhdrChan <- header
		if header.ArticleNum > highest {
			highest = header.ArticleNum
		}
	}

	// Don't close channel here - let the main function handle it
	return highest, nil
}

// ListGroup retrieves article numbers for a specific group
func (c *BackendConn) ListGroup(groupName string, start, end int64) ([]int64, error) {
	if err := validGroupArg(groupName); err != nil {
		return nil, err
	}
	c.mux.Lock()
	defer c.mux.Unlock()

	if !c.IsConnected() {
		return nil, fmt.Errorf("not connected")
	}

	c.lastUsed = time.Now()
	// LISTGROUP selects the group (RFC 3977 6.1.2) or, failing, leaves the selection as it
	// was; its counts are not parsed here, so the next command selects again.
	c.selected = nil
	c.selectedAs = ""

	var id uint
	var err error
	if start > 0 && end > 0 {
		id, err = c.sendCmd("LISTGROUP %s %d-%d", groupName, start, end)
	} else {
		id, err = c.sendCmd("LISTGROUP %s", groupName)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to send LISTGROUP command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id) // Always clean up response state

	code, message, err := c.TextConn.ReadCodeLine(211)
	if err != nil {
		if code == AuthRequired {
			return nil, authRequiredErr("LISTGROUP", code, message)
		}
		return nil, fmt.Errorf("failed to read LISTGROUP response: %w", err)
	}

	if code != 211 {
		return nil, fmt.Errorf("LISTGROUP failed: %d %s", code, message)
	}

	// Use your existing readMultilineResponse function!
	lines, err := c.readMultilineResponse("listgroup")
	if err != nil {
		return nil, fmt.Errorf("failed to read article numbers: %w", err)
	}

	// Parse article numbers
	var articleNums []int64
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		num, err := strconv.ParseInt(line, 10, 64)
		if err != nil {
			continue // Skip invalid numbers
		}
		articleNums = append(articleNums, num)
	}

	return articleNums, nil
}

// responseBudget returns the octet budget of a multi-line response of kind src
// (readMultilineResponse): article/headers/body use MaxArticleResponseBytes,
// everything else MaxListResponseBytes. 0 selects the default, a negative
// value means unlimited (returned as 0).
func (c *BackendConn) responseBudget(src string) int64 {
	var v, def int64
	switch src {
	case "article", "headers", "body":
		v, def = c.Backend.MaxArticleResponseBytes, DefaultClientMaxArticleBytes
	default:
		v, def = c.Backend.MaxListResponseBytes, DefaultClientMaxListBytes
	}
	switch {
	case v == 0:
		return def
	case v < 0:
		return 0
	}
	return v
}

// readMultilineResponse reads a multi-line response ending with "."
func (c *BackendConn) readMultilineResponse(src string) ([]string, error) {
	return c.readMultilineResponseMax(src, 0)
}

// readMultilineResponseMax is readMultilineResponse with a line limit of its own: maxLines > 0
// lowers the limit for src to maxLines (more lines are ErrResponseTooLarge and the connection
// is closed, as for the other limits).
func (c *BackendConn) readMultilineResponseMax(src string, maxLines int64) ([]string, error) {
	var lines []string
	lineCount := 0
	budget := c.responseBudget(src) // 0: unlimited
	var total int64
	maxReadLines := MaxReadLines // Use the constant defined in your package

	switch src {

	case "article":
		// For ARTICLE, we expect headers and body
		maxReadLines = MaxReadLinesArticle

	case "headers":
		// For HEAD, we expect only headers
		maxReadLines = MaxReadLinesHeaders

	case "body":
		maxReadLines = MaxReadLinesBody // BODY can be large, but we limit it

	default:
		// pass
		/*
			case "list":
				// For LIST, we expect group names and info
				maxReadLines = MaxReadLinesList

			case "overview":
				// For XOVER, we expect overview lines
				maxReadLines = MaxReadLinesOverview

			case "xover":
				maxReadLines = MaxReadLinesOverview

			case "xhdr":
				maxReadLines = MaxReadLinesXHDR

			case "listgroup":
				maxReadLines = MaxReadLinesListGroup
		*/

	}
	if maxLines > 0 && maxLines < int64(maxReadLines) {
		maxReadLines = int(maxLines)
	}
	for {
		line, err := c.TextConn.ReadLine()
		if err != nil {
			if errors.Is(err, ErrResponseLineTooLong) {
				c.forceClose = true // a limit was exceeded: never reuse this connection
			}
			return nil, err
		}

		// Check for end marker
		if line == "." {
			break
		}

		// a line beyond the limit (checked after the end marker, so exactly maxReadLines
		// lines and the dot are accepted)
		if lineCount >= maxReadLines {
			if c.conn != nil {
				_ = c.conn.Close() // Close connection on limit reached
			}
			c.forceClose = true
			return nil, fmt.Errorf("%w: too many lines in response (limit: %d)", ErrResponseTooLarge, maxReadLines)
		}

		total += int64(len(line)) + 2 // CRLF
		if budget > 0 && total > budget {
			if c.conn != nil {
				_ = c.conn.Close() // Close connection on limit reached
			}
			c.forceClose = true
			return nil, fmt.Errorf("%w: %s response over %d bytes", ErrResponseTooLarge, src, budget)
		}

		// Handle dot-stuffing (lines starting with .. become .)
		if strings.HasPrefix(line, "..") {
			line = line[1:]
		}

		lines = append(lines, line)
		lineCount++
	}

	return lines, nil
}

// ParseArticleLines parses article lines into headers and body
func ParseLegacyArticleLines(messageID string, lines []string, bulkmode bool) (*models.Article, error) {
	article := &models.Article{
		MessageID: messageID,
		Headers:   make(map[string][]string),
	}

	// Find the separator between headers and body
	bodyStart := -1
	for i, line := range lines {
		if line == "" {
			bodyStart = i + 1
			break
		}
	}

	if bodyStart == -1 {
		return nil, fmt.Errorf("malformed article: no header-body separator found in msgId='%s'", messageID)
	}

	// Parse headers
	if err := ParseHeaders(article, lines[:bodyStart-1]); err != nil {
		return nil, err
	}

	// RFC 3977 §8.1.1 :bytes: the whole article with CRLF line ends (also for an empty body)
	article.Bytes = common.WireArticleSize(lines[:bodyStart-1], lines[bodyStart:])

	// Parse article
	if bodyStart < len(lines) {
		article.BodyText = strings.Join(lines[bodyStart:], "\n")
		article.Lines = len(lines) - bodyStart
		if !bulkmode {
			// original body lines for peering
			article.NNTPhead = lines[:bodyStart-1]
			article.NNTPbody = lines[bodyStart:]
		}
	}
	article.Subject = common.GetHeaderFirst(article.Headers, "subject")
	article.FromHeader = common.GetHeaderFirst(article.Headers, "from")
	article.Path = common.GetHeaderFirst(article.Headers, "path")
	article.References = common.GetHeaderFirst(article.Headers, "references")
	article.RefSlice = utils.ParseReferences(article.References) // capture all references for thread chain analysis
	article.DateString = common.GetHeaderFirst(article.Headers, "date")
	return article, nil
}

func MultiLineHeaderToMergedString(vals []string) string {
	if len(vals) == 0 {
		return ""
	}
	if len(vals) == 1 {
		return vals[0] // Fast path for single-line headers (most common case)
	}
	return strings.Join(vals, "\n") // Ultra fast for multi-line
}

// parseHeaders parses header lines into the article headers map
func ParseHeaders(article *models.Article, headerLines []string) error {
	var currentHeader string

	for _, line := range headerLines {
		if line == "" {
			break
		}

		// Check for header continuation (line starts with space or tab)
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			if currentHeader != "" {
				// Append to previous header
				existing := article.Headers[currentHeader]
				if len(existing) > 0 {
					existing[len(existing)-1] += " " + strings.TrimSpace(line)
					article.Headers[currentHeader] = existing
				}
			}
			continue
		}

		// Parse new header
		colonPos := strings.Index(line, ":")
		if colonPos == -1 {
			continue // Skip malformed headers
		}

		headerName := strings.TrimSpace(line[:colonPos])
		headerValue := strings.TrimSpace(line[colonPos+1:])

		currentHeader = strings.ToLower(headerName)
		if strings.ToLower(headerName) == "xref" {
			currentHeader = ""
			continue
		}
		switch strings.ToLower(headerName) {
		case "newsgroups", "date", "references", "subject", "from", "path",
			// the bulk paths' fallback dates (processor fallbackDateHeaders: issues.md #9)
			"posted", "date-received", "nntp-posting-date", "injection-date", "x-original-date":
			//pass
		default:
			// not needed
			currentHeader = ""
			continue
		}
		article.Headers[currentHeader] = append(article.Headers[currentHeader], headerValue)
	}
	article.HeadersJSON = MultiLineHeaderToMergedString(headerLines)
	return nil
}

// parseGroupLine parses a single line from LIST command response
func ParseGroupLine(line string) (GroupInfo, error) {
	// Format: "group last first posting"
	parts := strings.Fields(line)
	if len(parts) < 4 {
		return GroupInfo{}, fmt.Errorf("malformed group line: %s", line)
	}

	last, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return GroupInfo{}, fmt.Errorf("invalid last article number in group line: %s", line)
	}
	first, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return GroupInfo{}, fmt.Errorf("invalid first article number in group line: %s", line)
	}
	postingOK := parts[3] == "y"

	count := int64(0)
	if last >= first {
		count = last - first + 1
	}

	return GroupInfo{
		Name:      parts[0],
		Count:     count,
		First:     first,
		Last:      last,
		PostingOK: postingOK,
		Status:    parts[3],
	}, nil
}

// parseOverviewLine parses a single XOVER response line
// Format: articlenum<tab>subject<tab>from<tab>date<tab>message-id<tab>references<tab>bytes<tab>lines
func (c *BackendConn) parseOverviewLine(line string) (OverviewLine, error) {
	parts := strings.Split(line, "\t")
	if len(parts) < 7 {
		return OverviewLine{}, fmt.Errorf("malformed XOVER line: %s", line)
	}

	articleNum, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || articleNum <= 0 {
		return OverviewLine{}, fmt.Errorf("invalid article number in XOVER line: %q", parts[0])
	}
	bytes, _ := strconv.ParseInt(parts[6], 10, 64)
	lines := int64(0)
	if len(parts) > 7 {
		lines, _ = strconv.ParseInt(parts[7], 10, 64)
	}

	return OverviewLine{
		ArticleNum: articleNum,
		Subject:    parts[1],
		From:       parts[2],
		Date:       parts[3],
		MessageID:  trimOverviewMessageID(parts[4]),
		References: parts[5],
		Bytes:      bytes,
		Lines:      lines,
	}, nil
}

// trimOverviewMessageID removes the SP and HT around a message-id taken from an overview or
// XHDR reply: some servers answer "1  <id@host>" or a field with a leading blank, and the id
// with its blank would fail the argument check of ARTICLE (validMessageIDArg), so a valid
// article would be skipped. Only the surrounding blanks go; the id itself is not touched.
func trimOverviewMessageID(id string) string {
	return strings.Trim(id, " \t")
}

// parseHeaderLine parses a single XHDR response line of the header field
// Format: articlenum<space>header-value. For the Message-ID field the value is trimmed
// (trimOverviewMessageID); the values of other fields are returned as sent.
func (c *BackendConn) parseHeaderLine(field, line string) (HeaderLine, error) {
	parts := strings.SplitN(line, " ", 2)
	if len(parts) < 2 {
		return HeaderLine{}, fmt.Errorf("malformed XHDR line: %s", line)
	}

	articleNum, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		log.Printf("Invalid article number in XHDR line: %q", parts[0])
		return HeaderLine{}, fmt.Errorf("invalid article number in XHDR line: %q", parts[0])
	}
	headerline := HeaderLine{
		ArticleNum: articleNum,
		Value:      parts[1],
	}
	if strings.EqualFold(field, "message-id") {
		headerline.Value = trimOverviewMessageID(headerline.Value)
	}
	return headerline, nil
}

// SendCheckMultiple sends CHECK commands for multiple message IDs without returning responses!
// Registers each command ID with the demuxer for proper response routing
func (c *BackendConn) SendCheckMultiple(messageIDs []*string, readCHECKResponsesChan chan *ReadRequest, job *CHTTJob, demuxer *ResponseDemuxer) (checksSent uint64, err error) {
	c.mux.Lock()

	if !c.IsConnected() {
		c.mux.Unlock()
		return 0, fmt.Errorf("not connected")
	}

	if c.ModeReader {
		c.mux.Unlock()
		return 0, fmt.Errorf("cannot check article in reader mode")
	}
	c.lastUsed = time.Now()
	c.mux.Unlock()

	if len(messageIDs) == 0 {
		return 0, fmt.Errorf("no message IDs provided")
	}

	// Reject an invalid message-id before any CHECK of the batch is written
	// (nntp-transfer drops them when it builds the batch).
	for _, msgID := range messageIDs {
		if msgID == nil || *msgID == "" {
			continue // skipped below
		}
		if err := validMessageIDArg(*msgID); err != nil {
			return 0, fmt.Errorf("CHECK: %w", err)
		}
	}

	//writer := bufio.NewWriter(c.conn)
	//defer writer.Flush()
	//log.Printf("Newsgroup: '%s' | SendCheckMultiple commands for %d message IDs", *job.Newsgroup, len(messageIDs))

	for n, msgID := range messageIDs {
		if msgID == nil || *msgID == "" {
			log.Printf("Newsgroup: '%s' | Skipping empty message ID in CHECK command", *job.Newsgroup)
			continue
		}
		//log.Printf("Newsgroup: '%s' | CHECK '%s' acquire c.mux.Lock() (%d/%d)", *job.Newsgroup, *msgID, n+1, len(messageIDs))
		c.mux.Lock()
		cmdID, err := c.sendCmd("CHECK %s", *msgID)
		c.mux.Unlock()
		if err != nil {
			return checksSent, fmt.Errorf("failed to send CHECK '%s': %w", *msgID, err)
		}

		checksSent++

		// Register command ID with demuxer as TYPE_CHECK
		demuxer.RegisterCommand(cmdID, TYPE_CHECK)

		//log.Printf("Newsgroup: '%s' | CHECK sent '%s' (CmdID=%d) pass notify to readResponsesChan=%d", *job.Newsgroup, *msgID, cmdID, len(readCHECKResponsesChan))
		//readCHECKResponsesChan <- &ReadRequest{CmdID: cmdID, Job: job, MsgID: msgID, N: n + 1, Reqs: len(messageIDs)}
		readCHECKResponsesChan <- GetReadRequest(cmdID, job, msgID, n+1, len(messageIDs))
		//log.Printf("Newsgroup: '%s' | CHECK notified response reader '%s' (CmdID=%d) readCHECKResponsesChan=%d", *job.Newsgroup, *msgID, cmdID, len(readCHECKResponsesChan))
	}

	// Update job counter with how many CHECK commands were actually sent
	job.Mux.Lock()
	job.CheckSentCount += checksSent
	job.Mux.Unlock()

	return checksSent, nil
}

// StreamCheckBatch bounds the work a rolling sender does before checking
// for replies again. The command count and byte windows can limit it further.
const StreamCheckBatch = 32

// CheckFlushError includes every command in the failed flush. Some bytes
// may have reached the peer even though the group was never registered.
type CheckFlushError struct {
	err       error
	attempted int
}

func (e *CheckFlushError) Error() string  { return "flush CHECK batch: " + e.err.Error() }
func (e *CheckFlushError) Unwrap() error  { return e.err }
func (e *CheckFlushError) Attempted() int { return e.attempted }

// SendCheckBatch writes a burst for a single rolling MODE STREAM writer.
// The caller reserves space in both the request and response queues. Only
// flushed groups are registered. A write failure retires the connection.
func (c *BackendConn) SendCheckBatch(ids []*string, requests chan *ReadRequest, job *CHTTJob, demux *ResponseDemuxer) (int, error) {
	if len(ids) == 0 || len(ids) > StreamCheckBatch || len(ids) > cap(requests)-len(requests) {
		return 0, fmt.Errorf("CHECK batch of %d exceeds available window or is empty", len(ids))
	}
	for _, id := range ids {
		if id == nil {
			return 0, fmt.Errorf("CHECK: %w", ErrInvalidCommandArg)
		}
		if err := validMessageIDArg(*id); err != nil {
			return 0, fmt.Errorf("CHECK: %w", err)
		}
	}
	c.mux.Lock()
	defer c.mux.Unlock()
	if !c.IsConnected() || c.ModeReader {
		return 0, fmt.Errorf("CHECK requires a connected non-reader socket")
	}
	c.lastUsed = time.Now()
	tc := c.TextConn
	var commands [StreamCheckBatch]uint
	sent := 0
	for i, id := range ids {
		// Preserve the textproto request/response sequence used by TAKETHIS.
		cmd := tc.Next()
		commands[i] = cmd
		tc.StartRequest(cmd)
		// bufio.Writer retains the first error until Flush.
		tc.W.WriteString("CHECK ")
		tc.W.WriteString(*id)
		tc.W.WriteString("\r\n")
		tc.EndRequest(cmd)
		if i+1 < len(ids) && tc.W.Available() >= len(*ids[i+1])+len("CHECK \r\n") {
			continue
		}
		if err := tc.W.Flush(); err != nil {
			return sent, &CheckFlushError{err: err, attempted: i + 1}
		}
		for j := sent; j <= i; j++ {
			demux.RegisterCommand(commands[j], TYPE_CHECK)
			requests <- GetReadRequest(commands[j], job, ids[j], j+1, len(ids))
		}
		job.Mux.Lock()
		job.CheckSentCount += uint64(i + 1 - sent)
		job.Mux.Unlock()
		sent = i + 1
	}
	return sent, nil
}

// transferHeaders builds the header lines of an article for an outbound
// transfer (TAKETHIS and IHAVE): relay the stored header block where it is
// complete (RFC 5537 §3.6), rebuild it with ReconstructHeaders where it is
// incomplete (web posts, rows without headers_json). An error means the
// article must not be transferred; common.ErrRelayHeadersInvalid marks the
// unsafe stored blocks and the articles with a header (Path excepted) or body
// line over 998 octets, which the caller skips (the connection stays healthy).
func transferHeaders(article *models.Article, nntphostname *string, newsgroup string) ([]string, error) {
	host := ""
	if nntphostname != nil {
		host = *nntphostname
	}
	var headers []string
	var err error
	if article.HeadersJSON != "" {
		headers, err = common.RelayHeaders(article, host)
	}
	if article.HeadersJSON == "" || errors.Is(err, common.ErrRelayHeadersIncomplete) {
		headers, err = common.ReconstructHeaders(article, true, nntphostname, newsgroup)
	}
	if err != nil {
		return nil, err
	}
	// RFC 5322 §2.1.1: never send a line over 998 octets (the Path line excepted: it grows
	// by our own identity); such an article is skipped like an unsafe stored block
	if common.HasLongHeaderLine(headers) || common.HasLongBodyLine(nil, article.BodyText) || (article.TransitBody != nil && article.TransitBody.LongestLine() > common.MaxLineOctets) {
		return nil, fmt.Errorf("%w: line longer than %d octets", common.ErrRelayHeadersInvalid, common.MaxLineOctets)
	}
	return headers, nil
}

// IHave offers one article to a transit peer with IHAVE (RFC 3977 §6.3.2), the
// fallback for peers without streaming (plan transfer-ihave-fallback). Unlike
// the pipelined CHECK/TAKETHIS path it is synchronous and takes c.mux for the
// whole exchange, like PostArticleContext: one article, one answer.
//
// The returned code is the peer's status; err is nil exactly for the four
// outcomes the caller counts and decides on:
//
//	235 - transferred and accepted
//	435 - not wanted (the peer has it, or refuses the id; also accepted after
//	      the article: non-conforming peers answer it there)
//	436 - transfer failed, try again later (before or after the article)
//	437 - rejected: do not offer it again (before or after the article)
//
// Everything else returns an error: a 480 wraps ErrAuthRequired, 500/501 (no
// IHAVE), 502 (transfer permission denied) and a MODE READER connection wrap
// ErrIHaveUnsupported — they leave the connection usable, the caller stops
// offering articles (it must not reconnect into the same refusal). 480 and the
// three refusal codes are handled before and after the article: a peer may
// read the article first and refuse afterwards. An
// unsafe or incomplete header block is skipped before anything is written
// (common.ErrRelayHeadersInvalid, ErrInvalidCommandArg; the connection stays
// connected). A read error, EOF or any other status force-closes the
// connection: the article may be half-sent and the peer's state is unknown.
//
// txBytes is the number of octets of the article handed to the connection (headers,
// separator, dot-stuffed body and terminator), 0 when nothing was written. A MODE READER
// connection is refused up front with ErrIHaveUnsupported (innd answers IHAVE with 500
// there): get the connection with MODE_NONE_MV.
//
// Both replies are read with ReadCodeLine(0): the status is never matched against an
// expected code (that would hide it in a *textproto.Error), so a multi-line reply is
// the only protocol error left and it force-closes the connection instead of silently
// leaving its continuation lines in the read buffer.
func (c *BackendConn) IHave(article *models.Article, nntphostname *string, newsgroup string) (code int, txBytes int, err error) {
	c.mux.Lock()
	defer c.mux.Unlock()

	if !c.IsConnected() {
		return 0, 0, fmt.Errorf("not connected")
	}
	if c.ModeReader {
		// innd hands a MODE READER connection to nnrpd, which has no IHAVE: the
		// sentinel takes the caller to its "stop the run" path (a reconnect would
		// meet the same refusal).
		return 0, 0, fmt.Errorf("%w: IHAVE '%s' on a MODE READER connection: use a transit connection (MODE_NONE_MV)", ErrIHaveUnsupported, article.MessageID)
	}

	headers, err := transferHeaders(article, nntphostname, newsgroup)
	if err != nil {
		if errors.Is(err, common.ErrRelayHeadersInvalid) {
			log.Printf("[NNTP-CLIENT] Newsgroup: '%s' | skip IHAVE '%s': %v", newsgroup, article.MessageID, err)
		}
		return 0, 0, err
	}
	// RelayHeaders/ReconstructHeaders reject invalid Message-IDs already; this
	// guards the command argument itself (skipped, nothing written).
	if err := validMessageIDArg(article.MessageID); err != nil {
		log.Printf("[NNTP-CLIENT] Newsgroup: '%s' | skip IHAVE: %v", newsgroup, err)
		return 0, 0, err
	}
	c.lastUsed = time.Now()

	id, err := c.sendCmd("IHAVE %s", article.MessageID)
	if errors.Is(err, ErrInvalidCommandArg) {
		return 0, 0, err // refused before writing: the connection is healthy
	}
	if err != nil {
		c.ForceCloseConn()
		return 0, 0, fmt.Errorf("failed to send IHAVE command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id)

	// First response: 335 asks for the article, everything else ends here.
	// ReadCodeLine(0) accepts any status: the switch below decides, and the only
	// error left is a malformed or multi-line reply.
	code, line, err := c.TextConn.ReadCodeLine(0)
	if err != nil && code == 0 {
		c.ForceCloseConn()
		return 0, 0, fmt.Errorf("failed to read IHAVE '%s' response: %w", article.MessageID, err)
	}
	var perr textproto.ProtocolError // a continuation marker ("335-..."): the reply is not complete
	if errors.As(err, &perr) {
		c.ForceCloseConn()
		return code, 0, fmt.Errorf("malformed IHAVE '%s' response: %w", article.MessageID, err)
	}
	switch code {
	case 335:
		// send the article below
	case 435, 436, 437:
		return code, 0, nil // not wanted / deferred / rejected by id: nothing was written
	case AuthRequired:
		return code, 0, authRequiredErr("IHAVE "+article.MessageID, code, line)
	case 500, 501, 502:
		return code, 0, fmt.Errorf("%w: %d %s", ErrIHaveUnsupported, code, strings.TrimSpace(line))
	default:
		c.ForceCloseConn()
		return code, 0, fmt.Errorf("unexpected IHAVE '%s' response: %d %s", article.MessageID, code, strings.TrimSpace(line))
	}

	// Send headers, separator, body (dot-stuffed, byte-exact) and terminator
	writer := c.TextConn.W
	tx, werr := c.writeFeedTransfer(headers, article)
	txBytes += tx
	if werr != nil {
		c.ForceCloseConn()
		return 0, txBytes, fmt.Errorf("failed to write article for IHAVE '%s': %w", article.MessageID, werr)
	}
	if werr := writer.Flush(); werr != nil {
		c.ForceCloseConn()
		return 0, txBytes, fmt.Errorf("failed to flush article data for IHAVE '%s': %w", article.MessageID, werr)
	}

	// Second response: the peer's verdict on the transferred article (any status,
	// see the first read).
	code, line, err = c.TextConn.ReadCodeLine(0)
	if err != nil && code == 0 {
		c.ForceCloseConn()
		return 0, txBytes, fmt.Errorf("failed to read IHAVE '%s' article response: %w", article.MessageID, err)
	}
	if errors.As(err, &perr) {
		c.ForceCloseConn()
		return code, txBytes, fmt.Errorf("malformed IHAVE '%s' article response: %w", article.MessageID, err)
	}
	switch code {
	case 235, 435, 436, 437:
		// accepted / not wanted / deferred / rejected: the caller counts. 435 does
		// not belong here (RFC 3977 §6.3.2), but peers answer it; treating it as a
		// broken exchange would requeue the article forever.
		return code, txBytes, nil
	case AuthRequired:
		return code, txBytes, authRequiredErr("IHAVE "+article.MessageID, code, line)
	case 500, 501, 502:
		// the peer refuses IHAVE itself, only after reading the article: the same
		// sentinel as before the article, so the caller stops instead of booking a
		// connection error and offering the article again forever.
		return code, txBytes, fmt.Errorf("%w: %d %s", ErrIHaveUnsupported, code, strings.TrimSpace(line))
	default:
		c.ForceCloseConn()
		return code, txBytes, fmt.Errorf("unexpected IHAVE '%s' response after the article: %d %s", article.MessageID, code, strings.TrimSpace(line))
	}
}

// SendTakeThisArticleStreaming IS UNSAFE! MUST BE LOCKED AND UNLOCKED OUTSIDE FOR THE WHOLE BATCH!!!
// sends TAKETHIS command and article content without waiting for response
// Returns command ID for later response reading - used for streaming mode
// Registers the command ID with the demuxer for proper response routing
// return value doContinue indicates whether the caller should continue sending more articles
func (c *BackendConn) SendTakeThisArticleStreaming(article *models.Article, nntphostname *string, newsgroup string, demuxer *ResponseDemuxer, readTAKETHISResponsesChan chan *ReadRequest, job *CHTTJob, n int, reqs int) (cmdID uint, txBytes int, err error, doContinue bool) {
	//start := time.Now()
	//c.mux.Lock()
	//defer c.mux.Unlock()

	if !c.IsConnected() {
		//c.mux.Unlock()
		return 0, 0, fmt.Errorf("not connected"), false
	}

	if c.ModeReader {
		//c.mux.Unlock()
		return 0, 0, fmt.Errorf("cannot send article in reader mode"), false
	}
	c.lastUsed = time.Now()
	//c.mux.Unlock()

	// Prepare article for transfer (see transferHeaders). Nothing is written
	// before this decision.
	var headers []string
	headers, err = transferHeaders(article, nntphostname, newsgroup)
	if err != nil {
		if errors.Is(err, common.ErrRelayHeadersInvalid) {
			log.Printf("[NNTP-CLIENT] Newsgroup: '%s' | skip TAKETHIS '%s': %v", newsgroup, article.MessageID, err)
		}
		return 0, 0, err, true
	}
	// RelayHeaders/ReconstructHeaders reject invalid Message-IDs already; this
	// guards the command argument itself (skipped, nothing written).
	if err := validMessageIDArg(article.MessageID); err != nil {
		log.Printf("[NNTP-CLIENT] Newsgroup: '%s' | skip TAKETHIS: %v", newsgroup, err)
		return 0, 0, err, true
	}
	// Send TAKETHIS command
	cmdID, err = c.sendCmd("TAKETHIS %s", article.MessageID)
	if errors.Is(err, ErrInvalidCommandArg) {
		return 0, 0, err, true // refused before writing: the connection is healthy
	}
	if err != nil {
		c.ForceCloseConn() // the pipeline is broken (async: the caller holds c.mux)
		return 0, 0, fmt.Errorf("failed SendTakeThisArticleStreaming command: %w", err), false
	}

	// Cmd flushed the command and the caller holds the connection lock
	// through the transfer. Reuse its writer for the body.
	writer := c.TextConn.W
	tx, err := c.writeFeedTransfer(headers, article)
	txBytes += tx
	if err != nil {
		c.ForceCloseConn()
		return 0, txBytes, fmt.Errorf("failed to write article SendTakeThisArticleStreaming: %w", err), false
	}
	//log.Printf("Newsgroup: '%s' | TAKETHIS sent CmdID=%d '%s' txBytes: %d in %v (sending took: %v) readTAKETHISResponsesChanLen=%d/%d", newsgroup, cmdID, article.MessageID, txBytes, time.Since(start), time.Since(startSend), len(readTAKETHISResponsesChan), cap(readTAKETHISResponsesChan))

	//startFlush := time.Now()
	if err := writer.Flush(); err != nil {
		c.ForceCloseConn()
		return 0, txBytes, fmt.Errorf("failed to flush article data SendTakeThisArticleStreaming: %w", err), false
	}

	//chanStart := time.Now()
	// Register command ID with demuxer as TYPE_TAKETHIS (CRITICAL: must match CHECK pattern)
	demuxer.RegisterCommand(cmdID, TYPE_TAKETHIS)

	//log.Printf("Newsgroup: '%s' | TAKETHIS flushed CmdID=%d '%s' (flushing took: %v) total time: %v readTAKETHISResponsesChan=%d/%d", newsgroup, cmdID, article.MessageID, time.Since(startFlush), time.Since(start), len(readTAKETHISResponsesChan), cap(readTAKETHISResponsesChan))
	// Queue ReadRequest IMMEDIATELY after command (like SendCheckMultiple does at line 1608)
	//readTAKETHISResponsesChan <- &ReadRequest{CmdID: cmdID, Job: job, MsgID: &article.MessageID, N: 1, Reqs: 1}
	rr := GetReadRequest(cmdID, job, &article.MessageID, n+1, reqs) // reuse global struct to reduce GC pressure
	select {
	case readTAKETHISResponsesChan <- rr:
	case <-demuxer.errChan:
		// the connection ended: the reply reader is gone and its full queue stays full
		common.SignalErrChan(demuxer.errChan)
		rr.ClearReadRequest(nil)
		return cmdID, txBytes, fmt.Errorf("connection ended before the reply of TAKETHIS '%s' was queued", article.MessageID), false
	}
	//log.Printf("Newsgroup: '%s' | TAKETHIS notified response reader CmdID=%d '%s' waited %v readTAKETHISResponsesChan=%d/%d", newsgroup, cmdID, article.MessageID, time.Since(chanStart), len(readTAKETHISResponsesChan), cap(readTAKETHISResponsesChan))
	// Return command ID without reading response (streaming mode)
	return cmdID, txBytes, nil, true
}

// PostArticle posts an article using the POST command. It is
// PostArticleContext without a way to interrupt it.
func (c *BackendConn) PostArticle(article *models.Article) (int, error) {
	return c.PostArticleContext(context.Background(), article)
}

// PostArticleContext posts an article using the POST command. When ctx is
// done while the command runs (waiting for the 340, sending the article or
// waiting for the 240), the connection is force-closed: the raw socket is
// closed, so the blocked Read or Write returns at once instead of after the
// idle timeout, and the error wraps the context's cause. A deadline in the past
// would be re-armed by the next deadlineConn.Read; a Close is sticky. The
// connection is unusable afterwards: ForceCloseConn hands it back to its pool,
// which frees the slot (a later ForceCloseConn or Pool.Put by the caller is a
// no-op or closes it again idempotently).
//
// A stop that lands after the article was flushed but before the 240 was read
// may leave the article posted at the provider while the caller sees an error;
// posting it again later gets the provider's duplicate answer (441).
func (c *BackendConn) PostArticleContext(ctx context.Context, article *models.Article) (code int, err error) {
	c.mux.Lock()
	defer c.mux.Unlock()

	if !c.IsConnected() {
		return 0, fmt.Errorf("not connected")
	}
	if ctx.Err() != nil {
		return 0, fmt.Errorf("POST not sent: %w", context.Cause(ctx))
	}
	if dc := c.dconn; dc != nil {
		fired := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(fired)
			c.ForceCloseConn() // closing first: never handed out again; its goroutine waits for c.mux
			_ = dc.Conn.Close()
		})
		defer func() {
			if stop() {
				return // ctx was not done during the command
			}
			<-fired // the close ran or is running: wait, so the caller sees a closed conn
			if err != nil {
				err = fmt.Errorf("POST interrupted: %w: %w", context.Cause(ctx), err)
			}
		}()
	}
	// Prepare article for posting
	headers, err := common.ReconstructHeaders(article, false, nil, "")
	if err != nil {
		return 0, fmt.Errorf("failed to reconstruct headers: %v", err)
	}
	c.lastUsed = time.Now()

	// Send POST command
	id, err := c.sendCmd("POST")
	if err != nil {
		return 0, fmt.Errorf("failed to send POST command: %w", err)
	}

	c.TextConn.StartResponse(id)
	// Read response to POST command
	code, line, err := c.TextConn.ReadCodeLine(340)
	c.TextConn.EndResponse(id)
	if err != nil && code == 0 {
		return code, fmt.Errorf("POST command failed: %s", line)
	}
	switch code {
	case 340:
		// pass, posted

	case 401:
		// RFC 3977 §3.2.1: "401 MODE-READER" asks for MODE READER first
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "MODE-READER") {
			if err := c.SwitchMode(MODE_READER_MV); err != nil {
				return code, fmt.Errorf("POST '%s' failed. switching to reader mode failed: %w", article.MessageID, err)
			}

			// Send POST command again
			id, err := c.sendCmd("POST")
			if err != nil {
				return 0, fmt.Errorf("failed to send POST command: %w", err)
			}
			c.TextConn.StartResponse(id)
			defer c.TextConn.EndResponse(id)
			// Read response to POST command
			code, line, err = c.TextConn.ReadCodeLine(340)
			if err != nil {
				return code, fmt.Errorf("POST command failed: %s", line)
			}
			c.ModeReader = true
		}
	}

	if code != 340 {
		return code, fmt.Errorf("POST command rejected (code %d): %s", code, line)
	}

	// Send headers, separator, body (dot-stuffed, byte-exact) and terminator
	writer := bufio.NewWriter(c.conn)
	if _, err := writeTransfer(writer, headers, article.BodyText, article.Lines, article.TransitBody); err != nil {
		return 0, fmt.Errorf("failed to write article: %w", err)
	}

	// Flush the writer to ensure all data is sent
	if err := writer.Flush(); err != nil {
		return 0, fmt.Errorf("failed to flush article data: %w", err)
	}

	// Read final response
	code, _, err = c.TextConn.ReadCodeLine(240)
	if err != nil {
		return code, fmt.Errorf("failed to read POST response: %w", err)
	}

	// Parse response codes
	// 240 - article posted successfully
	// 441 - posting failed
	return code, nil
}

// dotStuff returns line with an extra leading "." when it starts with "."
// (RFC 3977 §3.1.1).
func dotStuff(line string) string {
	if strings.HasPrefix(line, ".") {
		return "." + line
	}
	return line
}

// writeArticleLines writes an article in the POST/TAKETHIS wire format: every
// header line dot-stuffed + CRLF, an empty line, every stored body
// line dot-stuffed + CRLF, then "." CRLF. It returns the bytes written into w
// (the caller flushes).
func writeArticleLines(w *bufio.Writer, headers []string, body string, lines int) (int, error) {
	return writeTransfer(w, headers, body, lines, nil)
}

// writeFeedTransfer runs under the connection lock after IHAVE or TAKETHIS
// has flushed the command. Keep TLS, compression and buffered data on the
// normal writer. Only a bare TCP socket can gather the chunks with writev.
func (c *BackendConn) writeFeedTransfer(headers []string, article *models.Article) (int, error) {
	w, dc, body := c.TextConn.W, c.dconn, article.TransitBody
	if body != nil && dc != nil && w.Buffered() == 0 {
		if tcp, ok := dc.Conn.(*net.TCPConn); ok {
			return dc.writeTransit(tcp, w.AvailableBuffer(), headers, body)
		}
	}
	return writeTransfer(w, headers, article.BodyText, article.Lines, body)
}

var transitTerminator = []byte(DOT + CRLF)

func (dc *deadlineConn) writeTransit(tcp *net.TCPConn, head []byte, headers []string, body *models.TransitBody) (int, error) {
	if err := dc.armWriteDeadline(); err != nil {
		return 0, err
	}
	for _, h := range headers {
		head = append(head, dotStuff(h)...)
		head = append(head, CRLF...)
	}
	head = append(head, CRLF...)
	vec := append(dc.writeVec[:0], head)
	vec = body.AppendBuffers(vec)
	vec = append(vec, transitTerminator)
	// WriteTo consumes the vector, including on partial writes. Retain the
	// original slice to clear all references before the body is recycled.
	dc.writeVec = vec
	n, err := body.WriteTransit(tcp, vec)
	clear(dc.writeVec)
	if dc.ctr != nil {
		dc.count(&dc.ctr.txRaw, &dc.ctr.txWire, int(n))
	}
	if err == nil && int(n) != len(head)+body.Size()+len(transitTerminator) {
		err = io.ErrShortWrite
	}
	return int(n), err
}

func writeTransfer(w *bufio.Writer, headers []string, body string, lines int, wire *models.TransitBody) (int, error) {
	total := 0
	for _, h := range headers {
		n, err := w.WriteString(dotStuff(h))
		total += n
		if err == nil {
			n, err = w.WriteString(CRLF)
			total += n
		}
		if err != nil {
			return total, fmt.Errorf("write header line: %w", err)
		}
	}
	n, err := w.WriteString(CRLF)
	total += n
	if err != nil {
		return total, fmt.Errorf("write header/body separator: %w", err)
	}
	// Keep trailing empty lines and strip one CR per line. Splitting into
	// a slice and building a new string per line multiplied allocations by
	// the number of receiving peers for large binary articles.
	// A single blank line and zero lines both join to the empty string.
	if wire != nil {
		written, err := wire.WriteTo(w)
		total += int(written)
		if err != nil {
			return total, fmt.Errorf("write transit body: %w", err)
		}
	} else if body != "" || lines == 1 {
		for line := range strings.SplitSeq(body, "\n") {
			if strings.HasPrefix(line, ".") {
				if err := w.WriteByte('.'); err != nil {
					return total, fmt.Errorf("write stuffing dot: %w", err)
				}
				total++
			}
			n, err := w.WriteString(strings.TrimSuffix(line, "\r"))
			total += n
			if err != nil {
				return total, fmt.Errorf("write body line: %w", err)
			}
			n, err = w.WriteString(CRLF)
			total += n
			if err != nil {
				return total, fmt.Errorf("write body line: %w", err)
			}
		}
	}
	n, err = w.WriteString(DOT + CRLF)
	total += n
	if err != nil {
		return total, fmt.Errorf("write article terminator: %w", err)
	}
	return total, nil
}

// SwitchMode switches the NNTP connection to a specific mode
// Supported modes: "reader", "stream"
func (c *BackendConn) SwitchMode(mode int) error {
	switch mode {
	case MODE_NONE_MV:
		return nil // no switch: IHAVE on a transit connection
	case MODE_READER_MV:
		return c.SwitchToModeReader()
	case MODE_STREAM_MV:
		return c.SwitchToModeStream()
	default:
		return fmt.Errorf("unsupported mode: %d (supported: reader, stream)", mode)
	}
}

// SwitchToModeReader switches the connection to MODE READER
func (c *BackendConn) SwitchToModeReader() error {

	if c.ModeReader {
		// Already in reader mode
		return nil
	}

	c.lastUsed = time.Now()
	// innd hands a MODE READER connection to a fresh nnrpd: nothing selected. Written without
	// c.mux like ModeReader below: the caller owns the connection while it switches (the pool
	// holds c.mux around the switch of an idle connection; a new one is not shared yet).
	c.selected = nil
	c.selectedAs = ""

	// Send MODE READER command
	id, err := c.sendCmd("MODE READER")
	if err != nil {
		return fmt.Errorf("failed to send MODE READER command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id)

	code, line, err := c.TextConn.ReadCodeLine(200)
	if code == 0 && err != nil {
		return fmt.Errorf("failed to read MODE READER response: %w", err)
	}

	if code < 200 || code > 201 {
		return fmt.Errorf("set MODE READER failed (code %d): %s", code, line)
	}

	c.ModeReader = true
	return nil
}

// SwitchToModeStream switches the connection to MODE STREAM
func (c *BackendConn) SwitchToModeStream() error {
	_, err := c.ModeStreamCode()
	return err
}

// ModeStreamCode is SwitchToModeStream with the peer's status as well: 0 when
// no status was read (the command could not be sent, or the reply could not be
// read: the connection is broken), else the status the peer answered, also when
// the error is ErrStreamingUnsupported. A caller that falls back to IHAVE needs
// that number: 500/501 (no streaming), 480 and 502 are refusals on a connection
// that still works, while a read or write error is not.
func (c *BackendConn) ModeStreamCode() (int, error) {

	if c.ModeStream {
		// Already in stream mode
		return 203, nil
	}
	if c.ModeReader {
		return 0, fmt.Errorf("cannot switch from MODE READER to MODE STREAM on same connection")
	}

	c.lastUsed = time.Now()
	// a mode switch ends what the reader session had selected; written without c.mux like
	// ModeStream below (the caller owns the connection, see SwitchToModeReader)
	c.selected = nil
	c.selectedAs = ""

	// Send MODE STREAM command
	id, err := c.sendCmd("MODE STREAM")
	if err != nil {
		return 0, fmt.Errorf("failed to send MODE STREAM command: %w", err)
	}

	c.TextConn.StartResponse(id)
	defer c.TextConn.EndResponse(id)

	code, line, err := c.TextConn.ReadCodeLine(203)
	if err != nil && code == 0 {
		return 0, fmt.Errorf("failed to read MODE STREAM response: %w", err)
	}

	if code == 500 || code == 501 {
		return code, fmt.Errorf("%w: %d %s", ErrStreamingUnsupported, code, strings.TrimSpace(line))
	}
	if code != 203 {
		return code, fmt.Errorf("MODE STREAM failed (code %d): %s", code, line)
	}

	c.ModeStream = true
	return code, nil
}
