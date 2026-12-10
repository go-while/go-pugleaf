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

// TestFetchBatchWaitQueue: with a long batch wait -max-queue is raised so that the queue brake
// (at 80 % of the effective MaxQueued) does not engage while every parallel group holds one
// full batch of the effective size; the short default wait leaves it alone. Config only.
func TestFetchBatchWaitQueue(t *testing.T) {
	long := 120 * time.Second
	for _, tc := range []struct {
		wait              time.Duration
		queue, par, batch int
		want              int
		note              string // "" = no log line, else a part of it
	}{
		{0, 1280, 4, 1000, 1280, ""},           // default wait: unchanged
		{3 * time.Second, 16, 4, 1000, 16, ""}, // BatchInterval is the short wait
		{long, 1280, 1, 1000, 1280, ""},        // 1250 needed, 1280 given
		{long, 1280, 4, 1000, 5000, "raised to 5000"},
		{long, 1280, 1, 10, 1280, ""},              // effective batch 100: 125 needed
		{long, 16, 1, 10, 125, "raised to 125"},    // effective batch 100 (the database minimum)
		{long, 1, 1, 1000, 1250, "raised to 1250"}, // -max-queue 1 is 16 for the database
		{long, 12499, 1, 10000, 12500, "raised to 12500"},
		{long, 200000, 1, 1000, 200000, ""},                   // the database clamps it to 100000, enough
		{long, 1280, 16, 10000, 100000, "its maximum 100000"}, // 200000 needed: capped, warned
		{long, 1280, 2, 50000, 25000, "raised to 25000"},      // batch above the cap counts as 10000
	} {
		got, note := batchWaitQueue(tc.wait, tc.queue, tc.par, tc.batch)
		if got != tc.want {
			t.Errorf("batchWaitQueue(%v, %d, %d, %d) = %d, want %d", tc.wait, tc.queue, tc.par, tc.batch, got, tc.want)
		}
		if (tc.note == "") != (note == "") || !strings.Contains(note, tc.note) {
			t.Errorf("batchWaitQueue(%v, %d, %d, %d) note %q, want %q", tc.wait, tc.queue, tc.par, tc.batch, note, tc.note)
		}
		// the property: below the cap the brake point holds one full batch per parallel group
		if tc.wait > 3*time.Second && got < 100000 {
			q := min(max(got, 16), 100000)
			batch := min(max(tc.batch, 100), 10000)
			if q*80/100 < tc.par*batch {
				t.Errorf("batchWaitQueue(%v, %d, %d, %d) = %d: brakes at %d, below %d x %d", tc.wait, tc.queue, tc.par, tc.batch, got, q*80/100, tc.par, batch)
			}
		}
	}
}
