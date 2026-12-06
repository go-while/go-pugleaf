package database

import (
	"testing"
	"time"
)

// The shutdown log limiter lets one line per key through per shutdownLogInterval: the
// orchestrators' "still waiting" lines and "[CRON-SHUTDOWN] History still has work" are
// checked every 125-250 ms while a shutdown waits. Driven with explicit times.
func TestShutdownLogLimiterSuppressesRepeats(t *testing.T) {
	l := &logRateLimiter{last: make(map[string]time.Time)}
	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	if !l.allowAt("orchestrator1-wait", t0) {
		t.Fatal("first line of a key suppressed")
	}
	// the ticks of one interval: all suppressed
	for d := 125 * time.Millisecond; d < shutdownLogInterval; d += 125 * time.Millisecond {
		if l.allowAt("orchestrator1-wait", t0.Add(d)) {
			t.Fatalf("repeat after %v allowed, want suppressed within %v", d, shutdownLogInterval)
		}
	}
	// other keys are limited on their own
	if !l.allowAt("history", t0.Add(time.Second)) {
		t.Fatal("first line of another key suppressed")
	}
	// one line again once the interval has passed, counted from the last allowed line
	if !l.allowAt("orchestrator1-wait", t0.Add(shutdownLogInterval)) {
		t.Fatal("line after the interval suppressed")
	}
	if l.allowAt("orchestrator1-wait", t0.Add(shutdownLogInterval+time.Second)) {
		t.Fatal("repeat right after the second line allowed")
	}
}
