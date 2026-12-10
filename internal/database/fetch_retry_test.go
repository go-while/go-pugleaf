package database

import (
	"testing"
	"time"
)

func TestFetchProgressAndRetryAreAtomic(t *testing.T) {
	p, err := NewProgressDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	const provider, group, id = "upstream", "test.retry", "<retry@test.invalid>"
	now := time.Now().Add(time.Hour)
	if err := p.UpdateProgress(provider, group, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := p.db.Exec("CREATE TRIGGER fail_progress BEFORE UPDATE ON progress BEGIN SELECT RAISE(ABORT, 'fixture'); END"); err != nil {
		t.Fatal(err)
	}
	failures := map[string]string{id: "cut off ARTICLE"}
	if err := p.UpdateFetchProgress(provider, group, 20, failures); err == nil {
		t.Fatal("checkpoint succeeded despite trigger")
	}
	if got, err := p.GetLastArticle(provider, group); err != nil || got != 10 {
		t.Fatalf("cursor=%d err=%v, want 10", got, err)
	}
	if got, err := p.DueFetchRetries(provider, group, now, 1); err != nil || len(got) != 0 {
		t.Fatalf("failed checkpoint left retry rows: %v, %v", got, err)
	}
	if _, err := p.db.Exec("DROP TRIGGER fail_progress"); err != nil {
		t.Fatal(err)
	}
	if err := p.UpdateFetchProgress(provider, group, 20, failures); err != nil {
		t.Fatal(err)
	}
	// a failed retry is never given up: after FetchRetryBackoff of its failure count it is
	// due again, every time, also past the cap of the backoff
	const failedRuns = 7
	for i := 0; i < failedRuns; i++ {
		got, err := p.DueFetchRetries(provider, group, now, 1)
		if err != nil || len(got) != 1 || got[0] != (FetchRetry{MessageID: id, Attempts: i}) {
			t.Fatalf("due at attempt %d: %v, %v", i, got, err)
		}
		if err := p.FinishFetchRetry(provider, group, got[0], "still unavailable", now); err != nil {
			t.Fatal(err)
		}
		wait := FetchRetryBackoff(i + 1)
		if got, err := p.DueFetchRetries(provider, group, now, 1); err != nil || len(got) != 0 {
			t.Fatalf("retry ignored the delay: %v, %v", got, err)
		}
		if got, err := p.DueFetchRetries(provider, group, now.Add(wait-time.Second), 1); err != nil || len(got) != 0 {
			t.Fatalf("after failure %d the retry is due before its backoff %v: %v, %v", i+1, wait, got, err)
		}
		now = now.Add(wait)
	}
	if got, err := p.DueFetchRetryGroups(provider, now); err != nil || !got[group] {
		t.Fatalf("failed retry no longer due: %v, %v", got, err)
	}
	// a success removes the row
	if err := p.FinishFetchRetry(provider, group, FetchRetry{MessageID: id, Attempts: failedRuns}, "", now); err != nil {
		t.Fatal(err)
	}
	if got, err := p.DueFetchRetryGroups(provider, now); err != nil || len(got) != 0 {
		t.Fatalf("stored retry still due: %v, %v", got, err)
	}
}

// Retries are keyed per provider like the progress: a fetcher pass of another provider
// (cmd/nntp-fetcher routing) neither sees nor services them.
func TestFetchRetriesArePerProvider(t *testing.T) {
	p, err := NewProgressDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	const group, id = "test.retry.provider", "<per-provider@test.invalid>"
	if err := p.UpdateFetchProgress("provider-a", group, 5, map[string]string{id: "cut off ARTICLE"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Hour)
	if got, err := p.DueFetchRetryGroups("provider-b", now); err != nil || len(got) != 0 {
		t.Fatalf("provider-b sees retry groups %v, err %v", got, err)
	}
	if got, err := p.DueFetchRetries("provider-b", group, now, 16); err != nil || len(got) != 0 {
		t.Fatalf("provider-b sees retries %v, err %v", got, err)
	}
	if got, err := p.DueFetchRetryGroups("provider-a", now); err != nil || !got[group] {
		t.Fatalf("provider-a retry groups = %v, err %v, want %s", got, err, group)
	}
}

// FetchRetryBackoff grows with the failed retries and stays at its cap: an article that fails
// on every try costs a try once a day, but is never given up.
func TestFetchRetryBackoff(t *testing.T) {
	for _, c := range []struct {
		attempts int
		want     time.Duration
	}{
		{-1, time.Minute},
		{0, time.Minute},
		{1, time.Minute},
		{2, 10 * time.Minute},
		{3, time.Hour},
		{4, 6 * time.Hour},
		{5, 24 * time.Hour},
		{6, 24 * time.Hour},
		{1000, 24 * time.Hour},
	} {
		if got := FetchRetryBackoff(c.attempts); got != c.want {
			t.Errorf("FetchRetryBackoff(%d) = %v, want %v", c.attempts, got, c.want)
		}
	}
}
