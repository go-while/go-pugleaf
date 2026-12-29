package main

// Parallel parsing within one input (plan importer-parallel-parse, -workers N). The reader of
// an input (readMbox, the spool walker, the UAT loop) reads each article as before, up to the
// body read, and hands it to handleLines. With a pipeline as its sink, handleLines queues the
// article instead of running it:
//
//   - N workers run the part that needs no shared state: the message-id and header checks,
//     rewriteHead, targetGroup, buildArticle and the processor's article-only bulk checks
//     (parseArticle, checkedSink.checkArticle). A worker writes only into its job.
//   - ONE submitter takes the jobs in file order, waits until each one is parsed, and does
//     everything that touches shared state as handleLines does it: the counts, the reject
//     memory, the group, the commit barrier, the duplicate lookup (with a presenceSink: its
//     answer, see below), the history reservation and ProcessImportedArticle. So the
//     articles reach the processor in file order, as without a pipeline.
//
// Both queues are bounded, so a slow sink stops the reader. The input's import function
// drains the pipeline (drainPipeline) before it reads a count, waits for the commits or
// writes the summary. -workers 1 makes no pipeline: the reader runs handleLines itself.
//
// Presence lookups ahead (presenceSink, the real run's processorInput): the lookup whether
// the target group already stores an article does not run on the submitter one article at a
// time. The submitter holds up to lookAhead jobs taken off the order queue, at most about
// maxAheadBytes of articles (taking more whenever it waits) and, as soon as one is parsed and
// will reach the sink's lookup, adds
// its message-id to a batch of its target group, creating the group first (ensureGroup, in
// file order, as handleChecked does before its lookup). A batch goes to the lookup
// goroutines (as many as workers) when it holds lookupBatchSize ids, or when the submitter
// needs the answer for the job it is at; each batch is one query per chunk
// (GroupDB.LookupMsgIdsInArticlesDB), several batches run at once. The submitter still
// hands the jobs to the sink one by one in file order (handlePresent with the answer), so
// the commit barrier, the history reservation, ProcessImportedArticle (and so the article
// numbers) and the counts stay where they were. A job without an answer (its lookup failed,
// or the stop came) and a job whose message-id this input stored in the same group a short
// while before (recentStored: the answer may predate that store) take the sink's own
// lookup instead (handleChecked), as without the batches.
//
// Two effects of looking up ahead, both harmless to the stored data:
//   - After the shutdown signal the jobs still in ahead are dropped, but their groups may
//     have been created already (ensureGroup runs when a job is queued for its lookup, up to
//     lookAhead jobs before it is handed over): such a group can stay without articles, as a
//     group could before when the stop came in the history admission wait.
//   - Counts only: an answer may be older than the lookup without batches would have been.
//     A copy of an article that another -parallel input, or this input further back than
//     recentStored remembers, handed over shortly before can get "not stored" although the
//     first copy was committed meanwhile; it then counts as stored instead of present. It is
//     never stored twice: ProcessImportedArticle looks it up again, and the batch writer
//     inserts with INSERT OR IGNORE. Without batches the same could happen when the first
//     copy was not committed yet at the lookup.

import (
	"errors"
	"fmt"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

// maxWorkers is the upper bound of -workers.
const maxWorkers = 64

// pipelineQueuePerWorker sizes both queues of a pipeline (work and order: 4 × workers each).
// The reader waits when the order queue is full, so an input holds at most 4 × workers + 2
// articles read but not handed to the sink: the order queue, the job the submitter is at and
// the one the reader is queueing. A job a worker holds is always one of these. With a
// presenceSink the submitter holds up to lookAhead jobs more, at most about maxAheadBytes of
// articles (lookAheadPerWorker).
const pipelineQueuePerWorker = 4

// lookupBatchSize is the most message-ids of one group that go into one presence lookup.
const lookupBatchSize = 128

// lookAheadPerWorker sizes the look-ahead of a pipeline with a presenceSink: its submitter
// holds up to lookAheadPerWorker × workers jobs (at most maxLookAhead) besides the queues,
// two full batches per lookup goroutine, so the lookups go on while it applies the answers.
// maxAheadBytes bounds the same jobs by size: the submitter takes no further job while the
// articles it holds add up to maxAheadBytes or more (header and body lines as read, one byte
// per line end), so large articles (-max-article-size up to 1 MiB, or 0: no limit) cut the
// look-ahead short instead of holding gigabytes per input. It always takes a job when it
// holds none, so an article larger than the bound still goes through.
const (
	lookAheadPerWorker = 2 * lookupBatchSize
	maxLookAhead       = 4096
	maxAheadBytes      = 64 << 20
)

// aheadByteLimit is maxAheadBytes; tests lower it.
var aheadByteLimit = maxAheadBytes

// recentStoredFactor: the submitter remembers the group and message-id of every article it
// stored for recentStoredFactor × lookAhead jobs (recentStored). A later copy of the article
// within them is looked up again on the submitter, even when the answer of its batch says
// "not stored": the batch may have been looked up before the first copy was committed, where
// the lookup without batches would run after it.
const recentStoredFactor = 4

// pipelineGoroutines counts the worker, submitter and lookup goroutines of all pipelines
// that have not returned yet; tests read it to find a pipeline that was not drained.
var pipelineGoroutines atomic.Int64

// Test hooks, nil outside tests: pipelineHoldJob runs in a worker before it parses the job
// with sequence number seq (a test holds one there), pipelineJobParsed after it parsed it.
var pipelineHoldJob, pipelineJobParsed func(seq int)

// pipelineAheadHeld is a test hook, nil outside tests: the submitter calls it with the bytes
// it holds in ahead each time it took a job.
var pipelineAheadHeld func(held int)

// defaultWorkers is the default of -workers: GOMAXPROCS (the CPUs the process may use, a
// container's CPU limit included), at most 8.
func defaultWorkers() int {
	return min(runtime.GOMAXPROCS(0), 8)
}

// checkedSink is an inputSink that takes an article the pipeline's workers built and checked
// already, so the submitter does not build or check it again (countingSink, processorInput).
// A sink without it gets the built article through Handle and checks it there.
type checkedSink interface {
	// checkArticle runs the processor's article-only bulk checks; several workers call it
	// at the same time, so it must write nothing shared.
	checkArticle(article *models.Article) error
	// handleChecked is the rest of Handle, with checkErr the result of checkArticle.
	handleChecked(msgid string, article *models.Article, checkErr error, group string) (stored, present bool, err error)
}

// presenceSink is a checkedSink that can look up ahead whether a group already stores an
// article (processorInput). The pipeline's submitter creates the group (ensureGroup), its
// lookup goroutines look up batches of message-ids (lookupPresent) and the submitter hands
// each article over with the answer (handlePresent), in file order.
type presenceSink interface {
	checkedSink
	// ensureGroup creates group when needed, as handleChecked does before its lookup, and
	// may open its database (processorInput: so -convert-pagesize converts the new groups
	// one after the other, in file order); only the submitter calls it.
	ensureGroup(group string) error
	// lookupPresent returns the set of msgids that group stores; several goroutines call it
	// at the same time.
	lookupPresent(group string, msgids []string) (map[string]bool, error)
	// handlePresent is handleChecked (checkErr nil) with found the answer of lookupPresent.
	handlePresent(msgid string, article *models.Article, group string, found bool) (stored, present bool, err error)
}

// lookupBatch is the message-ids of one group that one lookupPresent call looks up.
type lookupBatch struct {
	group string
	jobs  []*parseJob
	sent  bool // handed to the lookup goroutines (submitter only)
}

// parseJob is one article on its way through the pipeline, or a flush marker.
type parseJob struct {
	c             *counters // the counters of the input the article belongs to
	seq           int       // the article's place in the input, from 0
	tooBigSeen    int       // records the source read past as too big before this article (UAT)
	readSeen      int       // c.Read and c.ParserSkipped when the article was queued
	parserSeen    int
	rawHead, body []string
	isBinary      bool
	// opts is a copy of the options when the article was read: the spool walker changes
	// sourceDir and sourceGroup per file while the workers run
	opts    runOptions
	done    chan struct{} // closed by the worker when the fields below are set
	flushed chan struct{} // a flush marker (no article): closed by the submitter

	prepared bool // false: the worker saw the stop and left the article alone
	parse    articleParse
	skipLog  string // logged when the skip of an article the reader skipped itself is counted
	// bodyErr is the log line of an article whose body the reader could not read (bodyError):
	// it never reaches the sink, the submitter counts it as an article error
	bodyErr  string
	article  *models.Article
	buildErr error
	checkErr error

	// presence lookup ahead (presenceSink); the submitter sets the fields up to lookDone
	// before the batch goes to a lookup goroutine, which sets lookOK and found and then
	// closes lookDone
	size      int           // bytes of the article as read (presenceSink only; maxAheadBytes)
	pos       int           // the job's place among the jobs the submitter took (pipeline.popped)
	lookTried bool          // the submitter considered the job for a lookup (queueLookup)
	lookBatch *lookupBatch  // the batch the message-id is in; nil: no lookup ahead
	lookDone  chan struct{} // closed when lookOK and found are set
	lookOK    bool          // the lookup ran without an error
	found     bool          // the group stores the message-id
}

// wantsLookup reports whether a prepared job reaches the sink's presence lookup: it goes to
// the sink, was built and passed the article-only checks.
func (j *parseJob) wantsLookup() bool {
	return j.prepared && j.bodyErr == "" && j.parse.skip == skipNone && j.buildErr == nil && j.checkErr == nil
}

// pipeline is the parallel parser of one input. It is an inputSink only so the readers can
// take it where they take the sink; handleLines hands it the articles (submit).
type pipeline struct {
	in       inputSink
	checker  checkedSink  // in as a checkedSink, nil when it is none
	presence presenceSink // in as a presenceSink, nil when it is none (no lookups ahead)
	stop     <-chan struct{}
	work     chan *parseJob // to the workers
	order    chan *parseJob // to the submitter, in file order
	// mu guards the counters the submitter writes (Skipped, own, routed, Stored, Present,
	// Rejected, Errors, admissionStopped) while the pipeline runs: the reader takes it when it
	// writes or logs one of them (lockCounters). The reader's own counts (Read, Files, ...)
	// are never written by the submitter.
	mu        sync.Mutex
	workers   sync.WaitGroup
	finished  chan struct{} // closed when the submitter has returned
	cancelled int           // jobs the submitter dropped after the stop; read after finished
	submitted int           // articles queued so far (reader only): the next seq
	closed    bool          // finish ran (reader only)
	// readerTooBig is the too-big records the source has read past so far (reader only,
	// noteReaderTooBig); cutTooBig is that number for the article the submitter stopped at,
	// set once (cut) and read after finished (readerTooBigAtCut)
	readerTooBig int
	cut          bool
	cutTooBig    int
	// readSeen and parserSeen are those of the last article the submitter applied: after a cut
	// they are the input's Read and ParserSkipped (finish)
	readSeen, parserSeen int

	// the submitter's own state: the jobs it took off the order queue and has not applied
	// yet, in file order (ahead; 1 job at a time without a presenceSink), and, with one, the
	// lookups ahead
	ahead        []*parseJob
	aheadBytes   int                     // sum of size over ahead (maxAheadBytes)
	lookAhead    int                     // most jobs in ahead
	orderOpen    bool                    // the order queue is not closed yet
	popped       int                     // jobs taken off ahead so far
	cursor       int                     // ahead[:cursor] were considered for a lookup (scan)
	batchSize    int                     // lookupBatchSize
	pending      map[string]*lookupBatch // per group: the batch being filled
	lookups      chan *lookupBatch       // to the lookup goroutines
	lookupers    sync.WaitGroup
	recentKeep   int            // recentStoredFactor × lookAhead
	recentStored map[string]int // group + "\x00" + msgid -> pos of the last job that stored it
	recentFIFO   []recentEntry  // the entries of recentStored, oldest first
}

// recentEntry is one store recentStored remembers.
type recentEntry struct {
	key string
	pos int
}

// startPipeline returns the sink the reader of an input hands its articles to: a pipeline
// with workers parsing goroutines in front of in, or in itself for workers <= 1.
func startPipeline(in inputSink, workers int, stop <-chan struct{}) inputSink {
	if workers <= 1 {
		return in
	}
	q := workers * pipelineQueuePerWorker
	p := &pipeline{
		in:       in,
		stop:     stop,
		work:     make(chan *parseJob, q),
		order:    make(chan *parseJob, q),
		finished: make(chan struct{}),
	}
	p.checker, _ = in.(checkedSink)
	p.presence, _ = in.(presenceSink)
	p.lookAhead, p.orderOpen = 1, true
	lookupers := 0
	if p.presence != nil {
		lookupers = workers
		p.lookAhead = min(workers*lookAheadPerWorker, maxLookAhead)
		p.batchSize = lookupBatchSize
		p.pending = make(map[string]*lookupBatch)
		p.lookups = make(chan *lookupBatch, lookupers)
		p.recentKeep = recentStoredFactor * p.lookAhead
		p.recentStored = make(map[string]int)
	}
	pipelineGoroutines.Add(int64(workers+lookupers) + 1)
	for range workers {
		p.workers.Go(p.runWorker)
	}
	for range lookupers {
		p.lookupers.Go(p.runLookups)
	}
	go p.runSubmitter()
	return p
}

// drainPipeline waits until every article handed to feed (when it is a pipeline) went to
// the sink and its goroutines have returned; a no-op for any other sink. It is called once
// the reader is done, before the counters of c are read.
func drainPipeline(feed inputSink, c *counters) {
	if p, ok := feed.(*pipeline); ok {
		p.finish(c)
	}
}

// lockCounters locks the counters the submitter of sink writes, when sink is a pipeline, and
// returns the unlock function; for any other sink both are no-ops.
func lockCounters(sink inputSink) func() {
	if p, ok := sink.(*pipeline); ok {
		p.mu.Lock()
		return p.mu.Unlock
	}
	return func() {}
}

// admissionStopped reports whether the sink refused an article of c because of the stop
// (countHandled), reading it under the pipeline's lock when sink is one: the reader then
// stops as it does on the stop channel.
func admissionStopped(c *counters, sink inputSink) bool {
	unlock := lockCounters(sink)
	defer unlock()
	return c.admissionStopped
}

// noteReaderTooBig tells the pipeline, when sink is one, how many records the source has read
// past as too big so far without handing them over (a UAT package's TooBig); every article
// queued after it carries the number. A no-op for any other sink.
func noteReaderTooBig(sink inputSink, n int) {
	if p, ok := sink.(*pipeline); ok {
		p.readerTooBig = n
	}
}

// readerTooBigAtCut returns how many of the total too-big records the source read past are
// counted once the pipeline is drained: all of them, or, when the submitter stopped at an
// article (refused because of the stop, or dropped after it), only those read past before
// that article. The reader may have read past more while it was ahead of the submitter;
// -workers 1 stops at that article and never reaches them.
func readerTooBigAtCut(sink inputSink, total int) int {
	if p, ok := sink.(*pipeline); ok && p.cut {
		return p.cutTooBig
	}
	return total
}

// flushCounters waits until the submitter of sink, when it is a pipeline, has counted every
// article handed to it so far: the reader may then read the counters (a foreign check at the
// end of an mbox file in a spool). A no-op for any other sink.
func flushCounters(sink inputSink) {
	if p, ok := sink.(*pipeline); ok {
		p.flush()
	}
}

// submit queues one article (handleLines). It waits while the queues are full.
func (p *pipeline) submit(c *counters, rawHead, body []string, isBinary bool, opts *runOptions) {
	j := &parseJob{c: c, seq: p.submitted, tooBigSeen: p.readerTooBig, readSeen: c.Read, parserSeen: c.ParserSkipped,
		rawHead: rawHead, body: body, isBinary: isBinary, opts: *opts, done: make(chan struct{})}
	if p.presence != nil {
		for _, l := range rawHead {
			j.size += len(l) + 1
		}
		for _, l := range body {
			j.size += len(l) + 1
		}
	}
	p.submitted++
	p.work <- j
	p.order <- j
}

// skip queues an article the reader skipped itself (too big): no worker parses it, the
// submitter counts it in its place in the file (and logs logLine), or drops it after the stop
// like every other article.
func (p *pipeline) skip(c *counters, reason skipReason, own bool, logLine string) {
	j := &parseJob{c: c, seq: p.submitted, tooBigSeen: p.readerTooBig, readSeen: c.Read, parserSeen: c.ParserSkipped,
		done: make(chan struct{}), prepared: true, parse: articleParse{skip: reason, own: own}, skipLog: logLine}
	p.submitted++
	close(j.done)
	p.order <- j
}

// bodyError queues an article whose body the reader could not read (countBodyError): no
// worker parses it and it never goes to the sink; the submitter counts it as an article error
// in its place in the file (and logs logLine), or drops it after the stop like every other
// article.
func (p *pipeline) bodyError(c *counters, logLine string) {
	j := &parseJob{c: c, seq: p.submitted, tooBigSeen: p.readerTooBig, readSeen: c.Read, parserSeen: c.ParserSkipped,
		done: make(chan struct{}), prepared: true, bodyErr: logLine}
	p.submitted++
	close(j.done)
	p.order <- j
}

// flush waits until the submitter has applied every job queued before it.
func (p *pipeline) flush() {
	j := &parseJob{flushed: make(chan struct{})}
	p.order <- j
	<-j.flushed
}

// finish closes the queues and waits for the workers and the submitter. After a cut c.Read and
// c.ParserSkipped go back to what they were at the last article applied, as if the reader had
// stopped there: the jobs dropped after the stop were never handed to the sink, and the
// messages the parser stepped over behind them were only read ahead. With dropped jobs the
// input counts as stopped (admissionStopped), so it is never marked done.
func (p *pipeline) finish(c *counters) {
	if p.closed {
		return
	}
	p.closed = true
	close(p.work)
	close(p.order)
	p.workers.Wait()
	<-p.finished
	if p.cut && c != nil {
		c.Read, c.ParserSkipped = p.readSeen, p.parserSeen
	}
	if p.cancelled > 0 && c != nil {
		c.admissionStopped = true
		log.Printf("[MBOX-IMPORT] file=%q: %d article(s) read ahead were not handed over after the shutdown signal (not counted as read)",
			c.File, p.cancelled)
	}
}

// stopped reports whether the shutdown signal has arrived.
func (p *pipeline) stopped() bool {
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

// runWorker parses the jobs it gets until the work queue is closed.
func (p *pipeline) runWorker() {
	defer pipelineGoroutines.Add(-1)
	for j := range p.work {
		if pipelineHoldJob != nil {
			pipelineHoldJob(j.seq)
		}
		if !p.stopped() {
			j.prepare(p.checker)
		}
		if pipelineJobParsed != nil {
			pipelineJobParsed(j.seq)
		}
		close(j.done)
	}
}

// prepare runs the part of handleLines and of the sink's Handle that writes nothing shared:
// parseArticle, buildArticle and the article-only checks.
func (j *parseJob) prepare(checker checkedSink) {
	j.parse = parseArticle(j.rawHead, j.body, j.isBinary, &j.opts)
	if j.parse.skip == skipNone {
		j.article, j.buildErr = buildArticle(j.parse.msgid, j.parse.head, j.body)
		if j.buildErr == nil && checker != nil {
			// Workers may only run code that writes nothing shared. CheckBulkArticle does
			// write shared state (batch group pointers) under processor.RunRSLIGHTImport;
			// mbox-importer never sets it, and a use of that flag here would race.
			j.checkErr = checker.checkArticle(j.article)
		}
	}
	j.rawHead, j.body, j.parse.head = nil, nil, nil // the article holds what is still needed
	j.prepared = true
}

// runSubmitter applies the jobs in file order until the order queue is closed. After the stop
// (the signal, or an admission the sink refused because of it) no further job goes to the
// sink: the input is cut there, as the reader without a pipeline stops after the article it
// is at.
func (p *pipeline) runSubmitter() {
	defer close(p.finished)
	defer pipelineGoroutines.Add(-1) // before finished is closed
	if p.presence != nil {
		defer p.endLookups() // runs first: finish returns only after the lookup goroutines
	}
	for p.fill() {
		j := p.ahead[0]
		p.ahead[0] = nil
		p.ahead = p.ahead[1:]
		p.aheadBytes -= j.size
		if p.cursor > 0 {
			p.cursor--
		}
		j.pos = p.popped
		p.popped++
		p.submitOne(j)
	}
}

// fill takes the jobs queued on the order queue into ahead, as far as canTake allows, without
// waiting; it waits only while ahead is empty. It returns false once the order queue is closed
// and every job was taken off ahead.
func (p *pipeline) fill() bool {
	for p.canTake() {
		var j *parseJob
		ok := true
		if len(p.ahead) == 0 {
			j, ok = <-p.order
		} else {
			select {
			case j, ok = <-p.order:
			default:
				return true
			}
		}
		if !ok {
			p.orderOpen = false
			break
		}
		p.take(j)
	}
	return len(p.ahead) > 0
}

// canTake reports whether the submitter takes another job off the order queue into ahead:
// the queue is open, ahead holds fewer than lookAhead jobs and, unless it holds none, fewer
// than aheadByteLimit bytes (maxAheadBytes). Not taking more never stalls the submitter: the
// job it waits for is parsed by a worker and looked up by a lookup goroutine either way.
func (p *pipeline) canTake() bool {
	return p.orderOpen && len(p.ahead) < p.lookAhead && (len(p.ahead) == 0 || p.aheadBytes < aheadByteLimit)
}

// take appends j to ahead.
func (p *pipeline) take(j *parseJob) {
	p.ahead = append(p.ahead, j)
	p.aheadBytes += j.size
	if pipelineAheadHeld != nil {
		pipelineAheadHeld(p.aheadBytes)
	}
}

// submitOne applies the job taken off ahead: a flush marker is released, a job after the stop
// dropped, any other job counted and handed to the sink, with the answer of its lookup ahead
// when it has one.
func (p *pipeline) submitOne(j *parseJob) {
	if j.flushed != nil {
		close(j.flushed)
		return
	}
	p.waitFor(j.done)
	// the stop is checked after the worker is done: a worker that saw it left the job
	// unprepared, and the submitter sees it as well
	if !j.prepared || p.stopped() || j.c.admissionStopped {
		p.cutAt(j)
		p.cancelled++
		return
	}
	if p.presence != nil && j.wantsLookup() {
		if !j.lookTried {
			p.queueLookup(j) // taken off ahead before scan reached it
		}
		if j.lookBatch != nil {
			if !j.lookBatch.sent {
				p.dispatchAll(j.lookBatch)
			}
			p.waitFor(j.lookDone)
			if p.stopped() { // the stop came during the lookup: cut here, as above
				p.cutAt(j)
				p.cancelled++
				return
			}
		}
	}
	p.readSeen, p.parserSeen = j.readSeen, j.parserSeen
	p.apply(j)
}

// waitFor waits until ch is closed. With a presenceSink it goes on meanwhile taking jobs off
// the order queue and queueing the lookups of the parsed ones, so neither the reader nor the
// lookup goroutines wait for the submitter.
func (p *pipeline) waitFor(ch <-chan struct{}) {
	if p.presence == nil {
		<-ch
		return
	}
	for {
		p.scan()
		var order chan *parseJob // nil: ahead is full or the queue closed, never ready
		if p.canTake() {
			order = p.order
		}
		var parsed chan struct{} // the job scan stopped at (not parsed yet)
		if p.cursor < len(p.ahead) {
			parsed = p.ahead[p.cursor].done
		}
		select {
		case <-ch:
			return
		case j, ok := <-order:
			if !ok {
				p.orderOpen = false
				continue
			}
			p.take(j)
		case <-parsed:
		}
	}
}

// scan considers the jobs of ahead from the cursor on, in file order, for a lookup ahead, up
// to the first one that is not parsed yet.
func (p *pipeline) scan() {
	for p.cursor < len(p.ahead) {
		j := p.ahead[p.cursor]
		if j.flushed == nil {
			select {
			case <-j.done:
			default:
				return
			}
			if !j.lookTried && j.wantsLookup() && !p.stopped() {
				p.queueLookup(j)
			}
		}
		p.cursor++
	}
}

// queueLookup adds the message-id of a parsed job to the batch of its target group, creating
// the group first when the batch is new; a full batch goes to the lookup goroutines. When
// the group cannot be created the job gets no lookup ahead: handleChecked tries again and
// reports the error as it always did. The group is created before the job is handed over:
// when the stop drops the job, the group may stay without articles (see the top of the file).
func (p *pipeline) queueLookup(j *parseJob) {
	j.lookTried = true
	group := j.parse.group
	b := p.pending[group]
	if b == nil {
		if err := p.presence.ensureGroup(group); err != nil {
			return
		}
		b = &lookupBatch{group: group}
		p.pending[group] = b
	}
	j.lookBatch, j.lookDone = b, make(chan struct{})
	b.jobs = append(b.jobs, j)
	if len(b.jobs) >= p.batchSize {
		p.dispatch(b)
	}
}

// dispatch hands batch b to the lookup goroutines.
func (p *pipeline) dispatch(b *lookupBatch) {
	b.sent = true
	delete(p.pending, b.group)
	p.lookups <- b
}

// dispatchAll hands first, then every other batch still being filled, to the lookup
// goroutines: the submitter needs the answer of first now.
func (p *pipeline) dispatchAll(first *lookupBatch) {
	p.dispatch(first)
	for _, b := range p.pending {
		p.dispatch(b)
	}
}

// endLookups closes the lookup queue and waits for the lookup goroutines.
func (p *pipeline) endLookups() {
	close(p.lookups)
	p.lookupers.Wait()
}

// runLookups looks up the batches it gets until the lookup queue is closed. After the stop it
// leaves them unanswered: the submitter drops their jobs anyway.
func (p *pipeline) runLookups() {
	defer pipelineGoroutines.Add(-1)
	for b := range p.lookups {
		var present map[string]bool
		ok := false
		if !p.stopped() {
			ids := make([]string, len(b.jobs))
			for i, j := range b.jobs {
				ids[i] = j.parse.msgid
			}
			var err error
			present, err = p.presence.lookupPresent(b.group, ids)
			ok = err == nil
			if err != nil && !errors.Is(err, errStopped) {
				log.Printf("[MBOX-IMPORT] lookup of %d message-id(s) in group=%s failed, each is looked up on its own: %v", len(ids), b.group, err)
			}
		}
		for _, j := range b.jobs {
			j.lookOK, j.found = ok, ok && present[j.parse.msgid]
			close(j.lookDone)
		}
		// the jobs keep b (lookBatch): without this the first ones applied would keep the
		// articles of the whole batch reachable. The submitter no longer reads b.jobs.
		b.jobs = nil
	}
}

// storedRecently reports whether this input stored the message-id of j in its group within
// the last recentKeep jobs (recentStoredFactor).
func (p *pipeline) storedRecently(j *parseJob) bool {
	_, ok := p.recentStored[j.parse.group+"\x00"+j.parse.msgid]
	return ok
}

// noteStored remembers that j was stored (storedRecently) and forgets the stores older than
// recentKeep jobs.
func (p *pipeline) noteStored(j *parseJob) {
	key := j.parse.group + "\x00" + j.parse.msgid
	p.recentStored[key] = j.pos
	p.recentFIFO = append(p.recentFIFO, recentEntry{key: key, pos: j.pos})
	for len(p.recentFIFO) > 0 && p.recentFIFO[0].pos < j.pos-p.recentKeep {
		e := p.recentFIFO[0]
		if p.recentStored[e.key] == e.pos {
			delete(p.recentStored, e.key)
		}
		p.recentFIFO[0] = recentEntry{}
		p.recentFIFO = p.recentFIFO[1:]
	}
}

// cutAt records the first article the submitter stopped at (readerTooBigAtCut).
func (p *pipeline) cutAt(j *parseJob) {
	if !p.cut {
		p.cut, p.cutTooBig = true, j.tooBigSeen
	}
}

// apply counts one parsed article and hands it to the sink, as handleLines does.
func (p *pipeline) apply(j *parseJob) {
	c, r := j.c, &j.parse
	if j.bodyErr != "" {
		p.mu.Lock()
		c.Errors++
		p.mu.Unlock()
		log.Print(j.bodyErr)
		return
	}
	p.mu.Lock()
	toSink := r.count(c)
	p.mu.Unlock()
	if !toSink {
		if j.skipLog != "" {
			log.Print(j.skipLog)
		}
		return
	}
	stored, present, err := p.handle(j) // not under mu: the sink may wait (history, batch queue)
	if p.presence != nil && stored && err == nil {
		p.noteStored(j)
	}
	p.mu.Lock()
	countHandled(c, r.msgid, r.group, stored, present, err)
	refused := c.admissionStopped
	p.mu.Unlock()
	if refused {
		p.cutAt(j) // the sink refused it because of the stop: the input ends here
	}
}

// handle hands a parsed article to the sink: the built and checked article to a checkedSink,
// else the built article through Handle.
func (p *pipeline) handle(j *parseJob) (bool, bool, error) {
	if p.checker == nil {
		art := func() (*models.Article, error) { return j.article, j.buildErr }
		return p.in.Handle(j.parse.msgid, art, j.parse.group)
	}
	if j.buildErr != nil {
		return false, false, fmt.Errorf("%w: %v", errRejected, j.buildErr)
	}
	// the answer of the lookup ahead, unless it failed or may predate a store of the same
	// message-id by this input (then the sink looks it up itself, as without lookups ahead)
	if j.lookBatch != nil && j.lookOK && (j.found || !p.storedRecently(j)) {
		return p.presence.handlePresent(j.parse.msgid, j.article, j.parse.group, j.found)
	}
	return p.checker.handleChecked(j.parse.msgid, j.article, j.checkErr, j.parse.group)
}

// Handle is there because inputSink requires it (the readers take the pipeline as their sink);
// handleLines never calls it. It hands one article straight to the sink, after the queued ones
// went there; after finish nothing is queued any more and it hands over at once (never blocks).
func (p *pipeline) Handle(msgid string, art func() (*models.Article, error), group string) (bool, bool, error) {
	if !p.closed {
		p.flush()
	}
	return p.in.Handle(msgid, art, group)
}

// endInput is there because inputSink requires it; the import functions drain the pipeline
// themselves (drainPipeline) and call the inner sink's endInput. It drains, then delegates.
func (p *pipeline) endInput(timeout time.Duration) error {
	p.finish(nil)
	return p.in.endInput(timeout)
}
