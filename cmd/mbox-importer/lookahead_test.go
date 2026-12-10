package main

// Tests of the presence lookups ahead (pipeline.go, presenceSink): the "already in the
// group?" lookups run in batches on the lookup goroutines, several at once, while the
// submitter keeps handing the articles over in file order.

import (
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/processor"
)

// lhSink is a presenceSink over an in-memory group store: stored holds "group msgid" of the
// articles a group stores. An article handed over that is not stored yet is stored at once,
// as if committed at once: the most a lookup without batches could see.
type lhSink struct {
	proc *processor.Processor

	mu          sync.Mutex
	stored      map[string]bool
	got         []string // "msgid group stored|present", in the order handed over
	ensured     []string // groups in the order ensureGroup / handleChecked first created them
	ensuredSet  map[string]bool
	live        int // lookups handleChecked ran itself
	calls       int // lookupPresent calls
	inFlight    int
	maxInFlight int
	failEvery   int // every failEvery-th lookupPresent call fails (0: none)
	// onLookup runs in lookupPresent, outside mu, with the number of the call; an error it
	// returns fails the call
	onLookup func(call int) error
}

func newLHSink(stored ...string) *lhSink {
	s := &lhSink{proc: &processor.Processor{}, stored: make(map[string]bool), ensuredSet: make(map[string]bool)}
	for _, k := range stored {
		s.stored[k] = true
	}
	return s
}

func (s *lhSink) beginInput() inputSink { return s }

func (s *lhSink) endInput(time.Duration) error { return nil }

func (s *lhSink) Handle(msgid string, art func() (*models.Article, error), group string) (bool, bool, error) {
	a, err := art()
	if err != nil {
		return false, false, fmt.Errorf("%w: %v", errRejected, err)
	}
	return s.handleChecked(msgid, a, s.checkArticle(a), group)
}

func (s *lhSink) checkArticle(a *models.Article) error { return s.proc.CheckBulkArticle(a) }

func (s *lhSink) handleChecked(msgid string, _ *models.Article, checkErr error, group string) (bool, bool, error) {
	if checkErr != nil {
		return false, false, fmt.Errorf("%w: %v", errRejected, checkErr)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked(group)
	s.live++
	return s.takeLocked(msgid, group, s.stored[group+" "+msgid])
}

func (s *lhSink) ensureGroup(group string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked(group)
	return nil
}

func (s *lhSink) ensureLocked(group string) {
	if !s.ensuredSet[group] {
		s.ensuredSet[group] = true
		s.ensured = append(s.ensured, group)
	}
}

func (s *lhSink) lookupPresent(group string, msgids []string) (map[string]bool, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.inFlight++
	s.maxInFlight = max(s.maxInFlight, s.inFlight)
	fail := s.failEvery > 0 && call%s.failEvery == 0
	s.mu.Unlock()
	var err error
	if s.onLookup != nil {
		err = s.onLookup(call)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight--
	if !s.ensuredSet[group] {
		return nil, fmt.Errorf("lookup in group %s before ensureGroup", group)
	}
	if err != nil {
		return nil, err
	}
	if fail {
		return nil, errors.New("lookup failed on purpose")
	}
	present := make(map[string]bool)
	for _, id := range msgids {
		if s.stored[group+" "+id] {
			present[id] = true
		}
	}
	return present, nil
}

func (s *lhSink) handlePresent(msgid string, _ *models.Article, group string, found bool) (bool, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ensuredSet[group] {
		return false, false, fmt.Errorf("article of group %s handed over before ensureGroup", group)
	}
	return s.takeLocked(msgid, group, found)
}

func (s *lhSink) takeLocked(msgid, group string, found bool) (bool, bool, error) {
	if found {
		s.got = append(s.got, msgid+" "+group+" present")
		return false, true, nil
	}
	s.stored[group+" "+msgid] = true
	s.got = append(s.got, msgid+" "+group+" stored")
	return true, false, nil
}

func (s *lhSink) snapshot() (got, ensured []string, live, calls, maxInFlight int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got...), append([]string(nil), s.ensured...), s.live, s.calls, s.maxInFlight
}

// lhOrder is the article order of the main fixture: articles 0..n-1, with copies of four
// earlier articles of kind ppStored put in: right after the original (8), a few articles
// later (44 after 60, in the same batch), far later (100 after 700) and one the group stores
// before the import (10 after 12, see lhPresent).
func lhOrder(t *testing.T, n int) (order []int, dups int) {
	t.Helper()
	after := map[int]int{8: 8, 60: 44, 700: 100, 12: 10}
	for _, d := range after {
		if ppKindOf(d) != ppStored {
			t.Fatalf("fixture: article %d must be of kind ppStored", d)
		}
	}
	for i := range n {
		order = append(order, i)
		if d, ok := after[i]; ok && i < n {
			order = append(order, d)
			dups++
		}
	}
	return order, dups
}

// lhPresent reports whether ppAlpha stores article i before the import: three of four.
func lhPresent(i int) bool { return i%4 != 0 }

// lhMbox is an mbox of the fixture articles in order.
func lhMbox(order []int) string {
	var b strings.Builder
	for _, i := range order {
		b.WriteString("From nobody Thu Dec  8 13:43:59 2016\n")
		b.WriteString(ppText(i, ""))
		b.WriteString("\n")
	}
	return b.String()
}

// lhSeed is the stored set of the main fixture: ppAlpha stores lhPresent articles.
func lhSeed(n int) []string {
	var keys []string
	for i := range n {
		if lhPresent(i) {
			keys = append(keys, ppAlpha+" "+ppID(i))
		}
	}
	return keys
}

// lhRun imports inputs through s with workers and returns the summary.
func lhRun(t *testing.T, inputs []string, opts runOptions, workers int, s *lhSink, stop chan struct{}) *runSummary {
	t.Helper()
	opts.workers = workers
	done := make(chan *runSummary, 1)
	go func() { done <- importInputs(inputs, &opts, s, stop) }()
	select {
	case res := <-done:
		ppNoPipelineLeft(t)
		return res
	case <-time.After(testWait):
		t.Fatalf("-workers %d: the import did not return within %v", workers, testWait)
		return nil
	}
}

// TestMboxLookAheadSameResult: with most articles already stored and copies of the same
// message-id in the input, -workers 8 (lookups ahead in batches) gives the same counts, hands
// the same articles over in the same order with the same answer, and creates the groups in
// the same order as -workers 1 (one lookup per article); with lookups that fail now and then
// as well (those articles are looked up on their own). The submitter looks up on its own
// only the articles whose lookup failed and the later copies of articles it stored.
func TestMboxLookAheadSameResult(t *testing.T) {
	const n = 1000
	order, dups := lhOrder(t, n)
	in := miWrite(t, t.TempDir(), ppAlpha+".mbox", lhMbox(order))
	for _, failEvery := range []int{0, 3} {
		t.Run(fmt.Sprintf("fail-every=%d", failEvery), func(t *testing.T) {
			s1 := newLHSink(lhSeed(n)...)
			r1 := lhRun(t, []string{in}, runOptions{}, 1, s1, nil)
			s8 := newLHSink(lhSeed(n)...)
			s8.failEvery = failEvery
			r8 := lhRun(t, []string{in}, runOptions{}, 8, s8, nil)

			got1, ens1, _, calls1, _ := s1.snapshot()
			got8, ens8, live8, calls8, _ := s8.snapshot()
			if a, b := ppSummary(r1), ppSummary(r8); a != b {
				t.Errorf("counts differ:\n-workers 1: %s\n-workers 8: %s", a, b)
			}
			if strings.Join(got1, "\n") != strings.Join(got8, "\n") {
				t.Errorf("articles or answers differ:\n-workers 1:\n%s\n-workers 8:\n%s", strings.Join(got1, "\n"), strings.Join(got8, "\n"))
			}
			if strings.Join(ens1, ",") != strings.Join(ens8, ",") {
				t.Errorf("groups created in another order: -workers 1 %v, -workers 8 %v", ens1, ens8)
			}
			c := r8.Total
			if c.Read != len(order) || c.Present <= c.Stored || c.Rejected == 0 || c.skippedTotal() == 0 {
				t.Errorf("fixture does not mix outcomes with most articles present: %s", ppSummary(r8))
			}
			// every copy of an article finds the first one stored
			for _, id := range []string{ppID(8), ppID(44), ppID(100), ppID(10)} {
				var answers []string
				for _, g := range got8 {
					if strings.HasPrefix(g, id+" ") {
						answers = append(answers, strings.TrimPrefix(g, id+" "+ppAlpha+" "))
					}
				}
				want := "stored,present"
				if id == ppID(10) {
					want = "present,present"
				}
				if strings.Join(answers, ",") != want {
					t.Errorf("%s: answers %v, want %s", id, answers, want)
				}
			}
			if calls1 != 0 {
				t.Errorf("-workers 1 used %d lookups ahead", calls1)
			}
			if calls8 == 0 {
				t.Fatal("-workers 8 looked nothing up ahead")
			}
			if failEvery == 0 && live8 > dups {
				t.Errorf("-workers 8: %d lookups on the submitter, want at most %d (the later copies)", live8, dups)
			}
			if failEvery > 0 && live8 <= dups {
				t.Errorf("-workers 8: %d lookups on the submitter, want more than %d after failed lookups", live8, dups)
			}
		})
	}
}

// TestMboxLookAheadSpoolGroups: a spool of 30 directories (one group each) imported with
// -workers 8 hands every article to its own directory's group in file order, with the same
// answers and the groups created in the same order as -workers 1.
func TestMboxLookAheadSpoolGroups(t *testing.T) {
	root := t.TempDir()
	const dirs, perDir = 30, 40
	var seed []string
	for d := range dirs {
		for n := range perDir {
			spoolWrite(t, root, fmt.Sprintf("t/pp/d%02d/%d", d, n+1), ppSpoolText(d, n))
			if n%3 != 0 {
				seed = append(seed, ppDirGroup(d)+" "+ppSpoolID(d, n))
			}
		}
	}
	s1, s8 := newLHSink(seed...), newLHSink(seed...)
	r1 := lhRun(t, []string{root}, runOptions{spool: true}, 1, s1, nil)
	r8 := lhRun(t, []string{root}, runOptions{spool: true}, 8, s8, nil)
	got1, ens1, _, _, _ := s1.snapshot()
	got8, ens8, _, calls8, _ := s8.snapshot()
	if a, b := ppSummary(r1), ppSummary(r8); a != b {
		t.Errorf("counts differ:\n-workers 1: %s\n-workers 8: %s", a, b)
	}
	if strings.Join(got1, "\n") != strings.Join(got8, "\n") {
		t.Errorf("articles or answers differ:\n-workers 1:\n%s\n-workers 8:\n%s", strings.Join(got1, "\n"), strings.Join(got8, "\n"))
	}
	if strings.Join(ens1, ",") != strings.Join(ens8, ",") || len(ens8) != dirs {
		t.Errorf("groups: -workers 1 %v, -workers 8 %v, want the %d directory groups in the same order", ens1, ens8, dirs)
	}
	if calls8 == 0 || r8.Total.Present == 0 || r8.Total.Stored == 0 {
		t.Errorf("calls=%d %s: want lookups ahead, present and stored articles", calls8, ppSummary(r8))
	}
}

// TestMboxLookAheadParallel: the lookups ahead run at the same time: the first lookup waits
// until a second one has started (it would wait for the hang guard if the lookups ran one
// after the other), and the result is still that of -workers 1.
func TestMboxLookAheadParallel(t *testing.T) {
	const n = 1000
	order, _ := lhOrder(t, n)
	in := miWrite(t, t.TempDir(), ppAlpha+".mbox", lhMbox(order))
	s1 := newLHSink(lhSeed(n)...)
	r1 := lhRun(t, []string{in}, runOptions{}, 1, s1, nil)

	s8 := newLHSink(lhSeed(n)...)
	second := make(chan struct{})
	var once sync.Once
	var gaveUp atomic.Bool
	s8.onLookup = func(call int) error {
		if call >= 2 {
			once.Do(func() { close(second) })
			return nil
		}
		select {
		case <-second:
		case <-time.After(testWait): // hang guard only
			gaveUp.Store(true)
		}
		return nil
	}
	r8 := lhRun(t, []string{in}, runOptions{}, 8, s8, nil)
	got1, _, _, _, _ := s1.snapshot()
	got8, _, _, calls, maxInFlight := s8.snapshot()
	if gaveUp.Load() || maxInFlight < 2 {
		t.Errorf("no second lookup ran while the first one waited (calls=%d max in flight=%d)", calls, maxInFlight)
	}
	if a, b := ppSummary(r1), ppSummary(r8); a != b {
		t.Errorf("counts differ:\n-workers 1: %s\n-workers 8: %s", a, b)
	}
	if strings.Join(got1, "\n") != strings.Join(got8, "\n") {
		t.Error("articles or answers differ between -workers 1 and 8")
	}
}

// TestMboxLookAheadStop: a stop while a lookup ahead runs (it waits for the stop, then fails
// with errStopped, as retryGroupDB does) ends the import without a hang: no article after
// the stop is handed over, the counts add up (the articles read ahead are not counted), the
// input is not marked done and no pipeline goroutine is left.
func TestMboxLookAheadStop(t *testing.T) {
	const n = 1000
	order, _ := lhOrder(t, n)
	in := miWrite(t, t.TempDir(), ppAlpha+".mbox", lhMbox(order))
	stop := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	s := newLHSink(lhSeed(n)...)
	s.onLookup = func(int) error {
		once.Do(func() { close(entered) })
		<-stop
		return errStopped
	}
	done := make(chan *runSummary, 1)
	go func() { done <- importInputs([]string{in}, &runOptions{markDone: true, workers: 8}, s, stop) }()
	select {
	case <-entered:
	case <-time.After(testWait):
		t.Fatal("no lookup ahead started")
	}
	close(stop)
	var res *runSummary
	select {
	case res = <-done:
	case <-time.After(testWait):
		t.Fatal("the import still runs after the stop")
	}
	ppNoPipelineLeft(t)
	got, _, _, _, _ := s.snapshot()
	c := res.Total
	if !res.Stopped || res.exitCode() != 130 || res.MarkedDone != 0 || !miExists(in) || miExists(in+".done") {
		t.Errorf("exit=%d, input not left as it was: %s", res.exitCode(), ppSummary(res))
	}
	if c.Read != c.Stored+c.Present+c.Rejected+c.Errors+c.skippedTotal() {
		t.Errorf("counts do not add up: %s", ppSummary(res))
	}
	if c.Stored+c.Present != len(got) || c.Read >= len(order) {
		t.Errorf("handed over %d, %s: want stored+present handed over and the input cut", len(got), ppSummary(res))
	}
}

// lhGroupIDs returns the message-ids group stores, sorted.
func lhGroupIDs(t *testing.T, db *database.Database, group string) []string {
	t.Helper()
	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", group, err)
	}
	defer g.Return()
	rows, err := database.RetryableQuery(g.DB, "SELECT message_id FROM articles")
	if err != nil {
		t.Fatalf("query %s: %v", group, err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan %s: %v", group, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows %s: %v", group, err)
	}
	sort.Strings(ids)
	return ids
}

// TestMboxCmdLookAheadReimport: a real import into two groups, then an input that holds every
// article of the first one again, a copy of one of them, and the rest: -workers 4 (lookups
// ahead in batches against the group databases) gives the same counts and stores the same
// articles in each group as -workers 1, and neither stores an article twice.
func TestMboxCmdLookAheadReimport(t *testing.T) {
	miNeedDB(t)
	miSetup(t)
	const n = 300
	const alpha, beta = "t.lh.alpha", "t.lh.beta"
	id := func(i int) string { return fmt.Sprintf("<lh-%d@lookahead.test.invalid>", i) }
	group := func(i int) string {
		if i%2 == 0 {
			return alpha
		}
		return beta
	}
	var first, second strings.Builder
	want := map[string][]string{}
	for i := range n {
		art := miArticle(id(i), group(i), fmt.Sprintf("article %d", i))
		if i%4 != 0 {
			first.WriteString(art)
		}
		second.WriteString(art)
		if i == 100 {
			second.WriteString(miArticle(id(1), group(1), "article 1")) // a copy of a stored one
		}
		want[group(i)] = append(want[group(i)], id(i))
	}
	for _, g := range want {
		sort.Strings(g)
	}
	var sums [2]string
	for k, workers := range []string{"1", "4"} {
		data := filepath.Join(t.TempDir(), "data")
		dir := t.TempDir()
		a := miWrite(t, dir, "a.mbox", first.String())
		code, sum := miRun(t, "-data", data, "-workers", workers, a)
		if code != 0 {
			t.Fatalf("-workers %s: first run: exit %d", workers, code)
		}
		miCheck(t, sum, n*3/4, n*3/4, 0, 0, 0, "-")
		b := miWrite(t, dir, "b.mbox", second.String())
		code, sum = miRun(t, "-data", data, "-workers", workers, b)
		if code != 0 {
			t.Fatalf("-workers %s: second run: exit %d", workers, code)
		}
		miCheck(t, sum, n+1, n/4, n*3/4+1, 0, 0, "-")
		c := sum.Total
		sums[k] = fmt.Sprintf("read=%d stored=%d present=%d rejected=%d errors=%d skipped=%s", c.Read, c.Stored, c.Present, c.Rejected, c.Errors, c.skippedDetail())
		miWithDB(t, data, func(db *database.Database) {
			for g, wantIDs := range want {
				if got := lhGroupIDs(t, db, g); strings.Join(got, ",") != strings.Join(wantIDs, ",") {
					t.Errorf("-workers %s: group %s stores %d articles, want %d:\ngot  %v\nwant %v", workers, g, len(got), len(wantIDs), got, wantIDs)
				}
			}
		})
	}
	if sums[0] != sums[1] {
		t.Errorf("counts differ:\n-workers 1: %s\n-workers 4: %s", sums[0], sums[1])
	}
}

// lhBigText is article i of the main fixture with about 16 KiB more body.
func lhBigText(i int) string {
	return ppText(i, "") + strings.Repeat(fmt.Sprintf("padding line of article %d, filled up to make it large .......\n", i), 256)
}

// TestMboxLookAheadByteBound: with large articles the look-ahead stops at the byte bound
// (aheadByteLimit, lowered here), not at its job count. The first lookup waits until the
// submitter holds the bound, so the reader runs as far ahead as it may; the bytes held never
// go past the bound by more than one article, and the import ends with the result of
// -workers 1.
func TestMboxLookAheadByteBound(t *testing.T) {
	const n = 300
	var mbox strings.Builder
	largest := 0
	for i := range n {
		text := lhBigText(i)
		largest = max(largest, len(text))
		mbox.WriteString("From nobody Thu Dec  8 13:43:59 2016\n")
		mbox.WriteString(text)
		mbox.WriteString("\n")
	}
	in := miWrite(t, t.TempDir(), ppAlpha+".mbox", mbox.String())
	const limit = 8 * 16 << 10 // eight articles, far below the job count of the look-ahead
	oldLimit := aheadByteLimit
	aheadByteLimit = limit
	t.Cleanup(func() { aheadByteLimit, pipelineAheadHeld = oldLimit, nil })

	s1 := newLHSink(lhSeed(n)...)
	r1 := lhRun(t, []string{in}, runOptions{}, 1, s1, nil)

	var peak atomic.Int64
	full := make(chan struct{})
	var fullOnce sync.Once
	pipelineAheadHeld = func(held int) { // the submitter calls it: one goroutine
		if int64(held) > peak.Load() {
			peak.Store(int64(held))
		}
		if held >= limit {
			fullOnce.Do(func() { close(full) })
		}
	}
	var gaveUp atomic.Bool
	s8 := newLHSink(lhSeed(n)...)
	s8.onLookup = func(call int) error {
		if call == 1 {
			select {
			case <-full:
			case <-time.After(testWait): // hang guard only
				gaveUp.Store(true)
			}
		}
		return nil
	}
	r8 := lhRun(t, []string{in}, runOptions{}, 8, s8, nil)
	pipelineAheadHeld = nil

	if gaveUp.Load() {
		t.Errorf("the submitter never held %d bytes while the first lookup waited (peak %d)", limit, peak.Load())
	}
	if p := peak.Load(); p < limit || p > int64(limit+largest) {
		t.Errorf("peak bytes held %d, want between the bound %d and the bound plus one article (%d)", p, limit, limit+largest)
	}
	got1, _, _, _, _ := s1.snapshot()
	got8, _, _, calls, _ := s8.snapshot()
	if a, b := ppSummary(r1), ppSummary(r8); a != b {
		t.Errorf("counts differ:\n-workers 1: %s\n-workers 8: %s", a, b)
	}
	if strings.Join(got1, "\n") != strings.Join(got8, "\n") {
		t.Error("articles or answers differ between -workers 1 and 8")
	}
	if calls == 0 || r8.Total.Read != n || r8.Total.Present == 0 {
		t.Errorf("calls=%d %s: want lookups ahead and every article read", calls, ppSummary(r8))
	}
}

// TestMboxCmdLookAheadConvertPageSize: -convert-pagesize with -workers 4 converts every group
// database the run opens, also with the lookups ahead running in several groups at once: the
// submitter opens each new group's database itself, one after the other (only one VACUUM runs
// at a time; a group opened while another converts would stay unconverted for the run).
func TestMboxCmdLookAheadConvertPageSize(t *testing.T) {
	miNeedDB(t)
	miSetup(t)
	const groups = 8
	data := filepath.Join(t.TempDir(), "data")
	name := func(g int) string { return fmt.Sprintf("t.lh.conv%d", g) }
	var first, second strings.Builder
	for g := range groups {
		first.WriteString(miArticle(fmt.Sprintf("<lh-conv-a%d@lookahead.test.invalid>", g), name(g), "first"))
	}
	for k := range 3 { // the groups take turns, so their batches go out together
		for g := range groups {
			second.WriteString(miArticle(fmt.Sprintf("<lh-conv-b%d-%d@lookahead.test.invalid>", g, k), name(g), "second"))
		}
	}
	oldPS := psOther(database.DefaultSQLitePageSize)
	dir := t.TempDir()
	in1 := miWrite(t, dir, "a.mbox", first.String())
	if code, _ := miRun(t, "-data", data, "-sqlite-page-size", fmt.Sprint(oldPS), in1); code != 0 {
		t.Fatalf("first run: exit %d", code)
	}
	for g := range groups {
		if ps := psPageSize(t, database.GroupDBFile(data, name(g))); ps != oldPS {
			t.Fatalf("first run: group %s has page size %d, want %d", name(g), ps, oldPS)
		}
	}
	in2 := miWrite(t, dir, "b.mbox", second.String())
	code, sum := miRun(t, "-data", data, "-convert-pagesize", "-convert-pagesize-min-mb", "0", "-workers", "4", in2)
	if code != 0 {
		t.Fatalf("second run: exit %d", code)
	}
	miCheck(t, sum, 3*groups, 3*groups, 0, 0, 0, "-")
	for g := range groups {
		if ps := psPageSize(t, database.GroupDBFile(data, name(g))); ps != database.DefaultSQLitePageSize {
			t.Errorf("group %s has page size %d after -convert-pagesize -workers 4, want %d", name(g), ps, database.DefaultSQLitePageSize)
		}
	}
}
