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
//     memory, the group, the commit mark, the duplicate lookup, the history reservation and
//     ProcessImportedArticle. So the articles reach the processor in file order, as without
//     a pipeline.
//
// Both queues are bounded, so a slow sink stops the reader. The input's import function
// drains the pipeline (drainPipeline) before it reads a count, waits for the commits or
// writes the summary. -workers 1 makes no pipeline: the reader runs handleLines itself.

import (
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
// the one the reader is queueing. A job a worker holds is always one of these.
const pipelineQueuePerWorker = 4

// pipelineGoroutines counts the worker and submitter goroutines of all pipelines that have
// not returned yet; tests read it to find a pipeline that was not drained.
var pipelineGoroutines atomic.Int64

// Test hooks, nil outside tests: pipelineHoldJob runs in a worker before it parses the job
// with sequence number seq (a test holds one there), pipelineJobParsed after it parsed it.
var pipelineHoldJob, pipelineJobParsed func(seq int)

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

// parseJob is one article on its way through the pipeline, or a flush marker.
type parseJob struct {
	c             *counters // the counters of the input the article belongs to
	seq           int       // the article's place in the input, from 0
	tooBigSeen    int       // records the source read past as too big before this article (UAT)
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
}

// pipeline is the parallel parser of one input. It is an inputSink only so the readers can
// take it where they take the sink; handleLines hands it the articles (submit).
type pipeline struct {
	in      inputSink
	checker checkedSink // in as a checkedSink, nil when it is none
	stop    <-chan struct{}
	work    chan *parseJob // to the workers
	order   chan *parseJob // to the submitter, in file order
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
	pipelineGoroutines.Add(int64(workers) + 1)
	for range workers {
		p.workers.Go(p.runWorker)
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
	j := &parseJob{c: c, seq: p.submitted, tooBigSeen: p.readerTooBig, rawHead: rawHead, body: body, isBinary: isBinary,
		opts: *opts, done: make(chan struct{})}
	p.submitted++
	p.work <- j
	p.order <- j
}

// skip queues an article the reader skipped itself (too big): no worker parses it, the
// submitter counts it in its place in the file (and logs logLine), or drops it after the stop
// like every other article.
func (p *pipeline) skip(c *counters, reason skipReason, own bool, logLine string) {
	j := &parseJob{c: c, seq: p.submitted, tooBigSeen: p.readerTooBig, done: make(chan struct{}), prepared: true,
		parse: articleParse{skip: reason, own: own}, skipLog: logLine}
	p.submitted++
	close(j.done)
	p.order <- j
}

// bodyError queues an article whose body the reader could not read (countBodyError): no
// worker parses it and it never goes to the sink; the submitter counts it as an article error
// in its place in the file (and logs logLine), or drops it after the stop like every other
// article.
func (p *pipeline) bodyError(c *counters, logLine string) {
	j := &parseJob{c: c, seq: p.submitted, tooBigSeen: p.readerTooBig, done: make(chan struct{}), prepared: true,
		bodyErr: logLine}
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

// finish closes the queues and waits for the workers and the submitter. The jobs the
// submitter dropped after the stop were never handed to the sink: they are taken off c.Read
// (as if the reader had stopped before them), and the input counts as stopped
// (admissionStopped), so it is never marked done.
func (p *pipeline) finish(c *counters) {
	if p.closed {
		return
	}
	p.closed = true
	close(p.work)
	close(p.order)
	p.workers.Wait()
	<-p.finished
	if p.cancelled > 0 && c != nil {
		c.Read -= p.cancelled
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
	for j := range p.order {
		if j.flushed != nil {
			close(j.flushed)
			continue
		}
		<-j.done
		// the stop is checked after the worker is done: a worker that saw it left the job
		// unprepared, and the submitter sees it as well
		if !j.prepared || p.stopped() || j.c.admissionStopped {
			p.cutAt(j)
			p.cancelled++
			continue
		}
		p.apply(j)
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
