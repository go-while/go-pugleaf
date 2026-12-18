package web

// Tests for slice cron of plan review-1215-fixes:
//   - issues.md #2: the scheduler reads the job again when its timer fires; a job disabled,
//     deleted or given a new command during the wait never starts its old command.
//   - issues.md #18: a multi-megabyte output line no longer stops the reader of its stream: the
//     child does not block on a full pipe, the lines after it are logged, the retained text of
//     the long line is bounded, and the next scheduled run works as well. A background child
//     that keeps the output open does not hold up the run (WaitDelay).

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

// r1215CronTimers makes cm's scheduler wait on timers the test fires: each wait sends its
// timer channel (buffered, so firing never blocks) to the returned channel.
func r1215CronTimers(cm *CronJobManager) <-chan chan time.Time {
	waits := make(chan chan time.Time, 16)
	cm.after = func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		waits <- ch
		return ch
	}
	return waits
}

// r1215CronNextTimer returns the timer of the scheduler's next wait.
func r1215CronNextTimer(t *testing.T, waits <-chan chan time.Time) chan time.Time {
	t.Helper()
	select {
	case ch := <-waits:
		return ch
	case <-time.After(testWait): // hang guard
		t.Fatalf("the scheduler did not start a wait within %v", testWait)
		return nil
	}
}

// r1215CronSetCommand writes command into the row of job.
func r1215CronSetCommand(t *testing.T, job *models.CronJob, command string) {
	t.Helper()
	row, err := w0DB(t).GetCronJobByID(job.ID)
	if err != nil {
		t.Fatalf("GetCronJobByID(%d): %v", job.ID, err)
	}
	row.Command = command
	if err := w0DB(t).UpdateCronJob(row); err != nil {
		t.Fatalf("UpdateCronJob(%d): %v", job.ID, err)
	}
}

func TestR1215CronReloadBeforeLaunch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh -c commands")
	}
	for _, change := range []string{"disable", "delete", "replace"} {
		t.Run(change, func(t *testing.T) {
			cm := NewCronJobManager(w0DB(t)) // not started: no reload loop
			waits := r1215CronTimers(cm)
			row := adfCronInsert(t, true, 1440)
			t.Cleanup(func() { adfCronStopManager(t, cm) }) // runs before adfCronInsert's row delete
			oldMark, newMark := w0Name("r1215-old"), w0Name("r1215-new")
			r1215CronSetCommand(t, row, "echo "+oldMark)
			row.Command = "echo " + oldMark

			if err := cm.startJob(row); err != nil {
				t.Fatalf("startJob = %v", err)
			}
			job := adfCronRegistered(cm, row.ID)
			if job == nil {
				t.Fatalf("job %d not registered", row.ID)
			}
			timer := r1215CronNextTimer(t, waits)

			// The admin acts during the wait, then the timer fires.
			switch change {
			case "disable":
				adfCronSetEnabled(t, row, false)
			case "delete":
				if err := w0DB(t).DeleteCronJob(row.ID); err != nil {
					t.Fatalf("DeleteCronJob(%d): %v", row.ID, err)
				}
			case "replace":
				r1215CronSetCommand(t, row, "echo "+newMark)
				t.Cleanup(func() { adfCronSetEnabled(t, row, false) })
			}
			timer <- time.Now()

			if change == "replace" {
				// The changed job is rescheduled; its next run starts the new command.
				r1215CronNextTimer(t, waits) <- time.Now()
				if !adfCronWait(func() bool { return adfCronHasLog(job, "STDOUT: "+newMark) }) {
					t.Fatalf("the new command did not run after the rescheduled wait")
				}
			} else if !adfCronWait(func() bool { return adfCronRegistered(cm, row.ID) == nil }) {
				t.Fatalf("job %d still registered after it was %sd during the wait", row.ID, change)
			}
			if adfCronHasLog(job, "STDOUT: "+oldMark) || adfCronHasLog(job, "Command: 'echo "+oldMark+"'") {
				t.Fatalf("the old command started after the job was %sd during the wait (issues.md #2)", change)
			}
		})
	}
}

func TestR1215CronLongOutputLine(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh -c commands")
	}
	cm := NewCronJobManager(w0DB(t)) // not started: no reload loop
	waits := r1215CronTimers(cm)
	row := adfCronInsert(t, true, 1440)
	t.Cleanup(func() { adfCronStopManager(t, cm) }) // runs before adfCronInsert's row delete
	t.Cleanup(func() { adfCronSetEnabled(t, row, false) })
	// A 3 MB line, then a short one, on stdout and on stderr; the command exits 0.
	const long = 3 << 20
	cmd := "head -c 3145728 /dev/zero | tr '\\0' x; echo; echo r1215-short-out; " +
		"(head -c 3145728 /dev/zero | tr '\\0' y; echo; echo r1215-short-err) >&2"
	r1215CronSetCommand(t, row, cmd)
	row.Command = cmd

	if err := cm.startJob(row); err != nil {
		t.Fatalf("startJob = %v", err)
	}
	job := adfCronRegistered(cm, row.ID)
	if job == nil {
		t.Fatalf("job %d not registered", row.ID)
	}
	for run := 1; run <= 2; run++ { // the second run is the next scheduled one
		r1215CronNextTimer(t, waits) <- time.Now()
		if !adfCronWait(func() bool { return r1215CronCount(job, "Job completed successfully") >= run }) {
			t.Fatalf("run %d did not complete: the child blocked on a full pipe? (issues.md #18)", run)
		}
	}
	for _, want := range []string{"STDOUT: r1215-short-out", "STDERR: r1215-short-err", "STDOUT: xxxx", "STDERR: yyyy"} {
		if !adfCronHasLog(job, want) {
			t.Errorf("log lacks %q", want)
		}
	}
	job.mutex.RLock()
	defer job.mutex.RUnlock()
	for _, l := range job.Output {
		if len(l) > maxCronLogLineBytes+200 {
			t.Errorf("a log line keeps %d bytes, want at most about %d (of a %d byte line)", len(l), maxCronLogLineBytes, long)
		}
	}
}

func TestR1215CronBackgroundChildHoldsOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh -c commands")
	}
	cm := NewCronJobManager(w0DB(t)) // not started: no reload loop
	waits := r1215CronTimers(cm)
	row := adfCronInsert(t, true, 1440)
	t.Cleanup(func() { adfCronStopManager(t, cm) }) // runs before adfCronInsert's row delete
	t.Cleanup(func() { adfCronSetEnabled(t, row, false) })
	// The command exits at once, but its background child keeps stdout open for 10 minutes.
	pidFile := filepath.Join(t.TempDir(), "bg.pids")
	t.Cleanup(func() { // runs first: end the children so nothing waits on them
		data, _ := os.ReadFile(pidFile)
		for _, f := range strings.Fields(string(data)) {
			if pid, err := strconv.Atoi(f); err == nil {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			}
		}
	})
	cmd := "echo r1215-bg; sleep 600 & echo $! >> '" + pidFile + "'"
	r1215CronSetCommand(t, row, cmd)
	row.Command = cmd

	if err := cm.startJob(row); err != nil {
		t.Fatalf("startJob = %v", err)
	}
	job := adfCronRegistered(cm, row.ID)
	if job == nil {
		t.Fatalf("job %d not registered", row.ID)
	}
	for run := 1; run <= 2; run++ { // the second run is the next scheduled one
		r1215CronNextTimer(t, waits) <- time.Now()
		if !adfCronWait(func() bool { return r1215CronCount(job, "Job completed") >= run }) {
			t.Fatalf("run %d did not complete while its background child held the output open", run)
		}
	}
	if !adfCronHasLog(job, "STDOUT: r1215-bg") {
		t.Errorf("log lacks the command's output line")
	}
}

// r1215CronCount counts the log lines of job that contain s.
func r1215CronCount(job *CronJob, s string) int {
	job.mutex.RLock()
	defer job.mutex.RUnlock()
	n := 0
	for _, l := range job.Output {
		if strings.Contains(l, s) {
			n++
		}
	}
	return n
}
