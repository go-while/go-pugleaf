package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mbox "github.com/go-while/go-lib-mbox2nntp"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/processor"
	"github.com/go-while/mbox2nntp/uat"
)

// Tests of the parallel parsing within one input (pipeline.go, -workers N).

const (
	ppAlpha = "t.pp.alpha"
	ppOther = "t.pp.other"
	ppCount = 300 // articles of the main fixture: well over the queue of 8 workers
)

// ppKind is what happens to article i of the fixture.
type ppKind int

const (
	ppStored    ppKind = iota // filed into ppAlpha
	ppCross                   // lists ppOther first, filed into ppAlpha by the file name
	ppNoSubject               // skipped: no-subject
	ppControl                 // refused by the bulk checks: rejected
	ppForeign                 // lists only ppOther: skipped as foreign (file name ppAlpha)
	ppBinary                  // a yEnc body: skipped as binary
)

func ppKindOf(i int) ppKind {
	switch {
	case i%10 == 3:
		return ppNoSubject
	case i%17 == 5:
		return ppControl
	case i%23 == 7:
		return ppForeign
	case i%29 == 11:
		return ppBinary
	case i%13 == 1:
		return ppCross
	}
	return ppStored
}

// ppID is the message-id of article i.
func ppID(i int) string { return fmt.Sprintf("<pp-%d@pipeline.test.invalid>", i) }

// ppText is article i without an mbox separator line; groups "" gives the fixture's own.
func ppText(i int, groups string) string {
	subject := fmt.Sprintf("article %d", i)
	body := fmt.Sprintf("body of article %d\nsecond line\n", i)
	var extra string
	kind := ppKindOf(i)
	if groups == "" {
		groups = ppAlpha
		switch kind {
		case ppForeign:
			groups = ppOther
		case ppCross:
			groups = ppOther + "," + ppAlpha
		}
	}
	switch kind {
	case ppNoSubject:
		subject = ""
	case ppControl:
		extra = "Control: cancel <gone@pipeline.test.invalid>\n"
	case ppBinary:
		body = "=ybegin line=128 size=3 name=a.bin\nxyz\n=yend size=3\n"
	}
	var b strings.Builder
	b.WriteString("Path: a.example!not-for-mail\n")
	b.WriteString("From: Tester <tester@example.invalid>\n")
	b.WriteString("Newsgroups: " + groups + "\n")
	if subject != "" {
		b.WriteString("Subject: " + subject + "\n")
	}
	b.WriteString("Date: Tue, 24 Jun 2003 19:30:12 +0200\n")
	b.WriteString("Message-ID: " + ppID(i) + "\n")
	b.WriteString(extra)
	b.WriteString("\n" + body)
	return b.String()
}

// ppMbox is the mbox of articles 0..n-1.
func ppMbox(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString("From nobody Thu Dec  8 13:43:59 2016\n")
		b.WriteString(ppText(i, ""))
		b.WriteString("\n")
	}
	return b.String()
}

// ppWantAlpha is the message-ids of the fixture that go to ppAlpha, in file order.
func ppWantAlpha(n int) []string {
	var ids []string
	for i := range n {
		if k := ppKindOf(i); k == ppStored || k == ppCross {
			ids = append(ids, ppID(i))
		}
	}
	return ids
}

// ppGzip writes content gzipped to dir/name and returns the path.
func ppGzip(t *testing.T, dir, name, content string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return miWrite(t, dir, name, buf.String())
}

// ppDirGroup is the group of directory d of the spool fixtures (t.pp.d00, t.pp.d01, ...).
func ppDirGroup(d int) string { return fmt.Sprintf("t.pp.d%02d", d) }

// ppSpoolID is the message-id of article n in directory d of a spool fixture.
func ppSpoolID(d, n int) string { return fmt.Sprintf("<pp-d%02d-%d@pipeline.test.invalid>", d, n) }

// ppSpoolText is article n of directory d: it lists the next directory's group first and its
// own second, so only its own directory (opts.sourceDir) files it into its own group.
func ppSpoolText(d, n int) string {
	text := ppText(n, ppDirGroup(d+1)+","+ppDirGroup(d))
	return strings.Replace(text, ppID(n), ppSpoolID(d, n), 1)
}

// ppSink records "msgid group" in the order the articles reach it. It builds and checks in
// Handle; ppCheckedSink is the same sink as a checkedSink. onHandle runs with the number of
// articles taken so far (a test closes the stop channel there).
type ppSink struct {
	mu       sync.Mutex
	got      []string
	proc     *processor.Processor
	onHandle func(n int)
}

func newPPSink() *ppSink { return &ppSink{proc: &processor.Processor{}} }

func (s *ppSink) Handle(msgid string, art func() (*models.Article, error), group string) (bool, bool, error) {
	a, err := art()
	if err != nil {
		return false, false, fmt.Errorf("%w: %v", errRejected, err)
	}
	return s.take(msgid, s.proc.CheckBulkArticle(a), group)
}

func (s *ppSink) take(msgid string, checkErr error, group string) (bool, bool, error) {
	if checkErr != nil {
		return false, false, fmt.Errorf("%w: %v", errRejected, checkErr)
	}
	s.mu.Lock()
	s.got = append(s.got, msgid+" "+group)
	n := len(s.got)
	s.mu.Unlock()
	if s.onHandle != nil {
		s.onHandle(n)
	}
	return true, false, nil
}

func (s *ppSink) beginInput() inputSink { return s }

func (s *ppSink) endInput(time.Duration) error { return nil }

func (s *ppSink) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got...)
}

type ppCheckedSink struct{ *ppSink }

func (s ppCheckedSink) beginInput() inputSink { return s }

func (s ppCheckedSink) checkArticle(a *models.Article) error { return s.proc.CheckBulkArticle(a) }

func (s ppCheckedSink) handleChecked(msgid string, _ *models.Article, checkErr error, group string) (bool, bool, error) {
	return s.take(msgid, checkErr, group)
}

// ppSummary is the counts of a run that must not depend on -workers.
func ppSummary(r *runSummary) string {
	c := r.Total
	return fmt.Sprintf("all-foreign=%d ", ppAllForeign(r)) + fmt.Sprintf("inputs=%d input-errors=%d stopped=%t marked-done=%d read=%d stored=%d present=%d rejected=%d errors=%d skipped=%s routed=%d own=%d parser-skipped=%d files=%d not-article=%d all-foreign=%d",
		r.Inputs, r.InputErrors, r.Stopped, r.MarkedDone, c.Read, c.Stored, c.Present, c.Rejected, c.Errors,
		c.skippedDetail(), c.routed, c.own, c.ParserSkipped, c.Files, c.NotArticle, c.AllForeign)
}

// ppAllForeign is the all-foreign files of every input (counters.add does not sum them).
func ppAllForeign(r *runSummary) int {
	n := 0
	for _, c := range r.PerInput {
		n += c.AllForeign
	}
	return n
}

// ppNoPipelineLeft fails the test when a pipeline goroutine is still running
// (pipelineGoroutines). finish waits for all of them, and each one counts itself out before
// finish can see it end, so the count is 0 as soon as the import returned.
func ppNoPipelineLeft(t *testing.T) {
	t.Helper()
	if n := pipelineGoroutines.Load(); n != 0 {
		t.Fatalf("%d pipeline goroutines still running after the import returned", n)
	}
}

// ppRun imports inputs with workers through a fresh sink (checked or not) and returns the
// summary and what reached the sink.
func ppRun(t *testing.T, inputs []string, opts runOptions, workers int, checked bool, stop chan struct{}, onHandle func(n int, stop chan struct{})) (*runSummary, []string) {
	t.Helper()
	opts.workers = workers
	s := newPPSink()
	if onHandle != nil {
		s.onHandle = func(n int) { onHandle(n, stop) }
	}
	var sink articleSink = s
	if checked {
		sink = ppCheckedSink{s}
	}
	res := importInputs(inputs, &opts, sink, stop)
	ppNoPipelineLeft(t)
	return res, s.list()
}

// TestMboxPipelineSameResult: -workers 8 gives the same counts and hands the same articles
// over in the same order as -workers 1, for every input kind, with a sink that builds and
// checks itself and with a checkedSink.
func TestMboxPipelineSameResult(t *testing.T) {
	dir := t.TempDir()
	var members []tgzEntry
	zipMembers := map[string]string{}
	var zipOrder []string
	for i := range ppCount {
		name := fmt.Sprintf("pp/alpha/.art%d", i+1)
		members = append(members, tgzEntry{name: name, body: ppText(i, "")})
		zname := fmt.Sprintf("t/pp/alpha/%d", i+1)
		zipMembers[zname] = ppText(i, "")
		zipOrder = append(zipOrder, zname)
	}
	tgz := filepath.Join(dir, "t.pp.tar.gz")
	if err := os.WriteFile(tgz, tgzBuild(t, members), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		path  string
		spool bool
	}{
		{"mbox", miWrite(t, dir, ppAlpha+".mbox", ppMbox(ppCount)), false},
		{"mbox.gz", ppGzip(t, dir, ppAlpha+".mbox.gz", ppMbox(ppCount)), false},
		{"zip spool", writeZip(t, "t.pp.zip", zipMembers, zipOrder), true},
		{"tar.gz spool", tgz, false},
	}
	for _, tc := range cases {
		for _, checked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s checked=%t", tc.name, checked), func(t *testing.T) {
				opts := runOptions{spool: tc.spool}
				r1, got1 := ppRun(t, []string{tc.path}, opts, 1, checked, nil, nil)
				r8, got8 := ppRun(t, []string{tc.path}, opts, 8, checked, nil, nil)
				if s1, s8 := ppSummary(r1), ppSummary(r8); s1 != s8 {
					t.Errorf("counts differ:\n-workers 1: %s\n-workers 8: %s", s1, s8)
				}
				if r1.Total.Read != ppCount || r1.Total.Stored == 0 || r1.Total.Rejected == 0 || r1.Total.skippedTotal() == 0 {
					t.Errorf("fixture does not mix outcomes: %s", ppSummary(r1))
				}
				if strings.Join(got1, "\n") != strings.Join(got8, "\n") {
					t.Errorf("articles differ:\n-workers 1:\n%s\n-workers 8:\n%s", strings.Join(got1, "\n"), strings.Join(got8, "\n"))
				}
			})
		}
	}
}

// TestMboxPipelineFileOrder: with -workers 8 the articles of a group reach the sink in file
// order, as with -workers 1.
func TestMboxPipelineFileOrder(t *testing.T) {
	in := miWrite(t, t.TempDir(), ppAlpha+".mbox", ppMbox(ppCount))
	for _, checked := range []bool{false, true} {
		res, got := ppRun(t, []string{in}, runOptions{}, 8, checked, nil, nil)
		want := ppWantAlpha(ppCount)
		for i := range want {
			want[i] += " " + ppAlpha
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("checked=%t: order differs:\ngot:\n%s\nwant:\n%s", checked, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if res.Total.Stored != len(want) {
			t.Errorf("checked=%t: stored=%d, want %d", checked, res.Total.Stored, len(want))
		}
	}
}

// TestMboxPipelineBodyReadError: a .mbox.gz without its gzip trailer fails the body read of
// its last article (io.ErrUnexpectedEOF). That article is not handed to the sink and counts
// as one article error, with -workers 8 in its place in the file exactly as with -workers 1.
func TestMboxPipelineBodyReadError(t *testing.T) {
	dir := t.TempDir()
	full := ppGzip(t, dir, "full.mbox.gz", ppMbox(ppCount))
	data, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	in := miWrite(t, dir, ppAlpha+".mbox.gz", string(data[:len(data)-8])) // drop CRC32 and size
	last := ppID(ppCount-1) + " " + ppAlpha
	if ppKindOf(ppCount-1) != ppStored {
		t.Fatal("fixture: the last article must be one that is stored")
	}
	for _, checked := range []bool{false, true} {
		r1, got1 := ppRun(t, []string{in}, runOptions{}, 1, checked, nil, nil)
		r8, got8 := ppRun(t, []string{in}, runOptions{}, 8, checked, nil, nil)
		if s1, s8 := ppSummary(r1), ppSummary(r8); s1 != s8 {
			t.Errorf("checked=%t: counts differ:\n-workers 1: %s\n-workers 8: %s", checked, s1, s8)
		}
		if strings.Join(got1, "\n") != strings.Join(got8, "\n") {
			t.Errorf("checked=%t: articles differ between -workers 1 and 8", checked)
		}
		for _, r := range []*runSummary{r1, r8} {
			if r.Total.Errors != 1 || r.Total.Read != ppCount || r.MarkedDone != 0 {
				t.Errorf("checked=%t: %s, want errors=1 read=%d and not marked done", checked, ppSummary(r), ppCount)
			}
		}
		if slices.Contains(got1, last) || slices.Contains(got8, last) {
			t.Errorf("checked=%t: the article cut short by the read error reached the sink", checked)
		}
		if want := len(ppWantAlpha(ppCount)) - 1; len(got8) != want {
			t.Errorf("checked=%t: %d articles reached the sink, want %d", checked, len(got8), want)
		}
	}
}

// TestMboxPipelineSpoolDirectories: the spool walker moves on to the next directory while the
// workers still parse the articles of the one before: each article goes to its own
// directory's group (each job carries the options it was read with).
func TestMboxPipelineSpoolDirectories(t *testing.T) {
	root := t.TempDir()
	const dirs, perDir = 30, 10
	var want []string
	for d := range dirs {
		for n := range perDir {
			spoolWrite(t, root, fmt.Sprintf("t/pp/d%02d/%d", d, n+1), ppSpoolText(d, n))
			if k := ppKindOf(n); k == ppStored || k == ppCross || k == ppForeign {
				want = append(want, ppSpoolID(d, n)+" "+ppDirGroup(d))
			}
		}
	}
	for _, workers := range []int{1, 8} {
		res, got := ppRun(t, []string{root}, runOptions{spool: true}, workers, true, nil, nil)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("-workers %d: articles differ:\ngot:\n%s\nwant:\n%s", workers, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if res.Total.Read != dirs*perDir || res.Total.Files != dirs*perDir {
			t.Errorf("-workers %d: %s", workers, ppSummary(res))
		}
	}
}

// ppMboxGroups is an mbox of articles from..to-1, each listing groups.
func ppMboxGroups(from, to int, groups string) string {
	var b strings.Builder
	for i := from; i < to; i++ {
		b.WriteString("From nobody Thu Dec  8 13:43:59 2016\n")
		b.WriteString(ppText(i, groups))
		b.WriteString("\n")
	}
	return b.String()
}

// TestMboxPipelineSpoolMboxForeign: the all-foreign check of the mbox files in a spool gives
// the same result with -workers 8 as with -workers 1: with -foreign skip the mbox named after
// a group none of its articles lists fails the input, with -foreign file nothing does. The
// mbox without a group in its name and the one-article files around them take no part in it.
func TestMboxPipelineSpoolMboxForeign(t *testing.T) {
	root := t.TempDir()
	spoolWrite(t, root, "DOUG.PRO", ppMboxGroups(0, 40, ppOther))
	spoolWrite(t, root, ppAlpha+".mbox", ppMboxGroups(100, 160, ppOther)) // all foreign
	spoolWrite(t, root, "t.pp.beta.mbox", ppMboxGroups(200, 260, "t.pp.beta"))
	for n := range 40 {
		spoolWrite(t, root, fmt.Sprintf("t/pp/gamma/%d", n+1), ppText(300+n, "t.pp.gamma"))
	}
	for _, foreignFile := range []bool{false, true} {
		opts := runOptions{spool: true, foreignFile: foreignFile}
		r1, got1 := ppRun(t, []string{root}, opts, 1, true, nil, nil)
		r8, got8 := ppRun(t, []string{root}, opts, 8, true, nil, nil)
		if s1, s8 := ppSummary(r1), ppSummary(r8); s1 != s8 {
			t.Errorf("-foreign file=%t: counts differ:\n-workers 1: %s\n-workers 8: %s", foreignFile, s1, s8)
		}
		if strings.Join(got1, "\n") != strings.Join(got8, "\n") {
			t.Errorf("-foreign file=%t: articles differ", foreignFile)
		}
		wantAllForeign, wantInputErrors := 1, 1
		if foreignFile {
			wantAllForeign, wantInputErrors = 0, 0
		}
		if ppAllForeign(r8) != wantAllForeign || r8.InputErrors != wantInputErrors {
			t.Errorf("-foreign file=%t: %s, want all-foreign=%d input-errors=%d",
				foreignFile, ppSummary(r8), wantAllForeign, wantInputErrors)
		}
	}
}

// TestMboxPipelineStop:a stop in the middle of an input ends it right after the article
// that saw the stop, with -workers 8 as with -workers 1: the same counts, the articles read
// ahead are not counted, the input is not marked done, and no pipeline goroutine is left.
// The small input fits in the queue, so the reader is at its end before the stop.
func TestMboxPipelineStop(t *testing.T) {
	for _, n := range []int{ppCount, 20} {
		for _, checked := range []bool{false, true} {
			t.Run(fmt.Sprintf("articles=%d checked=%t", n, checked), func(t *testing.T) {
				const stopAt = 5
				dir := t.TempDir()
				in := miWrite(t, dir, ppAlpha+".mbox", ppMbox(n))
				closeAt := func(got int, stop chan struct{}) {
					if got == stopAt {
						close(stop)
					}
				}
				var sums [2]string
				for i, workers := range []int{1, 8} {
					res, got := ppRun(t, []string{in}, runOptions{markDone: true}, workers, checked, make(chan struct{}), closeAt)
					sums[i] = ppSummary(res)
					if !res.Stopped || res.exitCode() != 130 || res.MarkedDone != 0 || len(got) != stopAt {
						t.Errorf("-workers %d: exit=%d handed over=%d: %s", workers, res.exitCode(), len(got), sums[i])
					}
					if !miExists(in) || miExists(in+".done") {
						t.Fatalf("-workers %d: input renamed after the stop", workers)
					}
					// the reader stopped right after the article that closed the channel
					want := ppWantAlpha(n)[stopAt-1]
					last := 0
					for j := range n {
						if ppID(j) == want {
							last = j + 1
						}
					}
					if res.Total.Read != last || res.Total.Stored != stopAt {
						t.Errorf("-workers %d: read=%d stored=%d, want %d and %d", workers, res.Total.Read, res.Total.Stored, last, stopAt)
					}
				}
				if sums[0] != sums[1] {
					t.Errorf("counts differ:\n-workers 1: %s\n-workers 8: %s", sums[0], sums[1])
				}
			})
		}
	}
}

// TestMboxPipelineFirstJobHeld: the worker that takes the first article holds it until 20
// later articles are parsed (the test hooks). The submitter waits for it, so the articles
// still reach the sink in file order and the counts equal -workers 1.
func TestMboxPipelineFirstJobHeld(t *testing.T) {
	t.Cleanup(func() { pipelineHoldJob, pipelineJobParsed = nil, nil })
	in := miWrite(t, t.TempDir(), ppAlpha+".mbox", ppMbox(ppCount))
	for _, checked := range []bool{false, true} {
		r1, got1 := ppRun(t, []string{in}, runOptions{}, 1, checked, nil, nil)

		var parsed atomic.Int32
		var gaveUp atomic.Bool
		ready := make(chan struct{})
		pipelineJobParsed = func(seq int) {
			if seq > 0 && parsed.Add(1) == 20 {
				close(ready)
			}
		}
		pipelineHoldJob = func(seq int) {
			if seq != 0 {
				return
			}
			select {
			case <-ready:
			case <-time.After(testWait): // hang guard only
				gaveUp.Store(true)
			}
		}
		r8, got8 := ppRun(t, []string{in}, runOptions{}, 8, checked, nil, nil)
		pipelineHoldJob, pipelineJobParsed = nil, nil

		if gaveUp.Load() {
			t.Errorf("checked=%t: 20 later articles were not parsed while the first one was held", checked)
		}
		if s1, s8 := ppSummary(r1), ppSummary(r8); s1 != s8 {
			t.Errorf("checked=%t: counts differ:\n-workers 1: %s\n-workers 8: %s", checked, s1, s8)
		}
		if strings.Join(got1, "\n") != strings.Join(got8, "\n") {
			t.Errorf("checked=%t: articles differ:\n-workers 1:\n%s\n-workers 8:\n%s",
				checked, strings.Join(got1, "\n"), strings.Join(got8, "\n"))
		}
	}
}

// ppBlockSink is ppSink that holds the blockAt-th article handed to it until stop is closed
// and then refuses it with errStopped, as ReserveArticle does in the history admission wait.
type ppBlockSink struct {
	*ppSink
	gmu     sync.Mutex
	seen    int
	blockAt int
	entered chan struct{} // closed when the sink starts to wait
	stop    chan struct{}
}

func (s *ppBlockSink) gate() error {
	s.gmu.Lock()
	s.seen++
	n := s.seen
	s.gmu.Unlock()
	if n != s.blockAt {
		return nil
	}
	close(s.entered)
	<-s.stop
	return errStopped
}

func (s *ppBlockSink) Handle(msgid string, art func() (*models.Article, error), group string) (bool, bool, error) {
	if err := s.gate(); err != nil {
		return false, false, err
	}
	return s.ppSink.Handle(msgid, art, group)
}

func (s *ppBlockSink) beginInput() inputSink { return s }

type ppBlockCheckedSink struct{ *ppBlockSink }

func (s ppBlockCheckedSink) beginInput() inputSink { return s }

func (s ppBlockCheckedSink) checkArticle(a *models.Article) error { return s.proc.CheckBulkArticle(a) }

func (s ppBlockCheckedSink) handleChecked(msgid string, _ *models.Article, checkErr error, group string) (bool, bool, error) {
	if err := s.gate(); err != nil {
		return false, false, err
	}
	return s.take(msgid, checkErr, group)
}

// TestMboxPipelineStopInSinkWait: a stop while the sink waits (an admission wait that ends
// with errStopped) does not hang with -workers 8: the reader stops, the articles read ahead
// are dropped, the input is not marked done, the counts are those of -workers 1 and add up,
// and no pipeline goroutine is left.
func TestMboxPipelineStopInSinkWait(t *testing.T) {
	const blockAt = 30
	in := miWrite(t, t.TempDir(), ppAlpha+".mbox", ppMbox(ppCount))
	// the blockAt-th article that reaches the sink, and what the ones before it gave
	read, stored, rejected, seen := 0, 0, 0, 0
	for i := range ppCount {
		k := ppKindOf(i)
		if k != ppStored && k != ppCross && k != ppControl {
			continue
		}
		if seen++; seen == blockAt {
			read = i + 1
			break
		}
		if k == ppControl {
			rejected++
		} else {
			stored++
		}
	}
	for _, checked := range []bool{false, true} {
		var sums [2]string
		for i, workers := range []int{1, 8} {
			stop := make(chan struct{})
			bs := &ppBlockSink{ppSink: newPPSink(), blockAt: blockAt, entered: make(chan struct{}), stop: stop}
			var sink articleSink = bs
			if checked {
				sink = ppBlockCheckedSink{bs}
			}
			done := make(chan *runSummary, 1)
			go func() { done <- importInputs([]string{in}, &runOptions{markDone: true, workers: workers}, sink, stop) }()
			select {
			case <-bs.entered:
			case <-time.After(testWait):
				t.Fatalf("checked=%t -workers %d: the sink was never reached", checked, workers)
			}
			close(stop)
			var res *runSummary
			select {
			case res = <-done:
			case <-time.After(testWait):
				t.Fatalf("checked=%t -workers %d: the import still runs after the stop", checked, workers)
			}
			ppNoPipelineLeft(t)
			c := res.Total
			sums[i] = ppSummary(res)
			if !res.Stopped || res.exitCode() != 130 || res.MarkedDone != 0 || !miExists(in) || miExists(in+".done") {
				t.Errorf("checked=%t -workers %d: exit=%d, input not left as it was: %s", checked, workers, res.exitCode(), sums[i])
			}
			if c.Read != read || c.Stored != stored || c.Rejected != rejected || c.Errors != 0 {
				t.Errorf("checked=%t -workers %d: %s, want read=%d stored=%d rejected=%d", checked, workers, sums[i], read, stored, rejected)
			}
			// +1: the article the sink refused because of the stop counts nowhere else
			if c.Read != c.Stored+c.Present+c.Rejected+c.Errors+c.skippedTotal()+1 {
				t.Errorf("checked=%t -workers %d: counts do not add up: %s", checked, workers, sums[i])
			}
		}
		if sums[0] != sums[1] {
			t.Errorf("checked=%t: counts differ:\n-workers 1: %s\n-workers 8: %s", checked, sums[0], sums[1])
		}
	}
}

// ppMboxBig is ppMbox with every fourth article (i%4 == 2) over 3600 bytes of body.
func ppMboxBig(n int) string {
	big := strings.Repeat(strings.Repeat("x", 59)+"\n", 60)
	var b strings.Builder
	for i := range n {
		b.WriteString("From nobody Thu Dec  8 13:43:59 2016\n")
		b.WriteString(ppText(i, ""))
		if i%4 == 2 {
			b.WriteString(big)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// TestMboxPipelineStopAmongTooBig: the reader skips the too-big articles itself; with
// -workers 8 they are counted in their place in the file, so a stop among them (the reader
// is ahead of the sink) gives the counts of -workers 1, which add up, and so does a whole run.
func TestMboxPipelineStopAmongTooBig(t *testing.T) {
	const stopAt = 20
	in := miWrite(t, t.TempDir(), ppAlpha+".mbox", ppMboxBig(ppCount))
	opts := runOptions{markDone: true, maxArticleSize: 2000}
	closeAt := func(got int, stop chan struct{}) {
		if got == stopAt {
			close(stop)
		}
	}
	for _, checked := range []bool{false, true} {
		var stopped, whole [2]string
		for i, workers := range []int{1, 8} {
			res, got := ppRun(t, []string{in}, opts, workers, checked, make(chan struct{}), closeAt)
			c := res.Total
			stopped[i] = ppSummary(res)
			if !res.Stopped || res.MarkedDone != 0 || len(got) != stopAt || miExists(in+".done") {
				t.Errorf("checked=%t -workers %d: handed over=%d: %s", checked, workers, len(got), stopped[i])
			}
			if c.Skipped[skipTooBig] == 0 {
				t.Errorf("checked=%t -workers %d: no article skipped as too-big: %s", checked, workers, stopped[i])
			}
			if c.Read != c.Stored+c.Present+c.Rejected+c.Errors+c.skippedTotal() {
				t.Errorf("checked=%t -workers %d: counts do not add up: %s", checked, workers, stopped[i])
			}
			all, _ := ppRun(t, []string{in}, runOptions{maxArticleSize: 2000}, workers, checked, nil, nil)
			whole[i] = ppSummary(all)
			if all.Total.Read != ppCount || all.Total.Skipped[skipTooBig] != ppCount/4 {
				t.Errorf("checked=%t -workers %d: whole run: %s", checked, workers, whole[i])
			}
		}
		if stopped[0] != stopped[1] {
			t.Errorf("checked=%t: stopped counts differ:\n-workers 1: %s\n-workers 8: %s", checked, stopped[0], stopped[1])
		}
		if whole[0] != whole[1] {
			t.Errorf("checked=%t: whole-run counts differ:\n-workers 1: %s\n-workers 8: %s", checked, whole[0], whole[1])
		}
	}
}

// TestMboxPipelineHandleAfterFinish: Handle on a drained pipeline hands the article straight
// to the sink instead of waiting for a submitter that is gone.
func TestMboxPipelineHandleAfterFinish(t *testing.T) {
	s := newPPSink()
	feed := startPipeline(s, 4, nil)
	c := newCounters("handle-after-finish")
	drainPipeline(feed, c)
	ppNoPipelineLeft(t)
	art := func() (*models.Article, error) {
		return buildArticle(ppID(0), []string{
			"Path: a.example!not-for-mail", "From: Tester <tester@example.invalid>", "Newsgroups: " + ppAlpha, "Subject: s",
			"Date: Tue, 24 Jun 2003 19:30:12 +0200", "Message-ID: " + ppID(0),
		}, []string{"body"})
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := feed.Handle(ppID(0), art, ppAlpha)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil || len(s.list()) != 1 {
			t.Errorf("Handle after finish: err=%v handed over=%d", err, len(s.list()))
		}
	case <-time.After(testWait):
		t.Fatal("Handle after finish blocked")
	}
}

// TestMboxPipelineUATTooBigStop: a UAT package with records over the size limit, which the
// package reader skips itself (Package.TooBig). The sink holds an article until the stop and
// refuses it; with -workers 8 the reader is ahead by then and has read past a too-big record
// after that article. Only the too-big record before the article counts, as with -workers 1,
// and the counts add up (skipped without zstd).
func TestMboxPipelineUATTooBigStop(t *testing.T) {
	const n, blockAt = 80, 15
	old := uat.MaxMessageSize
	uat.MaxMessageSize = 2000
	t.Cleanup(func() {
		uat.MaxMessageSize = old
		pipelineJobParsed = nil
	})
	big := map[int]bool{10: true}
	// a: the record of the blockAt-th article that reaches the sink
	a, seen := -1, 0
	for i := range n {
		if k := ppKindOf(i); big[i] || (k != ppStored && k != ppCross && k != ppControl) {
			continue
		}
		if seen++; seen == blockAt {
			a = i
			break
		}
	}
	big[a+2] = true // read past by the reader of -workers 8 while the sink holds a
	seqA := a - 1   // a's place among the records handed over (record 10 is not)
	var msgs []string
	for i := range n {
		text := ppText(i, "")
		if big[i] {
			text += strings.Repeat(strings.Repeat("x", 59)+"\n", 60)
		}
		msgs = append(msgs, text)
	}
	in := uaWrite(t, t.TempDir(), ppAlpha, msgs)

	for _, checked := range []bool{false, true} {
		var sums [2]string
		for i, workers := range []int{1, 8} {
			stop := make(chan struct{})
			bs := &ppBlockSink{ppSink: newPPSink(), blockAt: blockAt, entered: make(chan struct{}), stop: stop}
			var sink articleSink = bs
			if checked {
				sink = ppBlockCheckedSink{bs}
			}
			ahead := make(chan struct{})
			var once sync.Once
			pipelineJobParsed = func(seq int) {
				if seq >= seqA+10 {
					once.Do(func() { close(ahead) })
				}
			}
			opts := &runOptions{zstd: "zstd", tmpDir: t.TempDir(), markDone: true, workers: workers}
			done := make(chan *runSummary, 1)
			go func() { done <- importInputs([]string{in}, opts, sink, stop) }()
			waits := []chan struct{}{bs.entered}
			if workers > 1 {
				waits = append(waits, ahead) // the reader went past the too-big record after a
			}
			for _, w := range waits {
				select {
				case <-w:
				case <-time.After(testWait):
					t.Fatalf("checked=%t -workers %d: the import did not get there", checked, workers)
				}
			}
			close(stop)
			var res *runSummary
			select {
			case res = <-done:
			case <-time.After(testWait):
				t.Fatalf("checked=%t -workers %d: the import still runs after the stop", checked, workers)
			}
			pipelineJobParsed = nil
			ppNoPipelineLeft(t)
			c := res.Total
			sums[i] = ppSummary(res)
			if !res.Stopped || res.MarkedDone != 0 || miExists(in+".done") {
				t.Errorf("checked=%t -workers %d: not a stopped input: %s", checked, workers, sums[i])
			}
			if c.Skipped[skipTooBig] != 1 || c.Read != a+1 {
				t.Errorf("checked=%t -workers %d: %s, want too-big=1 read=%d", checked, workers, sums[i], a+1)
			}
			// +1: the article the sink refused because of the stop counts nowhere else
			if c.Read != c.Stored+c.Present+c.Rejected+c.Errors+c.skippedTotal()+1 {
				t.Errorf("checked=%t -workers %d: counts do not add up: %s", checked, workers, sums[i])
			}
		}
		if sums[0] != sums[1] {
			t.Errorf("checked=%t: counts differ:\n-workers 1: %s\n-workers 8: %s", checked, sums[0], sums[1])
		}
	}
}

// ppPresenceSink is ppCheckedSink as a presenceSink whose groups store nothing yet; lookup,
// when set, runs in every lookupPresent call with its message-ids.
type ppPresenceSink struct {
	ppCheckedSink
	lookup func(msgids []string)
}

func (s ppPresenceSink) beginInput() inputSink { return s }

func (s ppPresenceSink) ensureGroup(string) error { return nil }

func (s ppPresenceSink) lookupPresent(_ string, msgids []string) (map[string]bool, error) {
	if s.lookup != nil {
		s.lookup(msgids)
	}
	return nil, nil
}

func (s ppPresenceSink) handlePresent(msgid string, _ *models.Article, group string, _ bool) (bool, bool, error) {
	return s.take(msgid, nil, group)
}

// ppHangGuard returns a wait for a channel that fails the test when it takes testWait.
func ppHangGuard(t *testing.T, what string) func(ch <-chan struct{}) {
	return func(ch <-chan struct{}) {
		select {
		case <-ch:
		case <-time.After(testWait):
			t.Errorf("%s: the import did not get there", what)
		}
	}
}

// TestMboxPipelineUATStopBetweenArticles: a stop between two articles of a UAT package, while
// the sink holds none: with -workers 4 the submitter drops article cut, the first one after
// the stop, because it sees the stop once the article is parsed, or once its lookup ahead is
// answered. The reader is past the too-big record after it by then. The counts are those of
// -workers 1, stopped after the same article: only the too-big records before cut count, the
// one right before it included, and nothing is parser-skipped (skipped without zstd).
func TestMboxPipelineUATStopBetweenArticles(t *testing.T) {
	const n, cut = 80, 26
	old := uat.MaxMessageSize
	uat.MaxMessageSize = 2000
	t.Cleanup(func() {
		uat.MaxMessageSize = old
		pipelineHoldJob, pipelineJobParsed = nil, nil
	})
	big := map[int]bool{10: true, cut - 1: true, cut + 1: true}
	const tooBig, seqCut = 2, cut - 2 // before cut; cut's place among the records handed over
	if ppKindOf(cut-2) != ppStored || ppKindOf(cut) != ppStored {
		t.Fatal("fixture: the articles around the stop must be stored ones")
	}
	var msgs []string
	stored := 0 // articles stored before cut
	for i := range n {
		text := ppText(i, "")
		if big[i] {
			text += strings.Repeat(strings.Repeat("x", 59)+"\n", 60)
		} else if k := ppKindOf(i); i < cut && (k == ppStored || k == ppCross) {
			stored++
		}
		msgs = append(msgs, text)
	}
	in := uaWrite(t, t.TempDir(), ppAlpha, msgs)

	for _, tc := range []struct {
		name     string
		sink     func(s *ppSink, lookup func([]string)) articleSink
		inLookup bool // the stop comes while the lookup of cut runs, else while a worker has it
	}{
		{"sink", func(s *ppSink, _ func([]string)) articleSink { return s }, false},
		{"checkedSink", func(s *ppSink, _ func([]string)) articleSink { return ppCheckedSink{s} }, false},
		{"presenceSink", func(s *ppSink, _ func([]string)) articleSink { return ppPresenceSink{ppCheckedSink{s}, nil} }, false},
		{"presenceSink in the lookup", func(s *ppSink, l func([]string)) articleSink { return ppPresenceSink{ppCheckedSink{s}, l} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sums [2]string
			for i, workers := range []int{1, 4} {
				wait := ppHangGuard(t, fmt.Sprintf("-workers %d", workers))
				stop := make(chan struct{})
				handled := make(chan struct{}) // the article before cut is in the sink
				ahead := make(chan struct{})   // the reader is past the too-big record after cut
				s := newPPSink()
				s.onHandle = func(got int) {
					if got == stored {
						if workers == 1 {
							close(stop)
						}
						close(handled)
					}
				}
				// the worker keeps cut until the article before it is in the sink, so the
				// submitter goes from that one straight to waiting for cut
				pipelineHoldJob = func(seq int) {
					if seq != seqCut {
						return
					}
					wait(handled)
					if !tc.inLookup {
						wait(ahead)
						close(stop)
					}
				}
				pipelineJobParsed = func(seq int) {
					if seq == seqCut+1 {
						close(ahead)
					}
				}
				// cut is parsed only after the lookups before it are done and the batch is not
				// full: this lookup runs because the submitter waits for the answer
				lookup := func(msgids []string) {
					if slices.Contains(msgids, ppID(cut)) {
						wait(ahead)
						close(stop)
					}
				}
				opts := &runOptions{zstd: "zstd", tmpDir: t.TempDir(), markDone: true, workers: workers}
				res := importInputs([]string{in}, opts, tc.sink(s, lookup), stop)
				ppNoPipelineLeft(t)
				c := res.Total
				sums[i] = ppSummary(res)
				if !res.Stopped || res.MarkedDone != 0 || miExists(in+".done") {
					t.Errorf("-workers %d: not a stopped input: %s", workers, sums[i])
				}
				if c.Read != cut || c.Stored != stored || c.Skipped[skipTooBig] != tooBig || c.ParserSkipped != 0 {
					t.Errorf("-workers %d: %s, want read=%d stored=%d too-big=%d parser-skipped=0", workers, sums[i], cut, stored, tooBig)
				}
				if c.Read != c.Stored+c.Present+c.Rejected+c.Errors+c.skippedTotal() {
					t.Errorf("-workers %d: counts do not add up: %s", workers, sums[i])
				}
			}
			if sums[0] != sums[1] {
				t.Errorf("counts differ:\n-workers 1: %s\n-workers 4: %s", sums[0], sums[1])
			}
		})
	}
}

// TestMboxPipelineStopParserSkips: messages the parser steps over (a line over
// mbox.MaxLineLength in the header or in the body) before and right after the article the
// stop comes at; with -workers 4 the reader is past all of them by then. Only those before it
// count, as with -workers 1, for an mbox input and for an mbox file in a spool.
func TestMboxPipelineStopParserSkips(t *testing.T) {
	t.Cleanup(func() { pipelineJobParsed = nil })
	ids := []string{"<ps1@example.invalid>", "<ps2@example.invalid>", "<ps3@example.invalid>"}
	long := syArticle("<head@example.invalid>", []string{"X-Long: " + strings.Repeat("y", mbox.MaxLineLength)}, "body") +
		syArticle("<body@example.invalid>", nil, "body\n"+strings.Repeat("z", mbox.MaxLineLength+1)+"\ntail")
	text := syArticle(ids[0], nil, "first") + long + syArticle(ids[1], nil, "stop here") + long + syArticle(ids[2], nil, "last")
	root := t.TempDir()
	spoolWrite(t, root, "SPOOL/SKIPS.MBX", text)
	for _, tc := range []struct {
		name string
		path string
		opts runOptions
	}{
		{"mbox", miWrite(t, t.TempDir(), "skips.mbox", text), runOptions{}},
		{"spool", root, runOptions{spool: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sums [2]string
			for i, workers := range []int{1, 4} {
				wait := ppHangGuard(t, fmt.Sprintf("-workers %d", workers))
				ahead := make(chan struct{})
				pipelineJobParsed = func(seq int) {
					if seq == len(ids)-1 {
						close(ahead)
					}
				}
				res, got := ppRun(t, []string{tc.path}, tc.opts, workers, true, make(chan struct{}), func(n int, stop chan struct{}) {
					if n == 2 {
						if workers > 1 {
							wait(ahead)
						}
						close(stop)
					}
				})
				sums[i] = ppSummary(res)
				// read: the two stored articles and the one whose body has the long line
				if c := res.Total; !res.Stopped || len(got) != 2 || c.Stored != 2 || c.Read != 3 || c.ParserSkipped != 2 {
					t.Errorf("-workers %d: %s, want stopped with stored=2 read=3 parser-skipped=2", workers, sums[i])
				}
			}
			if sums[0] != sums[1] {
				t.Errorf("counts differ:\n-workers 1: %s\n-workers 4: %s", sums[0], sums[1])
			}
		})
	}
}

// TestMboxPipelineUAT: a UAT package gives the same counts and articles with -workers 8 as
// with -workers 1 (skipped without zstd).
func TestMboxPipelineUAT(t *testing.T) {
	var msgs []string
	for i := range ppCount {
		msgs = append(msgs, ppText(i, ""))
	}
	in := uaWrite(t, t.TempDir(), ppAlpha, msgs)
	opts := runOptions{zstd: "zstd", tmpDir: t.TempDir()}
	r1, got1 := ppRun(t, []string{in}, opts, 1, true, nil, nil)
	r8, got8 := ppRun(t, []string{in}, opts, 8, true, nil, nil)
	if s1, s8 := ppSummary(r1), ppSummary(r8); s1 != s8 {
		t.Errorf("counts differ:\n-workers 1: %s\n-workers 8: %s", s1, s8)
	}
	if r1.Total.Read != ppCount || r1.Total.Stored == 0 {
		t.Errorf("-workers 1: %s", ppSummary(r1))
	}
	if strings.Join(got1, "\n") != strings.Join(got8, "\n") {
		t.Errorf("articles differ:\n-workers 1:\n%s\n-workers 8:\n%s", strings.Join(got1, "\n"), strings.Join(got8, "\n"))
	}
}

// TestMboxPipelineWorkersFlag: -workers outside 1-64 is a command-line error.
func TestMboxPipelineWorkersFlag(t *testing.T) {
	for _, v := range []string{"0", "65", "-1"} {
		if code, _ := miRun(t, "-workers", v, "x.mbox"); code != 2 {
			t.Errorf("-workers %s: exit %d, want 2", v, code)
		}
	}
}

// ppGroupArticles returns the message-ids of the articles of group, sorted, and checks that
// the article numbers are 1..n without a gap.
func ppGroupArticles(t *testing.T, db *database.Database, group string) []string {
	t.Helper()
	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", group, err)
	}
	defer g.Return()
	rows, err := database.RetryableQuery(g.DB, "SELECT article_num, message_id FROM articles ORDER BY article_num")
	if err != nil {
		t.Fatalf("articles of %s: %v", group, err)
	}
	defer func() { _ = rows.Close() }()
	var list []string
	for rows.Next() {
		var num int64
		var id string
		if err := rows.Scan(&num, &id); err != nil {
			t.Fatalf("articles of %s: %v", group, err)
		}
		if num != int64(len(list)+1) {
			t.Errorf("%s: article number %d at position %d", group, num, len(list)+1)
		}
		list = append(list, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("articles of %s: %v", group, err)
	}
	sort.Strings(list)
	return list
}

// TestMboxPipelineDatabase: an mbox.gz and a .tar.gz spool imported into a real database
// with -workers 1 and with -workers 8 store the same articles in every group, numbered
// without a gap. The numbers within a group are not compared: the processor hands every
// article to a capture goroutine of its own (processArticle), so the batch writer may number
// them in another order than they were handed over, with -workers 1 as well; the hand-over
// order itself is TestMboxPipelineFileOrder's.
func TestMboxPipelineDatabase(t *testing.T) {
	miNeedDB(t)
	miSetup(t)
	dir := t.TempDir()
	mboxGz := ppGzip(t, dir, ppAlpha+".mbox.gz", ppMbox(ppCount))
	var members []tgzEntry
	const dirs, perDir = 3, 40
	for d := range dirs {
		for n := range perDir {
			name := fmt.Sprintf("pp/d%02d/.art%d", d, n+1)
			members = append(members, tgzEntry{name: name, body: ppSpoolText(d, n)})
		}
	}
	tgz := filepath.Join(dir, "t.pp.tar.gz")
	if err := os.WriteFile(tgz, tgzBuild(t, members), 0o644); err != nil {
		t.Fatal(err)
	}
	groups := []string{ppAlpha}
	for d := range dirs {
		groups = append(groups, ppDirGroup(d))
	}

	lists := make([]map[string][]string, 2)
	for i, workers := range []string{"1", "8"} {
		data := filepath.Join(t.TempDir(), "data")
		code, sum := miRun(t, "-data", data, "-workers", workers, "-mark-done=false", mboxGz, tgz)
		if code != 0 || sum == nil || sum.Inputs != 2 {
			t.Fatalf("-workers %s: exit %d summary %+v", workers, code, sum)
		}
		lists[i] = map[string][]string{}
		miWithDB(t, data, func(db *database.Database) {
			for _, g := range groups {
				lists[i][g] = ppGroupArticles(t, db, g)
			}
		})
	}
	for _, g := range groups {
		if a, b := strings.Join(lists[0][g], "\n"), strings.Join(lists[1][g], "\n"); a != b || a == "" {
			t.Errorf("group %s: -workers 1:\n%s\n-workers 8:\n%s", g, a, b)
		}
	}
	want := ppWantAlpha(ppCount)
	sort.Strings(want)
	if got := lists[1][ppAlpha]; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s holds:\n%s\nwant:\n%s", ppAlpha, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMboxPipelineCleanfeedBeforeGroupCreation(t *testing.T) {
	miNeedDB(t)
	miSetup(t)
	dir := t.TempDir()
	data := filepath.Join(dir, "db")
	miWithDB(t, data, func(db *database.Database) {
		if err := db.SetConfigBool(config.CleanfeedImporter, true); err != nil {
			t.Fatal(err)
		}
	})
	mbox := strings.ReplaceAll(ppMboxGroups(1, 3, ppAlpha), "\nSubject:", "\nContent-Type: application/octet-stream\nSubject:")
	path := ppGzip(t, dir, ppAlpha+".mbox.gz", mbox)
	code, summary := miRun(t, "-data", data, "-workers", "2", "-mark-done=false", path)
	if code != 0 || summary == nil || summary.Total.Filtered == 0 || summary.Total.Stored != 0 {
		t.Fatalf("exit %d summary %+v", code, summary)
	}
	miWithDB(t, data, func(db *database.Database) {
		if group, err := db.GetNewsgroupByName(ppAlpha); group != nil || err == nil {
			t.Fatalf("filter created %s", ppAlpha)
		}
	})
}
