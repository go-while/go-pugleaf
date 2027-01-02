package processor

// A Message-ID listing that loses the record of article 5 while the rest of the range is
// queued: its line is malformed, or 5 is named only in the reply to a later request. The range
// is listed once more in the same run (Pool.XHdrFetchRangeStats), so a line garbled once costs
// no article; before, the progress passed article 5 unfetched (issues.md 14). A line garbled
// every time does not hold the group: the range passes with the WARNING, as before. So it does
// when the second listing fails: that one has no effect.
//
// The provider is dlFake (proc_DLArt_fake_srv_test.go) on 127.0.0.1:0.

import (
	"strings"
	"sync/atomic"
	"testing"
)

func TestDLArtDroppedLineListsRangeAgain(t *testing.T) {
	garble := func(lines []string) []string {
		for i, l := range lines {
			if strings.HasPrefix(l, "5 ") {
				lines[i] = "x" + l // no article number: dropped by the client
			}
		}
		return lines
	}
	for _, tc := range []struct {
		name  string
		high  int64
		lines func(group string, call int32, lines []string) []string // call: 1 for the first XHDR
		lost  bool                                                    // no complete listing names 5
	}{
		{"malformed-once", 10, func(_ string, call int32, lines []string) []string {
			if call == 1 {
				return garble(lines)
			}
			return lines
		}, false},
		{"malformed-always", 10, func(_ string, _ int32, lines []string) []string { return garble(lines) }, true},
		{"second-listing-fails", 10, func(_ string, call int32, lines []string) []string {
			if call == 2 { // it names 5, but is no complete listing: more lines than asked for
				return append(lines, lines...)
			}
			return garble(lines)
		}, true},
		{"misplaced-once", 60, func(group string, call int32, lines []string) []string {
			switch call {
			case 1: // 1-60: a capped reply, 1-30 without 5
				return append(lines[:4:4], lines[5:30]...)
			case 2: // the re-ask 31-60: 5 in place of 60 (the next re-ask lists 60)
				lines[len(lines)-1] = "5 " + dlFakeMsgID(group, 5)
			}
			return lines
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := dlFakeNewGroup()
			var calls atomic.Int32
			f := &dlFake{high: tc.high, xhdrLines: func(lines []string) []string { return tc.lines(group, calls.Add(1), lines) }}
			e := dlFakeSetup(t, group, f, nil)
			var want []int64
			for n := int64(1); n <= tc.high; n++ {
				if n != 5 || !tc.lost {
					want = append(want, n)
				}
			}
			if err := e.run(1, tc.high); err != nil {
				t.Fatalf("run: %v", err)
			}
			e.wantProgress(tc.high)
			e.wantStoredNums(want)
			if n := f.articles.Load(); n != int64(len(want)) {
				t.Errorf("%d ARTICLE commands, want %d", n, len(want))
			}
		})
	}
}
