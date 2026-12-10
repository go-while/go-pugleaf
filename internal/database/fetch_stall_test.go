package database

import (
	"testing"
	"time"
)

// fetch_stalls counts stopped runs per provider, group and range start; a stop at another
// start begins again at 1; the row goes when a completed run's checkpoint reaches its start
// (UpdateFetchProgress; a plain UpdateProgress never) or by ClearFetchStall.
func TestFetchStalls(t *testing.T) {
	p, err := NewProgressDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	const provider, group = "upstream", "test.stall"
	// a fixed time for every row this test writes: the retry rows of CheckpointStalled are
	// due at its now argument, those of UpdateFetchProgress at the database's clock (p.now)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }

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

	// a plain cursor write (a date rescan setting or restoring its cursor) never ends a stall,
	// also at or past the start
	if err := p.UpdateProgress(provider, group, 30); err != nil {
		t.Fatal(err)
	}
	want(21, 1)

	// the checkpoint of a completed run: before the start keeps the row, at or past it
	// deletes it, with or without retries
	if err := p.UpdateFetchProgress(provider, group, 20, nil); err != nil {
		t.Fatal(err)
	}
	want(21, 1)
	if err := p.UpdateFetchProgress(provider, group, 30, nil); err != nil {
		t.Fatal(err)
	}
	want(21, 0)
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

	// CheckpointStalled: retries, cursor and the stall row of the rest in one go; the row goes
	// when a completed run passes it
	record(51, 1)
	const failedID = "<stalled@test.invalid>"
	if err := p.CheckpointStalled(provider, group, 70, map[string]string{failedID: "timeout"}, 3, now); err != nil {
		t.Fatal(err)
	}
	if got, err := p.GetLastArticle(provider, group); err != nil || got != 70 {
		t.Fatalf("cursor after CheckpointStalled = %d, %v; want 70", got, err)
	}
	want(51, 0)
	want(71, 3)
	if due, err := p.DueFetchRetries(provider, group, now.Add(48*time.Hour), 10); err != nil || len(due) == 0 {
		t.Fatalf("retry rows after CheckpointStalled: %v, %v", due, err)
	}
	if err := p.UpdateFetchProgress(provider, group, 80, nil); err != nil {
		t.Fatal(err)
	}
	want(71, 0)
}
