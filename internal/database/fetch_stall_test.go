package database

import (
	"testing"
	"time"
)

// fetch_stalls counts stopped runs per provider, group and range start; a stop at another
// start begins again at 1; the row goes when the cursor reaches its start (UpdateProgress,
// UpdateFetchProgress) or by ClearFetchStall.
func TestFetchStalls(t *testing.T) {
	p, err := NewProgressDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	const provider, group = "upstream", "test.stall"
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	want := func(start int64, n int) {
		t.Helper()
		got, err := p.FetchStalls(provider, group, start)
		if err != nil || got != n {
			t.Fatalf("FetchStalls(%d) = %d, %v; want %d", start, got, err, n)
		}
	}
	record := func(start int64, n int) {
		t.Helper()
		got, err := p.RecordFetchStall(provider, group, start, now)
		if err != nil || got != n {
			t.Fatalf("RecordFetchStall(%d) = %d, %v; want %d", start, got, err, n)
		}
	}

	want(11, 0)
	record(11, 1)
	record(11, 2)
	record(11, 3)
	want(11, 3)
	want(12, 0) // another start: not counted there
	if got, err := p.FetchStalls("other-provider", group, 11); err != nil || got != 0 {
		t.Fatalf("another provider sees %d stalls (%v)", got, err)
	}

	// a stop at another start begins again
	record(21, 1)
	want(11, 0)
	want(21, 1)

	// the cursor before the start keeps the row, at or past it deletes it
	if err := p.UpdateProgress(provider, group, 20); err != nil {
		t.Fatal(err)
	}
	want(21, 1)
	if err := p.UpdateProgress(provider, group, 30); err != nil {
		t.Fatal(err)
	}
	want(21, 0)

	// the same for a checkpoint with retries
	record(31, 1)
	if err := p.UpdateFetchProgress(provider, group, 40, map[string]string{"<s@test.invalid>": "timeout"}); err != nil {
		t.Fatal(err)
	}
	want(31, 0)

	// ClearFetchStall
	record(41, 1)
	if err := p.ClearFetchStall(provider, group); err != nil {
		t.Fatal(err)
	}
	want(41, 0)
}
