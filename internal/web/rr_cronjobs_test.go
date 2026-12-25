package web

import (
	"fmt"
	"net/url"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// TestRRCronNextRunFromLastRun: without a start time the interval counts from the last run, so
// a restart of the web server does not push the next run away.
func TestRRCronNextRunFromLastRun(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	for _, tc := range []struct {
		name    string
		lastRun *time.Time
		want    time.Duration
	}{
		{"never run", nil, 24 * time.Hour},
		{"run 23 h ago", at(-23 * time.Hour), time.Hour},
		{"overdue", at(-48 * time.Hour), 0},
		{"clock was ahead", at(48 * time.Hour), 24 * time.Hour},
	} {
		next, err := calculateNextRun(&models.CronJob{IntervalMinutes: 1440, LastRun: tc.lastRun}, now)
		if err != nil || !next.Equal(now.Add(tc.want)) {
			t.Errorf("%s: next run %v (%v), want now + %v", tc.name, next, err, tc.want)
		}
	}
}

// TestRRCronOverdueRunsOnce: an overdue job runs at the start of its scheduler and then waits,
// also when the run could not be written to the database (it must not run again and again).
func TestRRCronOverdueRunsOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh -c commands")
	}
	db := w0DB(t)
	row := adfCronInsert(t, true, 1440)
	trigger := fmt.Sprintf("rr9_norun_%d", row.ID)
	for _, q := range []string{
		fmt.Sprintf("UPDATE cron_jobs SET last_run = '2026-01-02 03:04:05' WHERE id = %d", row.ID),
		fmt.Sprintf("CREATE TRIGGER %s BEFORE UPDATE OF run_count ON cron_jobs WHEN NEW.id = %d BEGIN SELECT RAISE(ABORT, 'rr9'); END", trigger, row.ID),
	} {
		if _, err := database.RetryableExec(db.GetMainDB(), q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if _, err := database.RetryableExec(db.GetMainDB(), "DROP TRIGGER "+trigger); err != nil {
			t.Error(err)
		}
	})
	cm := NewCronJobManager(db) // not started: no reload loop
	waits := r1215CronTimers(cm)
	t.Cleanup(func() { adfCronStopManager(t, cm) })
	if err := cm.startJob(row); err != nil {
		t.Fatal(err)
	}
	r1215CronNextTimer(t, waits)
	job := adfCronRegistered(cm, row.ID)
	if job == nil || !adfCronHasLog(job, "Job completed successfully") {
		t.Error("the overdue job did not run before the first wait")
	}
	if job != nil && !adfCronHasLog(job, "Failed to update run stats") {
		t.Error("the run was written: the test does not cover an unrecorded run")
	}
}

// TestRRCronStopBeforeRun: a job whose time comes while the manager stops is not counted as
// running; the stop would wait for it until its timeout.
func TestRRCronStopBeforeRun(t *testing.T) {
	cm := NewCronJobManager(w0DB(t))
	close(cm.stopChannel)
	var wg sync.WaitGroup
	wg.Add(1)
	cm.executeJob(&CronJob{ID: -9, Command: "true"}, &wg)
	if cm.TotalRunning != 0 {
		t.Errorf("TotalRunning = %d, want 0", cm.TotalRunning)
	}
}

// TestRRCronStartTimeRefused: a start time the scheduler cannot read is refused by the create
// and the update form; one it can read is stored.
func TestRRCronStartTimeRefused(t *testing.T) {
	adfCronSetEdit(t, true)
	_, admin := w0NewUser(t, true)
	row := adfCronInsert(t, false, 1440)
	for start, valid := range map[string]bool{"03:00": true, "": true, "3pm": false, "25:00": false, "03:00:00": false} {
		name := w0Name("rr9cron")
		t.Cleanup(func() { adfCronDeleteByName(t, name) })
		form := url.Values{"name": {name}, "command": {"true"}, "interval_minutes": {"1440"}, "start_hour_minute": {start}}
		_, success, failure := adfOptPost(t, admin, "/admin/crons/create", form)
		if stored := adfCronFind(t, name) != nil; stored != valid || (success != "") != valid || (failure == "") != valid {
			t.Errorf("create with start %q: stored=%v success=%q error=%q", start, stored, success, failure)
		}
		form.Set("name", row.Name)
		form.Set("cron_id", strconv.FormatInt(row.ID, 10))
		_, success, failure = adfOptPost(t, admin, "/admin/crons/update", form)
		got, err := w0DB(t).GetCronJobByID(row.ID)
		if err != nil {
			t.Fatal(err)
		}
		if (got.StartHourMinute == start) != valid || (success != "") != valid || (failure == "") != valid {
			t.Errorf("update with start %q: stored %q success=%q error=%q", start, got.StartHourMinute, success, failure)
		}
	}
}
