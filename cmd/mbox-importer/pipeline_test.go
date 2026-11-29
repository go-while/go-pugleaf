package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/processor"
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

// ppNoPipelineLeft fails the test when a pipeline goroutine is still running. finish waits
// for all of them, so they are gone once the import returned; the poll only bounds a hang.
func ppNoPipelineLeft(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if !bytes.Contains(buf[:n], []byte("(*pipeline).run")) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pipeline goroutines still running:\n%s", buf[:n])
		}
		time.Sleep(time.Millisecond)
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
