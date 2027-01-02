package nntp

// XHDR row cap (plan small-fixes-2026-12-22, slice xhdr-cap): XHdr may not return more header
// lines than article numbers asked for, as XOver. Before, "XHDR Subject 5-5" answered with
// endless rows was bounded only by the list byte budget per call. Reuses the xover-cap server.

import (
	"errors"
	"fmt"
	"testing"
)

// xhdrCapReply is a 221 reply with one Subject row per entry of nums.
func xhdrCapReply(nums ...int) []string {
	lines := []string{"221 Subject follows"}
	for _, n := range nums {
		lines = append(lines, fmt.Sprintf("%d subject %d", n, n))
	}
	return append(lines, ".")
}

// A range accepts exactly end-start+1 rows, a single number one row; one more is
// ErrResponseTooLarge and the connection is marked for close.
func TestCliXHdrRowsCapped(t *testing.T) {
	cases := []struct {
		name       string
		start, end int64
		nums       []int
		wantErr    bool
	}{
		{"range at cap", 1, 3, []int{1, 2, 3}, false},
		{"range over cap", 1, 3, []int{1, 2, 3, 4}, true},
		{"single number over cap", 7, 0, []int{7, 8}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := cliFakeNewStore()
			cliQuirkFill(st, xoverCapGroup, 1, 20)
			s := cliStoreServer(t, st, cliFakeStoreOpts{}, cliFakeFaults{
				Override:      map[string][]string{"XHDR": xhdrCapReply(tc.nums...)},
				OverrideTimes: map[string]int{"XHDR": 1},
			})
			c, err := cliDial(t, s, nil)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			var hdrs []HeaderLine
			err = cliQuirkRun(t, fmt.Sprintf("XHdr %d-%d", tc.start, tc.end), func() error {
				var e error
				hdrs, e = c.XHdr(xoverCapGroup, "Subject", tc.start, tc.end)
				return e
			})
			if !tc.wantErr {
				if err != nil || len(hdrs) != len(tc.nums) {
					t.Fatalf("XHDR %d-%d with %d rows: %d rows, err %v", tc.start, tc.end, len(tc.nums), len(hdrs), err)
				}
				return
			}
			if !errors.Is(err, ErrResponseTooLarge) {
				t.Fatalf("XHDR %d-%d with %d rows: %d rows, err %v, want ErrResponseTooLarge", tc.start, tc.end, len(tc.nums), len(hdrs), err)
			}
			if !c.forceClose {
				t.Fatal("connection not marked for close after a reply over the row cap")
			}
		})
	}
}
