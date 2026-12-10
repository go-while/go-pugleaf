package processor

// fetcher-empty-gap: a provider whose group has a gap of at least one range (-max-batch
// numbers) without articles: 1-5, nothing in 6-2000, then 2001-2010 (an archive with numbering
// gaps, expired or cancelled ranges). DownloadArticles moved the progress only when a range
// queued something or found a duplicate, and a first-ask 423 was an error, so the range
// 1001-2000 was asked again on every run and the group never got past 1000.
//
// Now a range whose listing is complete (every XHDR request answered up to its terminator or
// with a 423, none above the group's Last) and that dropped no reply line is done: its numbers
// without a record are absent, and the progress moves past it. Everything else keeps the
// progress where it was: a failed or timed-out listing, a reply with lines that were dropped
// (malformed, out of the range), a 423 with stray lines behind it, a range above the group's
// Last, a continuation limit (only the covered prefix), a run stopped by hung articles.
//
// The provider is dlFake (proc_DLArt_fake_srv_test.go) on 127.0.0.1:0. No wall-clock
// assertion: testWait (PUGLEAF_TEST_DEADLINE) is only a hang guard; the read timeouts below
// are configuration, not measured.

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

const (
	gapFirstEnd = 5    // the last article before the gap
	gapLastHole = 2000 // the last number of the gap
	gapHigh     = 2010 // the group's Last
)

// gapStore returns a store whose only group has the articles 1-5 and 2001-2010; 6-2000 is a
// gap (holes of a generated group: GROUP reports 1-2010, XHDR lists nothing there).
func gapStore(group string) *fakeserver.Store {
	st := fakeserver.NewStore()
	st.AddGenerated(group, "group with a numbering gap", fakeserver.Generator{
		Low:  1,
		High: gapHigh,
		Article: func(g string, n int64) (fakeserver.Article, bool) {
			if n > gapFirstEnd && n <= gapLastHole {
				return fakeserver.Article{}, false
			}
			return dlFakeArticle(g, n)
		},
	})
	return st
}

// gapFetch runs the ranges the fetcher gives the group with -max-batch 1000 and
// -fetch-articles-per-group unset, one range per run: from the stored progress + 1, at most
// 1000 numbers, up to the group's Last. It returns the progress after every run.
func gapFetch(e *dlFakeEnv, runs int) []int64 {
	e.t.Helper()
	var seq []int64
	for range runs {
		start := e.progress() + 1
		if start > gapHigh {
			break
		}
		end := min(start+999, gapHigh)
		if err := e.run(start, end); err != nil {
			e.t.Logf("run %d-%d: %v", start, end, err)
		}
		seq = append(seq, e.progress())
	}
	return seq
}

// wantStoredNums fails unless the group database holds exactly the articles nums, each once.
func (e *dlFakeEnv) wantStoredNums(nums []int64) {
	e.t.Helper()
	got := e.stored()
	if len(got) != len(nums) {
		e.t.Fatalf("%d articles stored, want %d (%v)", len(got), len(nums), nums)
	}
	for _, n := range nums {
		if c := got[dlFakeMsgID(e.group, n)]; c != 1 {
			e.t.Fatalf("article %d stored %d times, want 1", n, c)
		}
	}
}

// gapArticles is 1-5 and 2001-2010.
func gapArticles() []int64 {
	var nums []int64
	for n := int64(1); n <= gapHigh; n++ {
		if n <= gapFirstEnd || n > gapLastHole {
			nums = append(nums, n)
		}
	}
	return nums
}

// The gap is passed: the range 1001-2000 is listed completely with nothing in it, so the
// progress moves to 2000 and the next run fetches 2001-2010. Before, every run after the
// first stayed at 1000 (an empty 221 kept the progress, a first-ask 423 was an error).
func TestDLArtEmptyGapPassed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		empty423 bool
	}{
		{"empty-221", false},
		{"423", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := dlFakeNewGroup()
			f := &dlFake{st: gapStore(group), high: gapHigh, xhdrEmpty423: tc.empty423}
			e := dlFakeSetup(t, group, f, nil)

			seq := gapFetch(e, 4)
			if want := []int64{1000, 2000, gapHigh}; !slices.Equal(seq, want) {
				t.Fatalf("progress after each run %v, want %v (the gap must not hold the group)", seq, want)
			}
			e.wantStoredNums(gapArticles())
			if n := f.articles.Load(); n != int64(len(gapArticles())) {
				t.Errorf("%d ARTICLE commands, want %d", n, len(gapArticles()))
			}
		})
	}
}

// A range whose listed articles are all stored already (duplicates, nothing queued) is done
// too: the progress moves past it (before, that depended on whether the duplicates were
// counted before the feeder's release arrived).
func TestDLArtAllDuplicatesRangePassed(t *testing.T) {
	const high = 10
	group := dlFakeNewGroup()
	f := &dlFake{high: high}
	e := dlFakeSetup(t, group, f, nil)
	if err := e.run(1, high); err != nil {
		t.Fatalf("first run: %v", err)
	}
	e.wantProgress(high)
	if err := e.pdb.UpdateProgress(dlFakeProvider, group, 0); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := e.run(1, high); err != nil {
			t.Fatalf("run %d over stored articles: %v", i+2, err)
		}
		e.wantProgress(high)
		if err := e.pdb.UpdateProgress(dlFakeProvider, group, 0); err != nil {
			t.Fatal(err)
		}
	}
	e.wantStoredRange(1, high)
	if n := f.articles.Load(); n != high {
		t.Errorf("%d ARTICLE commands, want %d (stored articles are not fetched again)", n, high)
	}
}

// The gap range with a listing that does not show it empty: the progress stays at 1000 and
// nothing is stored. Run after run the same range is asked again, as it should be.
func TestDLArtEmptyGapUnprovenKeepsProgress(t *testing.T) {
	const gapArgs = "message-id 1001-2000"
	for _, tc := range []struct {
		name    string
		reply   []string // the XHDR reply for 1001-2000; nil: the store's
		high    int64    // > 0: GROUP reports this Last
		tune    func(*nntp.BackendConfig)
		wantErr error // nil: any error; errNone: no error
	}{
		{name: "xhdr-error", reply: []string{"503 overview database trouble"}},
		{name: "xhdr-timeout", reply: []string{"221 message-id fields follow"}, // no terminator, then silence
			tune: func(cfg *nntp.BackendConfig) { cfg.ReadTimeout = time.Second }},
		{name: "malformed-line", reply: []string{"221 message-id fields follow", "abc <bad@gap.invalid>", "."}, wantErr: errNone},
		{name: "out-of-range-line", reply: []string{"221 message-id fields follow", "5 <out@gap.invalid>", "."}, wantErr: errNone},
		{name: "zero-number-line", reply: []string{"221 message-id fields follow", "0 <zero@gap.invalid>", "."}, wantErr: errNone},
		{name: "423-stray-lines", reply: []string{"423 No articles in that range", "221 <stray@gap.invalid>", "."}, wantErr: nntp.ErrStrayReply},
		{name: "above-group-last", high: 1500, wantErr: nntp.ErrOutOfRange},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := dlFakeNewGroup()
			f := &dlFake{st: gapStore(group), high: gapHigh}
			if tc.reply != nil {
				f.xhdrReply = map[string][]string{gapArgs: tc.reply}
			}
			if tc.high > 0 {
				f.groupNumbers = func(conn int, g fakeserver.Group) fakeserver.Group {
					g.High = tc.high
					return g
				}
			}
			e := dlFakeSetup(t, group, f, tc.tune)
			if err := e.pdb.UpdateProgress(dlFakeProvider, group, 1000); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				err := e.run(1001, gapLastHole)
				switch {
				case tc.wantErr == errNone && err != nil:
					t.Fatalf("DownloadArticles: %v, want no error (a complete listing that dropped a line)", err)
				case tc.wantErr == nil && err == nil:
					t.Fatal("DownloadArticles: no error, want one (the listing did not complete)")
				case tc.wantErr != nil && tc.wantErr != errNone && !errors.Is(err, tc.wantErr):
					t.Fatalf("DownloadArticles: %v, want %v", err, tc.wantErr)
				}
				e.wantProgress(1000)
			}
			if got := e.stored(); len(got) != 0 {
				t.Fatalf("%d articles stored: %v", len(got), got)
			}
		})
	}
}

// errNone marks a case of TestDLArtEmptyGapUnprovenKeepsProgress that must not fail.
var errNone = errors.New("no error")

// A provider that caps its XHDR replies at one record runs out of continuations (MaxXHdrReasks
// lowered to 2) in 1-1000: the progress stops at the last covered record, 3, never past the
// articles 4 and 5 that were not listed. The next run lists 4-1003 completely (4, 5, then an
// empty re-ask) and passes it.
func TestDLArtEmptyGapContinuationLimit(t *testing.T) {
	orig := nntp.MaxXHdrReasks
	nntp.MaxXHdrReasks = 2
	t.Cleanup(func() { nntp.MaxXHdrReasks = orig })
	group := dlFakeNewGroup()
	f := &dlFake{st: gapStore(group), high: gapHigh, xhdrOrder: func(nums []int64) []int64 {
		if len(nums) > 1 {
			return nums[:1]
		}
		return nums
	}}
	e := dlFakeSetup(t, group, f, nil)
	if err := e.run(1, 1000); err != nil {
		t.Fatalf("capped run: %v", err)
	}
	e.wantProgress(3)
	e.wantStoredNums([]int64{1, 2, 3})
	if err := e.run(4, 1003); err != nil {
		t.Fatalf("next run: %v", err)
	}
	e.wantProgress(1003)
	e.wantStoredNums([]int64{1, 2, 3, 4, 5})
}

// The range 1001-2010 holds the empty gap and then articles that all hang: the run stops for
// the ARTICLE timeouts in a row and keeps the progress at 1000. Neither the empty part nor the
// hung articles are passed (record mode later passes them with retry rows, as before).
func TestDLArtEmptyGapThenHungStops(t *testing.T) {
	group := dlFakeNewGroup()
	hung := make(map[string]bool)
	for n := int64(gapLastHole + 1); n <= gapHigh; n++ {
		hung[dlFakeMsgID(group, n)] = true
	}
	f := &dlFake{st: gapStore(group), high: gapHigh, hungIDs: hung}
	e := dlFakeSetup(t, group, f, func(cfg *nntp.BackendConfig) {
		cfg.ReadTimeout = time.Second
		cfg.ConnectTimeout = 5 * time.Second
	})
	if err := e.pdb.UpdateProgress(dlFakeProvider, group, 1000); err != nil {
		t.Fatal(err)
	}
	if err := e.run(1001, gapHigh); !errors.Is(err, nntp.ErrArticleTimeout) {
		t.Fatalf("DownloadArticles: %v, want a stop wrapping nntp.ErrArticleTimeout", err)
	}
	e.wantProgress(1000)
	if got := e.stored(); len(got) != 0 {
		t.Fatalf("%d articles stored: %v", len(got), got)
	}
}

// The final request of a listing ends empty (an empty 221 or a 423) and the provider sends a
// stray block after it, but only once it has read the client's next command (dlFake.xhdrLate:
// no timing). The listing checks that end with one more GROUP on the same connection, reads
// the stray block instead of the 211 and fails: the progress stays at 1000. The clean case
// passes the range with exactly one GROUP more than the listing needed (one to select the
// group, one to check the empty end); a listing that ends on records needs no check.
func TestDLArtEmptyGapLateStrayAfterEmptyEnd(t *testing.T) {
	const gapArgs = "message-id 1001-2000"
	late := map[string][]string{gapArgs: {"221 <late@gap.invalid>", "."}}
	for _, tc := range []struct {
		name  string
		reply []string // the XHDR reply for 1001-2000 (late: the stray block after it)
	}{
		{"after-423", []string{"423 No articles in that range"}},
		{"after-empty-221", []string{"221 message-id fields follow", "."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := dlFakeNewGroup()
			f := &dlFake{st: gapStore(group), high: gapHigh, xhdrReply: map[string][]string{gapArgs: tc.reply}, xhdrLate: late}
			e := dlFakeSetup(t, group, f, nil)
			if err := e.pdb.UpdateProgress(dlFakeProvider, group, 1000); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := e.run(1001, gapLastHole); !errors.Is(err, nntp.ErrStrayReply) {
					t.Fatalf("DownloadArticles: %v, want ErrStrayReply (the stray block after the empty end)", err)
				}
				e.wantProgress(1000)
			}
			if got := e.stored(); len(got) != 0 {
				t.Fatalf("%d articles stored: %v", len(got), got)
			}
		})
	}
	for _, tc := range []struct {
		name       string
		empty423   bool
		start, end int64 // one XHDR request (at most 1000 numbers)
		wantGroup  int
	}{
		{"clean-empty-221", false, 1001, gapLastHole, 2},
		{"clean-423", true, 1001, gapLastHole, 2},
		{"ends-on-records", false, 1501, gapHigh, 1}, // 2001-2010 end the request
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := dlFakeNewGroup()
			f := &dlFake{st: gapStore(group), high: gapHigh, xhdrEmpty423: tc.empty423}
			e := dlFakeSetup(t, group, f, nil)
			if err := e.pdb.UpdateProgress(dlFakeProvider, group, tc.start-1); err != nil {
				t.Fatal(err)
			}
			if err := e.run(tc.start, tc.end); err != nil {
				t.Fatalf("DownloadArticles %d-%d: %v", tc.start, tc.end, err)
			}
			e.wantProgress(tc.end)
			if n := e.srv.Count("XHDR"); n != 1 {
				t.Errorf("%d XHDR commands, want 1", n)
			}
			if n := e.srv.Count("GROUP"); n != tc.wantGroup {
				t.Errorf("%d GROUP commands, want %d", n, tc.wantGroup)
			}
		})
	}
}

// The 211 must name the group asked for (case aside) for every request of the listing and for
// the check of an empty end: a 211 for another group stops the listing before its XHDR, or at
// the check, and the progress stays (before, an empty answer under another group's selection
// passed the numbers of the requested one). A provider that echoes the name in another case
// still passes the gap.
func TestDLArtEmptyGapGroupName(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reply    func(nth int64, name string) string
		wantErr  error // nil: the listing passes 1001-2000
		wantXHDR int
	}{
		{"other-group-before-xhdr", func(nth int64, n string) string {
			if nth == 1 {
				return "other.group"
			}
			return n
		}, nntp.ErrWrongGroup, 0},
		{"other-group-at-check", func(nth int64, n string) string {
			if nth == 2 {
				return "other.group"
			}
			return n
		}, nntp.ErrWrongGroup, 1},
		{"case-only-echo", func(_ int64, n string) string { return strings.ToUpper(n) }, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := dlFakeNewGroup()
			f := &dlFake{st: gapStore(group), high: gapHigh, groupReplyName: tc.reply}
			e := dlFakeSetup(t, group, f, nil)
			if err := e.pdb.UpdateProgress(dlFakeProvider, group, 1000); err != nil {
				t.Fatal(err)
			}
			err := e.run(1001, gapLastHole)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("DownloadArticles: %v, want nil (a case-only echo is the group asked for)", err)
				}
				e.wantProgress(gapLastHole)
			} else {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("DownloadArticles: %v, want %v", err, tc.wantErr)
				}
				e.wantProgress(1000)
			}
			if n := e.srv.Count("XHDR"); n != tc.wantXHDR {
				t.Errorf("%d XHDR commands, want %d", n, tc.wantXHDR)
			}
		})
	}
}

// A range with start > end lists nothing and writes nothing (before, an empty listing passed
// and wrote end, below the progress).
func TestDLArtEmptyRangeStartAboveEnd(t *testing.T) {
	group := dlFakeNewGroup()
	f := &dlFake{st: gapStore(group), high: gapHigh}
	e := dlFakeSetup(t, group, f, nil)
	if err := e.pdb.UpdateProgress(dlFakeProvider, group, 1000); err != nil {
		t.Fatal(err)
	}
	if err := e.run(1001, 900); err == nil {
		t.Fatal("DownloadArticles 1001-900: no error, want one (an empty range)")
	}
	e.wantProgress(1000)
	if n := e.srv.Count("XHDR"); n != 0 {
		t.Errorf("%d XHDR commands for an empty range, want 0", n)
	}
}
