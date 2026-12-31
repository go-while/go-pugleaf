package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/processor"

	mbox "github.com/go-while/go-lib-mbox2nntp"
)

// progressEvery is the number of messages between two progress lines of an input.
const progressEvery = 10000

// maxNearMissSamples is the most near-miss samples logged per input.
const maxNearMissSamples = 5

// errStopped is returned by readMbox when the stop channel was closed between articles.
var errStopped = errors.New("stopped by shutdown signal")

// errRejected marks a sink error for an article that can never be stored (the processor's
// bulk checks refused it, or it could not be built): counted as rejected, not as an error.
var errRejected = errors.New("rejected")

// counters are the per-input (and total) results.
type counters struct {
	File                                                                         string
	Group                                                                        string // forced target group of the input (-group, -group-from-name), "" otherwise
	Read, Stored, Present, Rejected, Filtered, Errors, ParserSkipped, NearMisses int
	Skipped                                                                      map[skipReason]int
	StoppedEarly, Unread, MarkedDone                                             bool
	admissionStopped                                                             bool
	CommitFailed                                                                 bool // the commit wait of the input failed
	// news spool inputs (-spool, disc images; plan mbox-import-discs), 0 for an mbox input:
	Files        int // regular files walked
	NotArticle   int // files that are no article, A-news batch or mbox (binaries, tar, README, ...)
	XrefPointers int // NetNews/CD "<n>.XRF" crosspost pointer files (not read)
	ANewsBatches int // A-news batch files (several articles each)
	// FileErrors are the files and directories of the spool that could not be opened or
	// read (a scratched disc image). They are no article errors: the input is still marked
	// done and the exit code is unchanged, because a re-walk of a read-only image would
	// only read the same bad blocks again (and -follow would do it on every scan).
	FileErrors int
	// AllForeign counts the files of the input (the input itself, or mbox files inside a
	// spool) whose importable articles were all skipped as foreign (markAllForeign): the name
	// most likely gives no group of theirs, so the input is an input error and not marked done.
	// AllForeignGroup is the group the name of the first such file gave. Neither is summed.
	AllForeign      int
	AllForeignGroup string
	// routed counts the articles that passed the skip rules and the header rewrite and were
	// handed to targetGroup (handleLines); own counts the articles skipped before that
	// (binary, no-body, too-big, ...) whose Newsgroups header lists the input's file-name
	// group or a group below it (noteOwn), plus those whose header was never read
	// (noteUnknown). Both are the base of foreignOnly.
	routed, own int
}

// foreignMark is a snapshot of the counts foreignOnly compares (counters.mark).
type foreignMark struct{ routed, own, foreign int }

// mark returns the snapshot foreignOnly measures from.
func (c *counters) mark() foreignMark {
	return foreignMark{routed: c.routed, own: c.own, foreign: c.Skipped[skipForeign]}
}

// foreignOnly reports whether the articles since the snapshot show that the file's name gives
// no group of theirs: at least one was skipped as foreign, every article that reached
// targetGroup was (none stored, present, rejected, in error or skipped by targetGroup for
// another reason), and no article skipped before targetGroup (a yEnc binary, an empty body,
// one over -max-article-size, ...) lists the name's group either. A group file whose own
// articles are all binaries plus one stray foreign article is therefore no all-foreign file.
func foreignOnly(c *counters, since foreignMark) bool {
	n := c.Skipped[skipForeign] - since.foreign
	return n > 0 && n == c.routed-since.routed && c.own == since.own
}

// noteUnknown counts n articles whose header was never read (a UAT message the reader drops
// as too big, a message the mbox parser steps over) as own (counters.own): they may list the
// name's group and cannot be checked, so they keep the input from failing as all-foreign. A
// no-op unless foreign skips are on.
func (c *counters) noteUnknown(n int, opts *runOptions) {
	if foreignSkips(opts) {
		c.own += n
	}
}

// noteOwn counts an article skipped before targetGroup that lists the input's file-name group
// or a group below it (counters.own); a no-op unless foreign skips are on (foreignSkips).
func (c *counters) noteOwn(rawHead []string, opts *runOptions) {
	if listsOwnGroup(rawHead, opts) {
		c.own++
	}
}

// listsOwnGroup reports whether foreign skips are on and the article lists the input's
// file-name group or a group below it (noteOwn). It writes nothing.
func listsOwnGroup(rawHead []string, opts *runOptions) bool {
	return foreignSkips(opts) && groupOfSource(opts.sourceGroup, listedGroups(rawHead)) != ""
}

// markAllForeign records and logs a file whose importable articles were all skipped as
// foreign (foreignOnly). where names it in the log ("file=..." or "spool file=... mbox=..."),
// group is the group its name gave.
func markAllForeign(c *counters, where, group string, foreign int) {
	if c.AllForeign == 0 {
		c.AllForeignGroup = group
	}
	c.AllForeign++
	log.Printf("[MBOX-IMPORT] WARNING %s: all %d importable articles skipped as foreign: none lists %q or a group below it; "+
		"the input is an input error and not marked done: if the name does not give their group, import it again with "+
		"-foreign file (-reimport only for a copy an earlier version marked done)", where, foreign, group)
}

// allForeignReason is the tracking database's reason for an input with AllForeign files.
func (c *counters) allForeignReason() string {
	if c.AllForeign == 1 {
		return fmt.Sprintf("all articles foreign: the file name gives group %q; check it or use -foreign file", c.AllForeignGroup)
	}
	return fmt.Sprintf("%d files with all articles foreign (the first name gives group %q); check the names or use -foreign file",
		c.AllForeign, c.AllForeignGroup)
}

// spoolDetail is the spool part of the per-input log line ("" for an mbox input).
func (c *counters) spoolDetail() string {
	if c.Files == 0 {
		return ""
	}
	return fmt.Sprintf(" files=%d not-article=%d xref-pointers=%d anews-batches=%d file-errors=%d",
		c.Files, c.NotArticle, c.XrefPointers, c.ANewsBatches, c.FileErrors)
}

func newCounters(file string) *counters {
	return &counters{File: file, Skipped: make(map[skipReason]int)}
}

// skippedTotal is the sum of the skip counts.
func (c *counters) skippedTotal() int {
	n := 0
	for _, v := range c.Skipped {
		n += v
	}
	return n
}

// skippedDetail lists the non-zero skip counts as "name=count,..." in reason order, or "-".
func (c *counters) skippedDetail() string {
	var parts []string
	for r := skipNoMessageID; r <= skipLast; r++ {
		if n := c.Skipped[r]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", r, n))
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ",")
}

// add adds the counts of o to c (the flags are not summed).
func (c *counters) add(o *counters) {
	c.Read += o.Read
	c.Stored += o.Stored
	c.Present += o.Present
	c.Rejected += o.Rejected
	c.Filtered += o.Filtered
	c.Errors += o.Errors
	c.ParserSkipped += o.ParserSkipped
	c.NearMisses += o.NearMisses
	c.Files += o.Files
	c.NotArticle += o.NotArticle
	c.XrefPointers += o.XrefPointers
	c.ANewsBatches += o.ANewsBatches
	c.FileErrors += o.FileErrors
	c.routed += o.routed
	c.own += o.own
	for r, n := range o.Skipped {
		c.Skipped[r] += n
	}
}

// runSummary is the result of one run (all inputs; with -follow the scans added up).
type runSummary struct {
	Inputs, InputErrors, MarkedDone int
	CommitErrors                    int // inputs whose commit wait failed
	AlreadyImported                 int // inputs the tracking DB knows as done (same file)
	Unsupported                     int // planned inputs the importer cannot read at all
	Pending                         int // planned inputs worth another look on the next scan
	HashStopped                     int // -verify-md5: inputs whose hashing the signal ended
	HeldByRun                       int // inputs another live run of the tracking DB holds
	SkippedUAT                      int // -skip-uat: UAT archives left out, never opened or recorded
	Scans                           int // scans of this run (1 without -follow)
	Stopped                         bool
	Total                           *counters
	PerInput                        []*counters
}

// addScan adds the result of one scan to r: with -follow a process imports one scan after
// the other, and the run row of the tracking DB holds the totals of all of them.
func (r *runSummary) addScan(o *runSummary) {
	if o == nil {
		return
	}
	r.Scans++
	r.Inputs += o.Inputs
	r.InputErrors += o.InputErrors
	r.MarkedDone += o.MarkedDone
	r.CommitErrors += o.CommitErrors
	r.AlreadyImported += o.AlreadyImported
	r.Unsupported += o.Unsupported
	r.Pending += o.Pending
	r.HashStopped += o.HashStopped
	r.HeldByRun += o.HeldByRun
	r.SkippedUAT += o.SkippedUAT
	r.Stopped = r.Stopped || o.Stopped
	r.PerInput = append(r.PerInput, o.PerInput...)
	if o.Total != nil {
		r.Total.add(o.Total)
	}
}

// exitCode is the exit code of a run that got past the database and processor setup:
// 130 when stopped, 1 on an input error, an article error or a failed commit wait, else 0.
func (r *runSummary) exitCode() int {
	switch {
	case r.Stopped:
		return 130
	case r.InputErrors > 0, r.CommitErrors > 0:
		return 1
	case r.Total != nil && r.Total.Errors > 0:
		return 1
	}
	return 0
}

// lastRun is the summary of the last runWith that imported (tests read it after runWith returned).
var lastRun *runSummary

// articleSink receives every importable article of a run. beginInput opens the state of one
// input; with -parallel several inputs are open at once, so a sink must allow concurrent
// beginInput calls and concurrent use of the inputSinks it returned.
type articleSink interface {
	// beginInput is called before the first article of an input and returns the sink the
	// articles of that input are handed to.
	beginInput() inputSink
}

// inputSink is the sink of one input: the dry run counts, the real run checks the article,
// creates the group, looks the id up and calls ProcessArticle (commit barrier per input).
// A Handle error wrapping errRejected counts as rejected, any other error as an error.
type inputSink interface {
	Handle(msgid string, art func() (*models.Article, error), group string) (stored, present bool, err error)
	// endInput waits until the articles handed over for the input are committed.
	endInput(timeout time.Duration) error
}

// runOptions are the parsed flags of one run.
type runOptions struct {
	dataDir, hostname, group, sevenZip string
	discReader                         string // -disc-reader: auto, mount or 7z (discReaderAuto when empty)
	zstd, xz, tmpDir                   string // UAT archives: programs and the unpack directory ("" = system temp)
	useShortHashLen                    int
	parallel                           int    // inputs imported at the same time (<= 1: one after the other)
	workers                            int    // -workers: goroutines that parse the articles of one input (<= 1: the reader does it, pipeline.go)
	groupFromName                      bool   // -group-from-name: the target group of an input is its file name (inputOptions)
	sourceGroup                        string // group named by the input's file name, preferred when the article lists it (targetGroup)
	sourceDir                          string // spool directory of the article file ("SPOOL/alt/test"), preferred the same way
	foreignFile                        bool   // -foreign file: an article that does not list sourceGroup goes to its first group; false (skip): it is skipped as foreign (targetGroup)
	spool                              bool   // -spool: a positional directory or .zip input is a news spool (disc.go)
	skipUAT                            bool   // -skip-uat: UAT archives are left out of every scan (dropUATInputs)
	history, dryRun, keepBinary        bool
	markDone, strictMsgID              bool
	tracked                            bool          // the tracking DB is on: it, not the rename, holds the import state
	verifyMD5                          bool          // -verify-md5: hash an input before importing it (-from-iafetch)
	follow                             time.Duration // -follow: wait this long, then scan the source again; 0: one scan
	commitTimeout                      time.Duration // 0: no limit
	maxArticleSize                     int           // -max-article-size in bytes, header and body; 0: no limit
	keepXref                           bool          // copy/xref mode (the processor's CopyXrefMode): rewriteHeadXref keeps Xref
}

// readMbox reads one input and feeds the sink. It returns errStopped (with the counters
// so far) when stop was closed between two articles; the current article is finished first.
func readMbox(src *source, opts *runOptions, sink inputSink, stop <-chan struct{}) (*counters, error) {
	c := newCounters(src.Path)
	if src.Stream == nil {
		return c, nil // empty input
	}
	lastErr := ""
	for {
		select {
		case <-stop:
			return c, errStopped
		default:
		}
		if admissionStopped(c, sink) {
			return c, errStopped // the sink refused an article because of the stop
		}
		msg, err := src.Stream.ReadMessage()
		if err == io.EOF {
			return c, nil
		}
		if err != nil {
			if err.Error() == lastErr {
				log.Printf("[MBOX-IMPORT] file=%q parser stuck (same error twice): %v", src.Path, err)
				c.StoppedEarly = true
				return c, nil
			}
			lastErr = err.Error()
			c.ParserSkipped++
			unlock := lockCounters(sink)
			c.noteUnknown(1, opts)
			unlock()
			log.Printf("[MBOX-IMPORT] file=%q parser skipped a message: %v", src.Path, err)
			if errors.Is(err, mbox.ErrLineTooLong) {
				next, rerr := resyncMbox(src.eof, src.lines)
				if next == nil || rerr != nil {
					if rerr != nil {
						log.Printf("[MBOX-IMPORT] file=%q no next message after the long line: %v", src.Path, rerr)
						c.StoppedEarly = true
					}
					return c, nil
				}
				n, _ := src.Stream.NearMisses()
				c.NearMisses += n
				src.Stream, lastErr = next, ""
			}
			continue
		}
		lastErr = ""
		c.Read++
		// a body line over mbox.MaxLineLength: the next ReadMessage returns the error again,
		// and the message is counted as parser-skipped there
		if err := handleMessage(c, msg.Headers(), msg.BodyReader(), opts, sink); err != nil && !errors.Is(err, mbox.ErrLineTooLong) {
			countBodyError(c, sink, fmt.Sprintf("[MBOX-IMPORT] %v", err))
		}
		if c.Read%progressEvery == 0 {
			unlock := lockCounters(sink)
			log.Printf("[MBOX-IMPORT] progress file=%q read=%d stored=%d present=%d skipped=%d (%s) rejected=%d errors=%d",
				src.Path, c.Read, c.Stored, c.Present, c.skippedTotal(), c.skippedDetail(), c.Rejected, c.Errors)
			unlock()
		}
	}
}

// lineReader hands on r at most one line per Read: the mbox parser on top of it, which ends
// its stream for good at a line over mbox.MaxLineLength, holds no byte past that line, and
// resyncMbox goes on with the rest in r.
type lineReader struct {
	r       *bufio.Reader
	readErr error  // a short Peek consumed this error while bytes were still buffered
	pending []byte // handed on before r: the separator line resyncMbox stopped at
	lastNL  bool   // the last byte handed on was a newline
}

func (l *lineReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	buf := l.pending
	if len(buf) == 0 {
		// Peek waits for len(p) bytes (fewer at the end of the input or of r's buffer), so a line
		// that fits in p is never handed on in two pieces
		if l.readErr == nil {
			buf, l.readErr = l.r.Peek(min(len(p), l.r.Size()))
		} else {
			// Drain only the bytes preceding the error. Another read of
			// the input could return EOF and hide a one-time failure.
			buf, _ = l.r.Peek(l.r.Buffered())
		}
		if len(buf) == 0 {
			return 0, l.readErr
		}
	}
	if i := bytes.IndexByte(buf, '\n'); i >= 0 {
		buf = buf[:i+1]
	}
	n := copy(p, buf)
	if len(l.pending) > 0 {
		l.pending = l.pending[n:]
	} else {
		_, _ = l.r.Discard(n) // cannot fail: n bytes were peeked
	}
	l.lastNL = p[n-1] == '\n'
	return n, nil
}

// resyncMbox goes on after the parser reading top (through lr) refused a line over
// mbox.MaxLineLength: it reads past the rest of that line and every line after it up to the
// next message separator, and returns a new parser that starts at that separator. The
// message the long line was in is left out, as the parser leaves out a message whose
// header it cannot parse. A nil parser: the input ended first, or err.
func resyncMbox(top io.Reader, lr *lineReader) (*mbox.MboxStream, error) {
	buf := make([]byte, 4096)
	atStart := lr.lastNL // the parser took the long line up to its newline
	for {
		n, err := top.Read(buf) // one line, or a piece of a longer one (lineReader)
		if n > 0 {
			line := buf[:n]
			if atStart && line[n-1] == '\n' && spoolIsMboxStart(line) {
				lr.pending = append([]byte(nil), line...)
				return mbox.CreateMboxStream(top)
			}
			atStart = line[n-1] == '\n'
		}
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// handleMessage checks one message, hands it to the sink and counts the outcome.
// The body is always drained. An article over -max-article-size is skipped as "too-big";
// one written by mbox2nntp's exporters (X-Mbox2nntp-Format: mboxrd) is unquoted first.
// A body read error other than io.EOF is returned and the article is not handed to the
// sink; the caller counts it (countBodyError, or a file error inside a spool).
func handleMessage(c *counters, rawHead []string, bodyReader io.Reader, opts *runOptions, sink inputSink) error {
	maxBody := -1 // no limit
	if opts.maxArticleSize > 0 {
		maxBody = opts.maxArticleSize
		for _, l := range rawHead {
			maxBody -= len(l) + 1
		}
		maxBody = max(maxBody, 0)
	}
	body, isBinary, tooBig, err := readBody(bodyReader, opts.keepBinary, maxBody)
	if err != nil {
		msgid, _ := headerField(rawHead, "Message-ID")
		return fmt.Errorf("reading body of %q: %w", msgid, err)
	}
	if tooBig {
		msgid, _ := headerField(rawHead, "Message-ID")
		line := fmt.Sprintf("[MBOX-IMPORT] skipped msgid=%q: article over -max-article-size %d bytes", msgid, opts.maxArticleSize)
		if p, ok := sink.(*pipeline); ok {
			// counted by the submitter in its place in the file, like the parsed articles
			p.skip(c, skipTooBig, listsOwnGroup(rawHead, opts), line)
			return nil
		}
		c.Skipped[skipTooBig]++
		c.noteOwn(rawHead, opts)
		log.Print(line)
		return nil
	}
	if isMboxrdQuoted(rawHead) {
		for i, l := range rawHead {
			rawHead[i] = mboxrdUnquote(l)
		}
		for i, l := range body {
			body[i] = mboxrdUnquote(l)
		}
	}
	handleLines(c, rawHead, body, isBinary, opts, sink)
	return nil
}

// countBodyError counts an article whose body could not be read (handleMessage) as an
// article error and logs logLine. With a pipeline as sink the submitter counts it in the
// article's place in the file (pipeline.bodyError), so the counts equal those of -workers 1.
func countBodyError(c *counters, sink inputSink, logLine string) {
	if p, ok := sink.(*pipeline); ok {
		p.bodyError(c, logLine)
		return
	}
	c.Errors++
	log.Print(logLine)
}

// handleLines runs one article (header lines and body lines, no line endings) through the
// skip rules, the header rewrite, the target-group rule and the sink. isBinary says the body
// was yEnc and left out (readBody), so the article counts as "binary", not "no-body".
// When sink is a pipeline (-workers N), the same steps run on its workers and its submitter,
// in file order (pipeline.go).
func handleLines(c *counters, rawHead, body []string, isBinary bool, opts *runOptions, sink inputSink) {
	if p, ok := sink.(*pipeline); ok {
		p.submit(c, rawHead, body, isBinary, opts)
		return
	}
	r := parseArticle(rawHead, body, isBinary, opts)
	if !r.count(c) {
		return
	}
	build := func() (*models.Article, error) { return buildArticle(r.msgid, r.head, body) }
	stored, present, err := sink.Handle(r.msgid, build, r.group)
	countHandled(c, r.msgid, r.group, stored, present, err)
}

// articleParse is what the skip rules, the header rewrite and the target-group rule decided
// for one article (parseArticle).
type articleParse struct {
	skip   skipReason // skipNone: the article goes to the sink
	own    bool       // skipped before targetGroup, and it lists the name's group (noteOwn)
	routed bool       // it passed the skip rules and the rewrite and was handed to targetGroup
	msgid  string
	group  string   // the target group
	head   []string // the rewritten header block
}

// parseArticle runs the per-article part of handleLines that needs no shared state: the
// message-id, the binary and no-body rules, rewriteHead and targetGroup. It writes nothing
// but its result, so the pipeline's workers run it at the same time.
func parseArticle(rawHead, body []string, isBinary bool, opts *runOptions) articleParse {
	var r articleParse
	// a skip before targetGroup: the article still tells whether the name gives a group
	skip := func(reason skipReason) articleParse {
		r.skip = reason
		r.own = listsOwnGroup(rawHead, opts)
		return r
	}
	msgid, reason := messageIDFromHeaders(rawHead, opts.strictMsgID)
	if reason != skipNone {
		return skip(reason)
	}
	if isBinary {
		return skip(skipBinary)
	}
	if len(body) == 0 {
		return skip(skipNoBody)
	}
	head, reason := rewriteHeadXref(msgid, rawHead, opts.keepXref)
	if reason != skipNone {
		return skip(reason)
	}
	r.routed, r.msgid, r.head = true, msgid, head
	r.group, r.skip = targetGroup(head, opts)
	return r
}

// count adds the skip and routing counts of r to c and reports whether the article goes on
// to the sink.
func (r *articleParse) count(c *counters) bool {
	if r.routed {
		c.routed++
	}
	if r.skip == skipNone {
		return true
	}
	c.Skipped[r.skip]++
	if r.own {
		c.own++
	}
	return false
}

// countHandled counts what the sink did with an article.
func countHandled(c *counters, msgid, group string, stored, present bool, err error) {
	switch {
	case errors.Is(err, errStopped):
		c.admissionStopped = true
	case errors.Is(err, common.ErrCleanfeed):
		c.Rejected++
		c.Filtered++
	case errors.Is(err, errRejected):
		c.Rejected++
		log.Printf("[MBOX-IMPORT] rejected msgid=%s group=%s: %v", msgid, group, err)
	case err != nil:
		c.Errors++
		log.Printf("[MBOX-IMPORT] error msgid=%s group=%s: %v", msgid, group, err)
	case present:
		c.Present++
	case stored:
		c.Stored++
	default:
		c.Errors++
		log.Printf("[MBOX-IMPORT] error msgid=%s group=%s: neither stored nor present", msgid, group)
	}
}

// maxParallel is the upper bound of -parallel.
const maxParallel = 32

// importInputs imports the files of a run without a tracking DB (the paths are turned into
// plannedInputs of source cli).
func importInputs(files []string, opts *runOptions, sink articleSink, stop <-chan struct{}) *runSummary {
	return importPlanned(plannedFromPaths(files), opts, sink, stop, nil)
}

// importPlanned imports inputs until stop is closed: one after the other, or opts.parallel
// at a time, each worker taking the next input in the given order. Once stop is closed no
// further input is started. The summary lists the inputs in the given order, whatever order
// they finished in.
//
// With a tracking DB (track != nil) every input is claimed first: one that the DB knows as
// done (the same file) is counted as already imported and not read again, one another live
// run holds is left to that run, and an input the importer cannot read is only recorded.
// A nil track imports every input, as a run without the tracking DB does.
//
// With -skip-uat (opts.skipUAT) the UAT archives are left out before anything else: they are
// only counted (SkippedUAT), never stat'ed, claimed, recorded or opened.
func importPlanned(inputs []plannedInput, opts *runOptions, sink articleSink, stop <-chan struct{}, track *tracker) *runSummary {
	skippedUAT := 0
	if opts.skipUAT {
		inputs, skippedUAT = dropUATInputs(inputs)
	}
	inputs = dedupePlanned(inputs)
	res := &runSummary{Total: newCounters(""), SkippedUAT: skippedUAT}
	type outcome struct {
		c                                                *counters
		started, inputErr, stopped                       bool
		alreadyImported, heldByRun, unsupported, pending bool
		hashStopped                                      bool // -verify-md5: the signal ended the hashing
	}
	outcomes := make([]outcome, len(inputs))

	workers := opts.parallel
	if workers < 1 {
		workers = 1
	}
	if workers > len(inputs) {
		workers = len(inputs)
	}
	next := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				select {
				case <-stop:
					continue // drained, never started
				default:
				}
				o := &outcomes[i]
				in := statPlanned(inputs[i]) // the file is looked at on disk only now
				if !in.Supported {
					if err := track.recordPlanned(in); err != nil {
						track.trackErr(fmt.Sprintf("input %q", in.Path), err)
					}
					if plannedPending(in) {
						o.pending = true
					} else {
						o.unsupported = true
					}
					continue
				}
				id, state, prev, err := track.claimInputRow(in)
				if err != nil {
					// not knowing the state is no reason to skip the input
					track.trackErr(fmt.Sprintf("claim input %q", in.Path), err)
				}
				switch state {
				case claimDone:
					o.alreadyImported = true
					continue
				case claimHeld:
					o.heldByRun = true
					continue
				}
				// the claim came first on purpose: only an input this run is really going
				// to read is hashed, so a done input is never hashed again (-verify-md5)
				if opts.verifyMD5 {
					switch verifyClaimedMD5(track, id, in, prev, stop) {
					case md5Released:
						o.pending = true
						continue
					case md5Stopped:
						o.hashStopped = true
						continue
					}
				}
				o.started = true
				switch spool := spoolInput(in.Path, opts); {
				case uatSuffix(in.Path) != "":
					o.c, o.inputErr, o.stopped = importUAT(in.Path, opts, sink, stop)
				case spool != spoolNone:
					// a disc image, or a directory or zip file of -spool (disc.go)
					o.c, o.inputErr, o.stopped = importSpool(in.Path, spool, opts, sink, stop)
				default:
					o.c, o.inputErr, o.stopped = importInput(in.Path, opts, sink, stop)
				}
				track.finishInput(id, o.c, o.inputErr, o.stopped)
			}
		}()
	}
feed:
	for i := range inputs {
		select {
		case <-stop:
			break feed
		default:
		}
		select {
		case <-stop:
			break feed
		case next <- i:
		}
	}
	close(next)
	wg.Wait()

	notStarted := 0
	for _, o := range outcomes {
		switch {
		case o.unsupported:
			res.Unsupported++
			continue
		case o.pending:
			res.Pending++
			continue
		case o.hashStopped:
			// the shutdown signal ended the hashing before the input was read: no input
			// was in progress, so this alone does not make the run a stopped one
			res.HashStopped++
			continue
		case o.alreadyImported:
			res.AlreadyImported++
			continue
		case o.heldByRun:
			res.HeldByRun++
			continue
		case !o.started:
			notStarted++
			continue
		}
		res.Inputs++
		if o.inputErr {
			res.InputErrors++
		}
		if o.c != nil {
			res.PerInput = append(res.PerInput, o.c)
			res.Total.add(o.c)
			if o.c.MarkedDone {
				res.MarkedDone++
			}
			if o.c.CommitFailed {
				res.CommitErrors++
			}
		}
		if o.stopped {
			res.Stopped = true
		}
	}
	if notStarted > 0 {
		res.Stopped = true
		log.Printf("[MBOX-IMPORT] stopped by shutdown signal: %d inputs not started", notStarted)
	}
	if res.AlreadyImported > 0 || res.Unsupported > 0 || res.Pending > 0 || res.HeldByRun > 0 || res.SkippedUAT > 0 {
		log.Printf("[MBOX-IMPORT] tracking: not imported: already-imported=%d pending=%d unsupported=%d held-by-another-run=%d%s",
			res.AlreadyImported, res.Pending, res.Unsupported, res.HeldByRun, skipUATField(opts.skipUAT, res.SkippedUAT))
	}
	return res
}

// scanFunc returns the inputs of one scan of the source: iafetch's DB with -from-iafetch
// (iafetchInputs). It is nil for a run whose inputs are the positional arguments, which are
// read once and never scanned again.
type scanFunc func() ([]plannedInput, error)

// followWait waits for the next scan of -follow: it returns true when d has passed and false
// when the stop channel was closed first (the run then ends without an error). Tests replace
// it with a channel they control, so no test has to wait for a clock.
var followWait = func(d time.Duration, stop <-chan struct{}) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-stop:
		return false
	}
}

// importScans imports the inputs of one scan after the other: the inputs of first, and with
// -follow (opts.follow > 0 and a scan function) the inputs of a new scan after every wait,
// until the stop channel is closed. The returned summary is the total of every scan, because
// one process is one run of the tracking DB.
//
// A failed later scan is not fatal: iafetch keeps writing its DB while the importer runs, so
// the error is logged and the next wait scans again, without a round of its own (the first
// scan is checked by the caller, before the run starts). Exit code 130 is for a stop inside
// an input only: a stop while waiting, between two scans, or while an input was being hashed
// for -verify-md5 ends the run without an error.
func importScans(first []plannedInput, scan scanFunc, opts *runOptions, sink articleSink, stop <-chan struct{}, track *tracker) *runSummary {
	total := &runSummary{Total: newCounters("")}
	planned := first
	for round := 1; ; round++ {
		if scan != nil {
			logPlannedCounts(round, planned, opts.skipUAT)
		}
		res := importPlanned(planned, opts, sink, stop, track)
		if scan != nil {
			logScanTotals(round, res)
		}
		total.addScan(res)
		if scan == nil || opts.follow <= 0 || total.Stopped {
			return total
		}
		next, ok := followScan(scan, opts.follow, stop, total.Scans)
		if !ok {
			return total
		}
		planned = next
	}
}

// followScan waits follow and scans again, until a scan succeeds; it reports false when the
// run is to end instead (the stop channel closed while it waited, while it scanned, or
// between the two). A failed scan is logged and tried again after the next wait.
func followScan(scan scanFunc, follow time.Duration, stop <-chan struct{}, scans int) ([]plannedInput, bool) {
	for {
		if !followWait(follow, stop) {
			log.Printf("[MBOX-IMPORT] -follow: shutdown signal while waiting %v for the next scan: %d scan(s) done",
				follow, scans)
			return nil, false
		}
		next, err := scan()
		if err != nil {
			log.Printf("[MBOX-IMPORT] -follow: scan failed after %d scan(s), trying again in %v: %v",
				scans, follow, err)
			continue
		}
		// the signal may have arrived while the scan was running: no further input is
		// started, and nothing was in progress, so the run ends without an error
		select {
		case <-stop:
			log.Printf("[MBOX-IMPORT] -follow: shutdown signal before the next scan was imported: %d scan(s) done", scans)
			return nil, false
		default:
		}
		return next, true
	}
}

// logPlannedCounts logs what a scan found before anything is imported: the inputs the
// importer can read, the ones it will look at again on the next scan (pending: the file is
// missing, has another size or failed -verify-md5) and the ones it cannot read at all, with
// the count per reason in reason order. With skipUAT (-skip-uat) the UAT archives are counted
// as skip-uat instead (importPlanned leaves them out, dropUATInputs).
func logPlannedCounts(round int, planned []plannedInput, skipUAT bool) {
	supported, pending, unsupported, skippedUAT := 0, 0, 0, 0
	pendingBy, unsupportedBy := map[string]int{}, map[string]int{}
	for _, in := range planned {
		switch {
		case skipUAT && uatSuffix(in.Path) != "":
			skippedUAT++
		case in.Supported:
			supported++
		case plannedPending(in):
			pending++
			pendingBy[in.Reason]++
		default:
			unsupported++
			unsupportedBy[in.Reason]++
		}
	}
	log.Printf("[MBOX-IMPORT] scan %d: %d planned input(s): supported=%d pending=%d unsupported=%d%s",
		round, len(planned), supported, pending, unsupported, skipUATField(skipUAT, skippedUAT))
	if pending > 0 {
		log.Printf("[MBOX-IMPORT] scan %d: pending %s", round, countsByReason(pendingBy))
	}
	if unsupported > 0 {
		log.Printf("[MBOX-IMPORT] scan %d: unsupported %s", round, countsByReason(unsupportedBy))
	}
}

// skipUATField is the " skip-uat=N" field of the summary lines with -skip-uat, and "" without
// the flag (the lines stay as they were).
func skipUATField(skipUAT bool, n int) string {
	if !skipUAT {
		return ""
	}
	return fmt.Sprintf(" skip-uat=%d", n)
}

// countsByReason formats a reason histogram as "reason=count ..." in reason order.
func countsByReason(by map[string]int) string {
	reasons := make([]string, 0, len(by))
	for r := range by {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	parts := make([]string, 0, len(reasons))
	for _, r := range reasons {
		name := r
		if name == "" {
			name = "(no reason)"
		}
		parts = append(parts, fmt.Sprintf("%s=%d", name, by[r]))
	}
	return strings.Join(parts, " ")
}

// logScanTotals logs the result of one scan: what it imported and what it left alone.
func logScanTotals(round int, r *runSummary) {
	t := r.Total
	if t == nil {
		t = newCounters("")
	}
	log.Printf("[MBOX-IMPORT] scan %d done: imported=%d already-imported=%d pending=%d unsupported=%d held-by-another-run=%d md5-stopped=%d input-errors=%d read=%d stored=%d present=%d errors=%d",
		round, r.Inputs, r.AlreadyImported, r.Pending, r.Unsupported, r.HeldByRun, r.HashStopped,
		r.InputErrors, t.Read, t.Stored, t.Present, t.Errors)
}

// Reasons of -verify-md5 (plannedInput.Reason). Both are pending reasons: the recorded md5
// belongs to the file iafetch downloaded, so a file that does not match it (or cannot be
// read) is worth another look on the next scan instead of being written off.
const (
	reasonMD5Mismatch = "md5-mismatch" // the file's md5 is not the one the source recorded
	reasonMD5Error    = "md5-error"    // the file could not be read for hashing
)

// md5ChunkSize is how much of a file is hashed between two checks of the stop channel.
const md5ChunkSize = 1 << 20

// plannedPending reports whether an input the importer is not going to read now is worth
// another look on the next scan: iafetch's own "the file on disk is not ready yet" reasons
// (iafetchPending) and the two -verify-md5 reasons. The format reasons (iso, txt, ...) are
// final: there is no reader for such a name.
func plannedPending(in plannedInput) bool {
	if in.Supported {
		return false
	}
	return iafetchPending(in.Reason) || in.Reason == reasonMD5Mismatch || in.Reason == reasonMD5Error
}

// md5Result is what -verify-md5 decided about an input this run has claimed.
type md5Result int

const (
	md5Pass     md5Result = iota // the sum matches (or there is none to check): import it
	md5Released                  // put back to pending: another sum, or the file could not be read
	md5Stopped                   // the shutdown signal ended the hashing: the row says stopped
)

// verifyFileMD5 is the hash function of -verify-md5; tests replace it to count the files
// that are really hashed and to stop a run inside the hashing.
var verifyFileMD5 = fileMD5

// verifyClaimedMD5 checks the md5 of an input this run has claimed (claimTake), before the
// input is read. The claim comes first so that only a file that is really going to be
// imported is hashed; a file the tracking DB knows as done is never hashed again.
//
// A mismatch is no input error: the row goes back to pending with the reason
// reasonMD5Mismatch and the sum that was read (md5_seen), so a file iafetch is replacing
// right now is imported on a later scan — and an unchanged file that still does not match
// is not hashed again (md5KnownMismatch). A file that cannot be read becomes
// pending/reasonMD5Error. The shutdown signal during the hashing leaves the row "stopped"
// (nothing of the input was read), which is not a stopped import: no input was in progress.
func verifyClaimedMD5(track *tracker, id int64, in plannedInput, prev claimPrev, stop <-chan struct{}) md5Result {
	if in.MD5 == "" {
		log.Printf("[MBOX-IMPORT] file=%q -verify-md5: the source recorded no md5: not checked", in.Path)
		return md5Pass
	}
	if md5KnownMismatch(in, prev) {
		log.Printf("[MBOX-IMPORT] file=%q -verify-md5: unchanged since its md5 %s did not match the recorded %s: not hashed again, still pending",
			in.Path, prev.md5Seen, in.MD5)
		track.releaseInput(id, reasonMD5Mismatch, prev.md5Seen)
		return md5Released
	}
	sum, err := verifyFileMD5(in.Path, stop)
	switch {
	case errors.Is(err, errStopped):
		log.Printf("[MBOX-IMPORT] file=%q -verify-md5: hashing ended by the shutdown signal: not imported", in.Path)
		track.finishInput(id, nil, false, true)
		return md5Stopped
	case err != nil:
		log.Printf("[MBOX-IMPORT] file=%q -verify-md5: %v: not imported, pending for the next scan", in.Path, err)
		track.releaseInput(id, reasonMD5Error, "")
		return md5Released
	case !strings.EqualFold(sum, in.MD5):
		log.Printf("[MBOX-IMPORT] file=%q md5 %s does not match the recorded %s: not imported, pending for the next scan",
			in.Path, sum, in.MD5)
		track.releaseInput(id, reasonMD5Mismatch, sum)
		return md5Released
	}
	return md5Pass
}

// md5KnownMismatch reports whether this file was hashed before and did not match: its row
// was left pending/md5-mismatch, the file still has the same size and mtime, the source
// still records the same md5, and the sum that was read then is still another one. Such a
// file is not read again (it would give the same sum). A re-download by iafetch changes the
// recorded md5, a repaired or replaced file its size or mtime, and either makes it hash
// again.
func md5KnownMismatch(in plannedInput, prev claimPrev) bool {
	return prev.status == trackPending && prev.reason == reasonMD5Mismatch &&
		prev.size == in.Size && prev.mtime == in.Mtime &&
		prev.md5 != "" && strings.EqualFold(prev.md5, in.MD5) &&
		prev.md5Seen != "" && !strings.EqualFold(prev.md5Seen, in.MD5)
}

// fileMD5 is the hex md5 of the file at path. It reads the file in md5ChunkSize blocks and
// checks stop between two of them, so hashing a multi-gigabyte input does not hold up the
// shutdown; it returns errStopped when stop was closed.
func fileMD5(path string, stop <-chan struct{}) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	// #nosec G401 -- md5 is the checksum archive.org publishes and iafetch records, not a security hash
	h := md5.New()
	buf := make([]byte, md5ChunkSize)
	for {
		select {
		case <-stop:
			return "", errStopped
		default:
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			if _, werr := h.Write(buf[:n]); werr != nil {
				return "", werr
			}
		}
		if errors.Is(rerr, io.EOF) {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if rerr != nil {
			return "", rerr
		}
	}
}

// inputOptions returns the options of one input: opts itself, or with -group-from-name a copy
// whose group is derived from the file name (an input whose name gives no valid group is an
// input error and is not opened).
func inputOptions(path string, opts *runOptions) (*runOptions, error) {
	if !opts.groupFromName {
		if opts.group != "" {
			return opts, nil
		}
		// archive.org's collections hold one group per file (alt.amiga.mbox.zip): its group
		// is preferred for the articles that list it (targetGroup). A name without a group
		// (a whole-hierarchy dump, a spool) leaves the first group of Newsgroups.
		g, err := groupFromFileName(path)
		if err != nil || g == opts.sourceGroup {
			return opts, nil
		}
		in := *opts
		in.sourceGroup = g
		return &in, nil
	}
	group, err := groupFromFileName(path)
	if err != nil {
		return nil, err
	}
	in := *opts
	in.group = group
	log.Printf("[MBOX-IMPORT] file=%q group=%q (from the file name)", path, group)
	return &in, nil
}

// importInput opens, reads and closes one input, waits for its commits and marks it done.
// c is nil when the input could not be opened; inputErr reports an open, read or close error
// (or a failed rename); stopped reports that the stop channel ended the read.
func importInput(path string, opts *runOptions, sink articleSink, stop <-chan struct{}) (c *counters, inputErr, stopped bool) {
	opts, err := inputOptions(path, opts)
	if err != nil {
		log.Printf("[MBOX-IMPORT] input error: %v", err)
		return nil, true, false
	}
	src, err := openSource(path, opts.sevenZip)
	if err != nil {
		log.Printf("[MBOX-IMPORT] input error: %v", err)
		return nil, true, false
	}
	log.Printf("[MBOX-IMPORT] importing file=%q", path)
	in := sink.beginInput()
	feed := startPipeline(in, opts.workers, stop)
	c, readErr := readMbox(src, opts, feed, stop)
	drainPipeline(feed, c) // before any count is read
	c.Group = opts.group
	stopped = errors.Is(readErr, errStopped) || c.admissionStopped
	c.Unread = src.Unread() // before Close: Close kills a 7z that was not read to its end
	closeErr := src.Close()
	if closeErr != nil {
		// Ctrl-C at a terminal also kills the 7z process (same process group): a stop
		select {
		case <-stop:
			stopped = true
			log.Printf("[MBOX-IMPORT] file=%q: input ended by the shutdown signal: %v", path, closeErr)
		default:
			log.Printf("[MBOX-IMPORT] input error: file=%q: %v", path, closeErr)
			inputErr = true
		}
	}
	var samples []nearMiss
	if src.Stream != nil {
		n, s := src.Stream.NearMisses()
		c.NearMisses += n // readMbox counted those of the parsers before a long line
		for _, nm := range s {
			if len(samples) == maxNearMissSamples {
				break
			}
			samples = append(samples, nearMiss{line: nm.Line, text: nm.Text})
		}
	}
	waitErr := in.endInput(opts.commitTimeout)
	if waitErr != nil {
		log.Printf("[MBOX-IMPORT] file=%q commit wait: %v", path, waitErr)
		c.CommitFailed = true
	}
	if !stopped && foreignOnly(c, foreignMark{}) {
		markAllForeign(c, fmt.Sprintf("file=%q", path), opts.sourceGroup, c.Skipped[skipForeign])
		inputErr = true
	}

	switch {
	case opts.dryRun || !opts.markDone:
	case stopped || c.StoppedEarly || c.Unread || closeErr != nil || c.Errors > 0 || waitErr != nil || c.AllForeign > 0:
		log.Printf("[MBOX-IMPORT] file=%q not marked done (stopped=%t stopped-early=%t unread=%t close-error=%t errors=%d commit-wait-error=%t all-foreign=%t)",
			path, stopped, c.StoppedEarly, c.Unread, closeErr != nil, c.Errors, waitErr != nil, c.AllForeign > 0)
	case strings.HasSuffix(path, ".done"):
		log.Printf("[MBOX-IMPORT] file=%q already named .done: not renamed", path)
	default:
		marked, renameErr := markDoneInput(path, opts.tracked)
		c.MarkedDone = marked
		if renameErr {
			inputErr = true
		}
	}

	log.Printf("[MBOX-IMPORT] file=%q read=%d stored=%d present=%d skipped=%d (%s) rejected=%d errors=%d parser-skipped=%d near-misses=%d stopped-early=%t unread=%t marked-done=%t%s",
		path, c.Read, c.Stored, c.Present, c.skippedTotal(), c.skippedDetail(), c.Rejected, c.Errors,
		c.ParserSkipped, c.NearMisses, c.StoppedEarly, c.Unread, c.MarkedDone, c.spoolDetail())
	for _, nm := range samples {
		log.Printf("[MBOX-IMPORT]   near-miss file=%q line=%d %q", path, nm.line, nm.text)
	}
	return c, inputErr, stopped
}

// markDoneInput renames a fully imported input to INPUT.done. It reports whether the rename
// happened and whether the failure is an input error. An existing INPUT.done is never one.
// With the tracking DB on (tracked), a rename the file system refuses is not one either: the
// DB holds the import state, so a read-only input tree (the archive.org mirror) is fine.
func markDoneInput(path string, tracked bool) (marked, inputErr bool) {
	err := markDone(path)
	if err == nil {
		return true, false
	}
	log.Printf("[MBOX-IMPORT] file=%q not marked done: %v", path, err)
	switch {
	case errors.Is(err, os.ErrExist):
	case tracked && errors.Is(err, fs.ErrPermission):
		log.Printf("[MBOX-IMPORT] file=%q rename not permitted: the tracking database holds the import state", path)
	default:
		return false, true
	}
	return false, false
}

// nearMiss is one logged near-miss sample.
type nearMiss struct {
	line int
	text string
}

// logTotals logs the totals line of a run.
func logTotals(r *runSummary) {
	t := r.Total
	if t == nil {
		t = newCounters("")
	}
	if t.Filtered != 0 {
		log.Printf("[MBOX-IMPORT] Cleanfeed filtered %d article(s)", t.Filtered)
	}
	log.Printf("[MBOX-IMPORT] done inputs=%d marked-done=%d input-errors=%d read=%d stored=%d present=%d skipped=%d (%s) rejected=%d errors=%d commit-errors=%d",
		r.Inputs, r.MarkedDone, r.InputErrors, t.Read, t.Stored, t.Present, t.skippedTotal(), t.skippedDetail(), t.Rejected, t.Errors, r.CommitErrors)
}

// logDryRunGroups logs the article count per target group, largest first.
func logDryRunGroups(groups map[string]int) {
	names := make([]string, 0, len(groups))
	for g := range groups {
		names = append(names, g)
	}
	sort.Slice(names, func(i, j int) bool {
		if groups[names[i]] != groups[names[j]] {
			return groups[names[i]] > groups[names[j]]
		}
		return names[i] < names[j]
	})
	log.Printf("[MBOX-IMPORT] dry-run: %d target groups", len(names))
	for _, g := range names {
		log.Printf("[MBOX-IMPORT] dry-run group=%q articles=%d", g, groups[g])
	}
}

// countingSink is the dry run's sink: it builds every article and runs the processor's
// article-only bulk checks on it like the real run (CheckBulkArticle, on a processor without
// a database: the default crosspost limit instead of the database setting); a build error or
// a refusal is a rejection, the rest is counted for its target group as stored (an article
// already in the group is not looked up). One countingSink serves every input of the run
// (the counts are per run), so the map is locked.
type countingSink struct {
	mu     sync.Mutex
	groups map[string]int
	proc   *processor.Processor // no database, no history: only CheckBulkArticle is used
}

func newCountingSink() *countingSink {
	return &countingSink{groups: make(map[string]int), proc: &processor.Processor{}}
}

func (s *countingSink) Handle(msgid string, art func() (*models.Article, error), group string) (bool, bool, error) {
	article, err := art()
	if err != nil {
		return false, false, fmt.Errorf("%w: %v", errRejected, err)
	}
	return s.handleChecked(msgid, article, s.checkArticle(article), group)
}

// checkArticle runs the article-only bulk checks (checkedSink); several workers call it at once.
func (s *countingSink) checkArticle(article *models.Article) error {
	return s.proc.CheckBulkArticle(article)
}

// handleChecked is Handle after the build, with checkErr the result of checkArticle.
func (s *countingSink) handleChecked(_ string, _ *models.Article, checkErr error, group string) (bool, bool, error) {
	if checkErr != nil {
		return false, false, fmt.Errorf("%w: %v", errRejected, checkErr)
	}
	s.mu.Lock()
	s.groups[group]++
	s.mu.Unlock()
	return true, false, nil
}

func (s *countingSink) beginInput() inputSink { return s }

func (s *countingSink) endInput(time.Duration) error { return nil }

// processorSink is the real run's sink: it creates each group once per run and hands out
// one processorInput per input, which tracks its articles for the commit barrier, skips
// articles already in the group and passes the rest to ProcessArticle in bulk mode (an article
// the bulk checks refuse gets neither a group nor a lookup, see processorInput.Handle). Inputs
// may run at the same time (-parallel): ProcessArticle and the batch writer are built for
// concurrent callers, the per-run group set is locked here.
type processorSink struct {
	db      *database.Database
	proc    *processor.Processor
	stop    <-chan struct{}
	mu      sync.Mutex      // ensured
	ensured map[string]bool // groups created or found this run
}

func newProcessorSink(db *database.Database, proc *processor.Processor, stop <-chan struct{}) *processorSink {
	proc.History.EnableArticleAdmission()
	return &processorSink{db: db, proc: proc, stop: stop, ensured: make(map[string]bool)}
}

func (s *processorSink) beginInput() inputSink {
	return &processorInput{sink: s, barrier: s.db.Batch.NewInputBarrier()}
}

// ensure creates group once per run; concurrent inputs that meet the same new group wait
// for the first creation instead of racing EnsureNewsgroup.
func (s *processorSink) ensure(group string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ensured[group] {
		return nil
	}
	if err := processor.EnsureNewsgroup(s.db, group, ""); err != nil {
		return err
	}
	s.ensured[group] = true
	return nil
}

// processorInput is the processorSink state of one input: the commit barrier of its articles.
type processorInput struct {
	sink    *processorSink
	barrier *database.InputBarrier // the articles of this input handed to the batch writer
}

// Handle builds the article and runs the processor's article-only bulk checks first: an
// article they refuse (a control message, a broken header block, a bad date, ...) counts as
// rejected and never creates its group or the group's database (plan importer-empty-groups).
// Only then the group is created, an article already in it counts as present, and the rest
// goes to ProcessArticle. A group can still stay empty when ProcessArticle fails after that
// for another reason (no group database could be opened) or when a broken article passes
// every check.
func (p *processorInput) Handle(msgid string, art func() (*models.Article, error), group string) (bool, bool, error) {
	article, err := art()
	if err != nil {
		return false, false, fmt.Errorf("%w: %v", errRejected, err)
	}
	return p.handleChecked(msgid, article, p.checkArticle(article), group)
}

// checkArticle runs the article-only bulk checks (checkedSink) and then Cleanfeed, when it is on
// for the importer; several workers call it at once.
func (p *processorInput) checkArticle(article *models.Article) error {
	if err := p.sink.proc.CheckBulkArticle(article); err != nil {
		return err
	}
	return p.sink.db.CheckCleanfeed(config.CleanfeedImporter, article, nil)
}

// handleChecked is Handle after the build, with checkErr the result of checkArticle: it
// touches the shared state (the reject memory, the group, the commit barrier, the lookup, the
// history reservation and ProcessImportedArticle), so only one goroutine of an input calls it.
func (p *processorInput) handleChecked(msgid string, article *models.Article, checkErr error, group string) (bool, bool, error) {
	return p.handle(msgid, article, checkErr, group, nil)
}

// ensureGroup creates group once per run (presenceSink): the pipeline calls it on its
// submitter, in file order, before it looks up the first articles of the group. That can be
// up to the pipeline's look-ahead before the first of them is handed over, so after a
// shutdown signal a group created this way may stay without articles (pipeline.go).
//
// It also opens the group database here, on the submitter, as handleChecked's lookup did
// before the lookups ran ahead: with -convert-pagesize the open converts the file, one at a
// time per process, and a group opened while another one converts is not converted in this
// run (convertGroupDBOnOpen). Opened by the lookup goroutines, several new groups would meet
// that way. A failed open is not an error here: lookupPresent waits for the database or
// reports the error, and the article then takes handleChecked's own lookup.
func (p *processorInput) ensureGroup(group string) error {
	s := p.sink
	if err := s.ensure(group); err != nil {
		return err
	}
	groupDB, err := s.db.GetGroupDB(group)
	if groupDB != nil {
		groupDB.Return()
	}
	if err != nil {
		log.Printf("[MBOX-IMPORT] group database '%s' not opened before its lookups: %v", group, err)
	}
	return nil
}

// lookupPresent returns the set of msgids that group stores (presenceSink), with one query
// per chunk (GroupDB.LookupMsgIdsInArticlesDB) and the same wait as handleChecked's lookup
// while the group database is temporarily unavailable. The pipeline's lookup goroutines call
// it at the same time, for groups ensureGroup created.
func (p *processorInput) lookupPresent(group string, msgids []string) (map[string]bool, error) {
	var present map[string]bool
	err := p.sink.groupDBLookup(group, func(groupDB *database.GroupDB) (err error) {
		present, err = groupDB.LookupMsgIdsInArticlesDB(msgids)
		return err
	})
	if err != nil {
		return nil, err
	}
	return present, nil
}

// handlePresent is handleChecked (checkErr nil) with the lookup done ahead (presenceSink):
// found says whether the group stores the article.
func (p *processorInput) handlePresent(msgid string, article *models.Article, group string, found bool) (bool, bool, error) {
	return p.handle(msgid, article, nil, group, &found)
}

// handle is handleChecked and handlePresent: known is the answer of a lookup done ahead, nil
// to look the message-id up here.
func (p *processorInput) handle(msgid string, article *models.Article, checkErr error, group string, known *bool) (bool, bool, error) {
	s := p.sink
	if errors.Is(checkErr, common.ErrCleanfeed) {
		return false, false, checkErr // not remembered: the admin may change the policy
	}
	if checkErr != nil {
		// ProcessArticle refuses it the same way and remembers the id as rejected, so a
		// peer offering it later gets "not wanted": keep that without calling it
		s.proc.RememberReject(article.MessageID)
		return false, false, fmt.Errorf("%w: %v", errRejected, checkErr)
	}

	if err := s.ensure(group); err != nil {
		return false, false, fmt.Errorf("create newsgroup: %w", err)
	}

	// while the group database is converted (-convert-pagesize, by another input or another
	// process) the open or the lookup fails for a while: wait for it, not an article error
	if known == nil {
		var found bool
		err := s.groupDBLookup(group, func(groupDB *database.GroupDB) (err error) {
			found, err = groupDB.LookupMsgIdInArticlesDB(msgid)
			return err
		})
		if err != nil {
			return false, false, err
		}
		known = &found
	}
	if *known {
		return false, true, nil
	}

	// Wait here, outside the batch writer and after returning the group handle.
	slot, err := s.proc.History.ReserveArticle(s.stop)
	if errors.Is(err, context.Canceled) {
		return false, false, errStopped
	}
	if err != nil {
		return false, false, fmt.Errorf("reserve article history: %w", err)
	}
	// The capture goroutine owns the article and its slot after the call; the barrier keeps
	// the article only if it was captured.
	p.barrier.Track(article, group)
	res, err := s.proc.ProcessImportedArticle(article, group, slot)
	p.barrier.Untrack(article, group)
	switch {
	case res == history.CasePass && err == nil:
		return true, false, nil
	case res == history.CaseError:
		return false, false, fmt.Errorf("%w: %v", errRejected, err)
	case err != nil:
		return false, false, fmt.Errorf("process (case %d): %w", res, err)
	}
	return false, false, fmt.Errorf("process: unexpected case %d", res)
}

// groupDBLookup runs lookup on the database of group, waiting while it is temporarily
// unavailable (retryGroupDB): its open fails as "open group database", lookup as
// "message-id lookup".
func (s *processorSink) groupDBLookup(group string, lookup func(*database.GroupDB) error) error {
	_, err := retryGroupDB(s.stop, group, func() (bool, error) {
		groupDB, err := s.db.GetGroupDB(group)
		if err != nil {
			if groupDB != nil {
				groupDB.Return()
			}
			return false, fmt.Errorf("open group database: %w", err)
		}
		err = lookup(groupDB)
		groupDB.Return()
		if err != nil {
			return false, fmt.Errorf("message-id lookup: %w", err)
		}
		return true, nil
	})
	return err
}

// retryGroupDBEvery is the pause between two attempts of retryGroupDB.
const retryGroupDBEvery = time.Second

// retryGroupDB runs lookup until it returns no error or an error that is not temporary
// (database.IsGroupDBTemporary: the group database is being initialized or converted, or
// another process holds it), once per retryGroupDBEvery. It returns errStopped when stop is
// closed while it waits.
func retryGroupDB(stop <-chan struct{}, group string, lookup func() (bool, error)) (bool, error) {
	for attempt := 1; ; attempt++ {
		found, err := lookup()
		if err == nil || !database.IsGroupDBTemporary(err) {
			return found, err
		}
		if attempt == 1 || attempt%60 == 0 {
			log.Printf("[MBOX-IMPORT] group database '%s' not available yet (attempt %d), waiting: %v", group, attempt, err)
		}
		select {
		case <-stop:
			return false, errStopped
		case <-time.After(retryGroupDBEvery):
		}
	}
}

// endInput waits until every article of this input handed to the batch writer is committed.
// A shutdown signal does not end the wait, bounded by timeout (0: no limit). The barrier
// counts only this input's articles: with -parallel another input's articles of the same
// group neither release nor fail it.
func (p *processorInput) endInput(timeout time.Duration) error {
	return p.barrier.Wait(timeout)
}

// newProcessor builds the processor for a real run; tests replace it. A nil pool is fine:
// the bulk path of ProcessArticle never uses the pool.
var newProcessor = func(db *database.Database, hashLen int) (*processor.Processor, error) {
	return processor.NewProcessorE(db, nil, hashLen)
}
