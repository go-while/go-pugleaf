package main

import (
	"strings"
	"testing"
	"time"
)

// TestFetchBatchWaitClamp: -batch-wait <= 0 is the database default (0 = BatchInterval), and a
// wait at or above 4/5 of the commit timeout is clamped below it.
func TestFetchBatchWaitClamp(t *testing.T) {
	commit := 5 * time.Minute
	for _, tc := range []struct{ in, want time.Duration }{
		{0, 0},
		{-time.Second, 0},
		{time.Second, time.Second},
		{120 * time.Second, 120 * time.Second},
		{4 * time.Minute, 4 * time.Minute},
		{10 * time.Minute, 4 * time.Minute},
	} {
		if got := clampBatchWait(tc.in, commit); got != tc.want {
			t.Errorf("clampBatchWait(%v, %v) = %v, want %v", tc.in, commit, got, tc.want)
		}
	}
}

// TestFetchBatchWaitQueueHint: a warning only with a long wait and a -max-queue that brakes
// before every parallel group can hold a full batch.
func TestFetchBatchWaitQueueHint(t *testing.T) {
	for _, tc := range []struct {
		wait                 time.Duration
		queue, par, batch    int
		wantHint, wantSuffix string
	}{
		{120 * time.Second, 1280, 1, 1000, "", ""},                       // brake at 1024 >= 1000
		{0, 1280, 4, 1000, "", ""},                                       // default wait: no hint
		{120 * time.Second, 1280, 4, 1000, "-max-queue 1280", ">= 5000"}, // 4 x 1000 needs 5000
		{120 * time.Second, 12500, 1, 10000, "", ""},                     // 10000 at 80 % of 12500
		{120 * time.Second, 12499, 1, 10000, "-max-queue 12499", ">= 12500"},
	} {
		got := batchWaitQueueHint(tc.wait, tc.queue, tc.par, tc.batch)
		if tc.wantHint == "" {
			if got != "" {
				t.Errorf("hint(%v, %d, %d, %d) = %q, want none", tc.wait, tc.queue, tc.par, tc.batch, got)
			}
			continue
		}
		if !strings.Contains(got, tc.wantHint) || !strings.HasSuffix(got, tc.wantSuffix) {
			t.Errorf("hint(%v, %d, %d, %d) = %q, want it to name %q and end with %q", tc.wait, tc.queue, tc.par, tc.batch, got, tc.wantHint, tc.wantSuffix)
		}
	}
}
