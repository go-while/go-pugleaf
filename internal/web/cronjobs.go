package web

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// CronJobManager manages running cron jobs
type CronJobManager struct {
	db           *database.Database
	jobs         map[int64]*CronJob
	mutex        sync.RWMutex
	stopChannel  chan struct{}
	TotalRunning uint64

	reloadEvery time.Duration                     // how often StartCronManager looks for new jobs
	loadJobs    func() ([]*models.CronJob, error) // job source (db.GetAllCronJobs); a field so tests can fail it

	// after is the timer of the scheduler's wait (nil: time.After); a field so tests can fire it.
	after func(time.Duration) <-chan time.Time

	// ended keeps the log of a job whose scheduler ended (disabled, stopped, row gone) until
	// the job starts again, so the admin can still read why and how it ended. Guarded by
	// mutex; created on first use; at most maxEndedJobLogs entries of at most maxLogLines lines.
	ended map[int64][]string
}

// maxEndedJobLogs bounds how many ended jobs keep their log (see CronJobManager.ended).
const maxEndedJobLogs = 256

// CronJob represents a currently running or completed cron job
type CronJob struct {
	ID          int64
	Name        string
	Command     string
	IntervalMin int
	IsActive    bool
	LastRun     time.Time
	IsRunning   bool
	PID         int // Process ID of the running command
	Output      []string
	mutex       sync.RWMutex
	stopChan    chan struct{}
}

var maxLogLines int = 25000

// maxCronLogLineBytes bounds the text kept of one output line of a cron command; the rest of
// a longer line is read and dropped (issues.md #18).
const maxCronLogLineBytes = 4096

// cronOutputWaitDelay bounds how long a finished cron command's output is still read while a
// background child it started keeps stdout or stderr open (exec.Cmd.WaitDelay).
const cronOutputWaitDelay = 5 * time.Second

// getShellCommand returns the appropriate shell command for the current OS
func getShellCommand(command string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		command = strings.TrimPrefix(command, "./")
		if !strings.HasSuffix(command, ".exe") {
			command = command + ".exe"
		}
		return exec.Command("cmd", "/C", command)
	}
	// For Unix-like systems (Linux, macOS, etc.), use sh for better compatibility
	// sh is POSIX-compliant and available on virtually all Unix-like systems
	return exec.Command("sh", "-c", command)
}

// cronReloadEvery is how often the manager looks for newly enabled cron jobs.
const cronReloadEvery = time.Minute

// NewCronJobManager creates a new cron job manager
func NewCronJobManager(db *database.Database) *CronJobManager {
	cm := &CronJobManager{
		db:          db,
		jobs:        make(map[int64]*CronJob),
		stopChannel: make(chan struct{}),
		reloadEvery: cronReloadEvery,
		after:       time.After,
	}
	cm.loadJobs = db.GetAllCronJobs
	return cm
}

// loadAndStartJobs loads the configured cron jobs once and starts those that are not running yet.
func (cm *CronJobManager) loadAndStartJobs() error {
	cronJobs, err := cm.loadJobs()
	if err != nil {
		return err
	}
	created := 0
	// Start each active cron job
startJobs:
	for _, job := range cronJobs {
		// StopCronManager closes stopChannel before it takes its jobIDs snapshot, so a job
		// started after that close is never stopped and db.WG.Done() runs while its
		// goroutine is still executing. Re-check between jobs and leave the rest unstarted.
		if common.IsClosedChannel(cm.stopChannel) {
			log.Printf("[CRON] stop requested: not starting the remaining jobs (started: %d)", created)
			return nil
		}
		if !job.Enabled {
			continue startJobs
		}
		if err := cm.startJob(job); err != nil {
			if err == ErrCronExists {
				continue startJobs
			}
			if errors.Is(err, errCronStopping) {
				// Lost the race against StopCronManager's lock: the job was not registered.
				log.Printf("[CRON] stop requested: job %d (%s) and the remaining jobs were not started (started: %d)", job.ID, job.Name, created)
				return nil
			}
			log.Printf("[CRON] Failed to start job %d (%s): %v", job.ID, job.Name, err)

		} else {
			log.Printf("[CRON] Started job %d (%s) with interval %d minutes", job.ID, job.Name, job.IntervalMinutes)
			created++
		}

	}
	// The two stop paths above return before this summary on purpose: they report what they
	// started in their own line, and "total" would be read while the manager is stopping.
	if created > 0 {
		cm.mutex.Lock()
		log.Printf("[CRON] started: %d | total: %d", created, len(cm.jobs))
		cm.mutex.Unlock()
	}
	return nil
}

// Start initializes and starts all active cron jobs
func (cm *CronJobManager) StartCronManager() {
	if cm == nil { // cron jobs disabled (-no-cronjobs)
		return
	}
	//log.Printf("[CRON] Starting cron job manager...")
	go func(cm *CronJobManager) {
		for {
			if common.IsClosedChannel(cm.stopChannel) {
				return
			}
			// A failed load must not end the loop: nothing else starts jobs, so returning here
			// left the server without any cron job until the next restart.
			if err := cm.loadAndStartJobs(); err != nil {
				log.Printf("[CRON] CronManager: Failed to load cron jobs: %v", err)
			}
			select {
			case <-cm.stopChannel:
				return
			case <-time.After(cm.reloadEvery):
			}
		}
	}(cm)
}

// Stop gracefully shuts down the cron job manager
func (cm *CronJobManager) StopCronManager() {
	if cm == nil { // cron jobs disabled (-no-cronjobs): nothing started, no MainWG slot taken
		return
	}
	go func(cm *CronJobManager) {
		//log.Printf("[CRON] Stopping cron job manager...")
		close(cm.stopChannel)
		defer cm.db.WG.Done() // (defer MainWG)
		defer log.Printf("[CRON] Cron job manager stopped (defer MainWG)")

		// Collect job IDs while holding lock
		cm.mutex.Lock()
		jobIDs := make([]int64, 0, len(cm.jobs))
		for id := range cm.jobs {
			jobIDs = append(jobIDs, id)
		}
		cm.mutex.Unlock()

		// Stop all jobs without holding manager lock to avoid deadlock
		for _, jobID := range jobIDs {
			go cm.StopJob(jobID)
		}

		for {
			time.Sleep(time.Second)

			// Check if all jobs finished
			cm.mutex.RLock()
			running := cm.TotalRunning
			cm.mutex.RUnlock()

			if running == 0 {
				break
			}

			// Log status of running jobs without holding manager lock
			cm.mutex.RLock()
			for _, job := range cm.jobs {
				job.mutex.RLock()
				if job.PID > 0 {
					log.Printf("[CRON] wait! job id=%d cmd='%s' (pid: %d)", job.ID, job.Command, job.PID)
				}
				job.mutex.RUnlock()
			}
			cm.mutex.RUnlock()
			log.Printf("[CRON] Waiting for all jobs to finish... (still running: %d)", running)
		}

		log.Printf("[CRON] Cron job manager stopped")
	}(cm)
}

// parseStartTime parses a time string in HH:MM format and returns hour and minute
func parseStartTime(timeStr string) (hour, minute int, err error) {
	if timeStr == "" {
		return 0, 0, nil
	}

	parts := strings.Split(timeStr, ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid time format, expected HH:MM")
	}

	hour, err = strconv.Atoi(parts[0])
	if err != nil || hour < 0 || hour > 23 {
		return 0, 0, fmt.Errorf("invalid hour: %s", parts[0])
	}

	minute, err = strconv.Atoi(parts[1])
	if err != nil || minute < 0 || minute > 59 {
		return 0, 0, fmt.Errorf("invalid minute: %s", parts[1])
	}

	return hour, minute, nil
}

// calculateNextRun calculates the next run time for a job considering start_hour_minute.
// The handlers refuse an interval below one minute; a row that has one anyway runs back to back
// (next run = now), with or without a start time, instead of dividing by zero.
func calculateNextRun(job *models.CronJob, now time.Time) (time.Time, error) {
	intervalDuration := time.Duration(job.IntervalMinutes) * time.Minute
	// If no start time specified, run one interval after the last run, or now when that has passed
	// (a restart must not start the interval again). Never run yet: one interval from now.
	if job.StartHourMinute == "" {
		if job.LastRun == nil || job.LastRun.After(now) {
			return now.Add(intervalDuration), nil
		}
		if next := job.LastRun.Add(intervalDuration); next.After(now) {
			return next, nil
		}
		return now, nil
	}

	hour, minute, err := parseStartTime(job.StartHourMinute)
	if err != nil {
		log.Printf("Error parsing start time for job %d: %v", job.ID, err)
		return time.Time{}, err
	}

	// Find today's occurrence of the start time
	jobStartTime := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())

	// If we haven't reached start time yet, schedule for later
	if jobStartTime.After(now) {
		return jobStartTime, nil
	}

	// We've passed start time - schedule next run based on interval
	if intervalDuration <= 0 {
		return now, nil // no interval to step by (and no division by zero)
	}
	// Calculate how many intervals have passed since the start time
	elapsed := now.Sub(jobStartTime)
	intervalsPassed := int(elapsed / intervalDuration)

	// Schedule the next interval that will be in the future
	nextRun := jobStartTime.Add(time.Duration(intervalsPassed+1) * intervalDuration)
	return nextRun, nil
}

// GetJobOutput returns the last output lines for a specific cron job: of the running
// registration, else the log the job had when its scheduler last ended (kept until it starts
// again).
func (cm *CronJobManager) GetJobOutput(jobID int64) []string {
	if cm == nil { // cron jobs disabled (-no-cronjobs)
		return nil
	}
	cm.mutex.RLock()
	job, exists := cm.jobs[jobID]
	ended, hasEnded := cm.ended[jobID]
	var endedCopy []string
	if !exists && hasEnded {
		endedCopy = make([]string, len(ended))
		copy(endedCopy, ended)
	}
	cm.mutex.RUnlock()

	if exists {
		job.mutex.RLock()
		result := make([]string, len(job.Output))
		copy(result, job.Output)
		job.mutex.RUnlock()
		return result
	}
	if hasEnded {
		return endedCopy
	}

	return []string{"No output available for this job yet."}
}

// forgetEndedOutput drops the kept log of an ended job (the admin deleted the job).
func (cm *CronJobManager) forgetEndedOutput(jobID int64) {
	if cm == nil {
		return
	}
	cm.mutex.Lock()
	delete(cm.ended, jobID)
	cm.mutex.Unlock()
}

// keepEndedOutputLocked stores the log of job, whose registration was just removed, in
// cm.ended. Caller holds cm.mutex (write lock).
func (cm *CronJobManager) keepEndedOutputLocked(job *CronJob) {
	job.mutex.RLock()
	output := make([]string, len(job.Output)) // right-sized: the live buffer has maxLogLines capacity
	copy(output, job.Output)
	job.mutex.RUnlock()
	if cm.ended == nil {
		cm.ended = make(map[int64][]string)
	}
	if _, ok := cm.ended[job.ID]; !ok && len(cm.ended) >= maxEndedJobLogs {
		for id := range cm.ended { // drop any one entry to stay within the bound
			delete(cm.ended, id)
			break
		}
	}
	cm.ended[job.ID] = output
}

var ErrCronExists error = fmt.Errorf("cronExists")
var ErrCronNotFound error = fmt.Errorf("cron404")

// errCronStopping is returned by startJob once StopCronManager has closed stopChannel: the
// job must not be registered any more, see the comment in startJob.
var errCronStopping error = errors.New("cron manager is stopping")

func (cm *CronJobManager) StopJob(jobId int64) error {
	if cm == nil {
		return errors.New("cron jobs are disabled (-no-cronjobs)")
	}
	cm.mutex.Lock()
	defer cm.mutex.Unlock()
	if job, exists := cm.jobs[jobId]; exists {
		if job.stopChan != nil {
			select {
			case job.stopChan <- struct{}{}:
			default:
			}
		}
		job.mutex.Lock()
		if job.IsRunning {
			if job.PID > 0 {
				log.Printf("[CRON] Stopping cron job %d (pid: %d)", job.ID, job.PID)
				// Try to interrupt the process gracefully
				if process, err := os.FindProcess(job.PID); err == nil {
					// Use os.Interrupt which works cross-platform (Ctrl+C equivalent)
					if err := process.Signal(os.Interrupt); err != nil {
						log.Printf("[CRON] Failed to interrupt cron job %d (pid: %d): %v", job.ID, job.PID, err)
						/*
							// If interrupt fails, try to kill the process
							if killErr := process.Kill(); killErr != nil {
								log.Printf("[CRON] Failed to kill cron job %d (pid: %d): %v", job.ID, job.PID, killErr)
							} else {
								log.Printf("[CRON] KILLED cron job %d (pid: %d)", job.ID, job.PID)
							}
						*/
					} else {
						log.Printf("[CRON] Successfully sent interrupt to cron job %d (pid: %d)", job.ID, job.PID)
						// delete(cm.jobs, jobId)
					}
				} else {
					log.Printf("[CRON] Failed to find process for cron job %d (pid: %d): %v", job.ID, job.PID, err)
				}
			} else {
				log.Printf("[CRON] Job %d has no valid PID, cannot send SIGINT", job.ID)
			}
		}
		job.mutex.Unlock()
	} else {
		return ErrCronNotFound
	}

	return nil
}

// startJob starts a specific cron job
func (cm *CronJobManager) startJob(cronJob *models.CronJob) error {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	// StopCronManager closes stopChannel and only then takes this same lock for its jobIDs
	// snapshot, so this check closes the window that the one in loadAndStartJobs only
	// narrows: a caller that acquires the lock after the close refuses here, and one that
	// acquired it before the close is in the snapshot and gets stopped.
	if common.IsClosedChannel(cm.stopChannel) {
		return errCronStopping
	}

	if _, exists := cm.jobs[cronJob.ID]; exists {
		return ErrCronExists
	}

	job := &CronJob{
		ID:          cronJob.ID,
		Command:     cronJob.Command,
		IntervalMin: cronJob.IntervalMinutes,
		IsActive:    cronJob.Enabled,
		LastRun:     time.Time{}, // Will be set on first run
		IsRunning:   false,
		Output:      make([]string, 0, maxLogLines),
		stopChan:    make(chan struct{}),
	}

	cm.jobs[cronJob.ID] = job
	// The new run has its own log from here on: drop the one kept from the last run.
	delete(cm.ended, cronJob.ID)

	// Start goroutine to handle job execution
	go cm.runJobScheduler(job)

	return nil
}

// runJobScheduler handles the scheduling and execution of a specific job. It is started once
// per registration by startJob and loops until the scheduler ends (manager stopping, job row
// gone or disabled, stop signal); only then does the deferred forgetJob remove the
// registration, so loadAndStartJobs can start the job again on its next reload (A-web-20).
func (cm *CronJobManager) runJobScheduler(job *CronJob) {
	defer cm.forgetJob(job)
	for {
		if common.IsClosedChannel(cm.stopChannel) {
			log.Printf("[CRON] runJobScheduler: is closed, abort job %d/%s", job.ID, job.Name)
			return
		}

		// Get the cron job info to check to update values for job
		cronJob, err := cm.db.GetCronJobByID(job.ID)
		if err != nil {
			log.Printf("[CRON] Failed to get cron job %d: %v", job.ID, err)
			if errors.Is(err, sql.ErrNoRows) {
				// The job was deleted: it never starts again, so keep no log for it.
				cm.forgetJob(job)
				cm.forgetEndedOutput(job.ID)
			}
			return
		}
		if !cronJob.Enabled {
			log.Printf("[CRON] runJobScheduler: Job %d/%s is no longer enabled.", job.ID, job.Name)
			return
		}

		// Collect changes while holding lock
		var logMessages []string
		job.mutex.Lock()
		if job.Name != cronJob.Name {
			log.Printf("[CRON] Job %d/%s name has changed from '%s' to '%s'", job.ID, job.Name, job.Name, cronJob.Name)
			logMessages = append(logMessages, fmt.Sprintf("[%s] Name changed from '%s' to '%s'", time.Now().Format("2006-01-02 15:04:05"), job.Name, cronJob.Name))
			job.Name = cronJob.Name
		}
		if job.Command != cronJob.Command {
			log.Printf("[CRON] Job %d/%s command has changed from '%s' to '%s'", job.ID, job.Name, job.Command, cronJob.Command)
			logMessages = append(logMessages, fmt.Sprintf("[%s] Command changed from '%s' to '%s'", time.Now().Format("2006-01-02 15:04:05"), job.Command, cronJob.Command))
			job.Command = cronJob.Command
		}
		if job.IntervalMin != cronJob.IntervalMinutes {
			log.Printf("[CRON] Job %d/%s interval has changed from %d minutes to %d minutes", job.ID, job.Name, job.IntervalMin, cronJob.IntervalMinutes)
			logMessages = append(logMessages, fmt.Sprintf("[%s] Interval changed from %d minutes to %d minutes", time.Now().Format("2006-01-02 15:04:05"), job.IntervalMin, cronJob.IntervalMinutes))
			job.IntervalMin = cronJob.IntervalMinutes
		}
		if !job.LastRun.IsZero() {
			// It ran since this scheduler started: count from now. A run that failed to start is
			// not in the database, and counting from there would start it again without a pause.
			cronJob.LastRun = nil
		}
		job.mutex.Unlock()

		// Add log messages after releasing lock to avoid holding lock during addLogLine
		for _, msg := range logMessages {
			job.addLogLine(msg)
		}

		// Calculate next run time considering start_hour_minute
		now := time.Now()
		nextRun, err := calculateNextRun(cronJob, now)
		if err != nil {
			log.Printf("[CRON] Failed to calculate next run for job %d/%s: %v", job.ID, job.Name, err)
			return
		}

		if nextRun.After(now) {
			waitDuration := nextRun.Sub(now)
			job.addLogLine(fmt.Sprintf("[%s] Waiting until %s (in %v)", now.Format("2006-01-02 15:04:05"), nextRun.Format("2006-01-02 15:04:05"), waitDuration))
			// Wait
			after := cm.after
			if after == nil { // a manager built without NewCronJobManager
				after = time.After
			}
			select {
			case <-job.stopChan:
				log.Printf("[CRON] Job %d/%s signal stopChan", job.ID, job.Name)
				job.addLogLine(fmt.Sprintf("[%s] Job %d/%s got stop signal... quit now.", time.Now().Format("2006-01-02 15:04:05"), job.ID, job.Name))
				return
			case <-after(waitDuration):
			}
			// The admin may have disabled, deleted or changed the job during the wait: read it
			// again, so the command read before the wait never starts (issues.md #2). The top of
			// the loop ends the scheduler for a deleted or disabled job and reschedules a changed one.
			fresh, err := cm.db.GetCronJobByID(job.ID)
			if err != nil || !fresh.Enabled || fresh.Command != cronJob.Command ||
				fresh.IntervalMinutes != cronJob.IntervalMinutes || fresh.StartHourMinute != cronJob.StartHourMinute {
				job.addLogLine(fmt.Sprintf("[%s] Job %d/%s was changed, disabled or deleted during the wait: not started", time.Now().Format("2006-01-02 15:04:05"), job.ID, job.Name))
				continue
			}
		}

		// Check if job is already running before executing
		job.mutex.Lock()
		if job.IsRunning {
			job.mutex.Unlock()
			job.addLogLine(fmt.Sprintf("[%s] runJobScheduler: job %d/%s is already running", time.Now().Format("2006-01-02 15:04:05"), job.ID, job.Name))
			time.Sleep(1 * time.Minute)
		} else {
			job.IsRunning = true
			var execWG sync.WaitGroup
			execWG.Add(1)
			go cm.executeJob(job, &execWG)
			job.mutex.Unlock()
			execWG.Wait()
		}
	}
}

// forgetJob removes job from cm.jobs when it is still the registered instance for its ID,
// keeping its log in cm.ended until the job starts again. The pointer comparison keeps a newer
// registration of the same ID (started by a reload after this scheduler ended) from being
// deleted by the old scheduler's deferred call.
func (cm *CronJobManager) forgetJob(job *CronJob) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()
	if cm.jobs[job.ID] == job {
		delete(cm.jobs, job.ID)
		cm.keepEndedOutputLocked(job)
	}
}

// executeJob executes a single job
func (cm *CronJobManager) executeJob(job *CronJob, execWG *sync.WaitGroup) {
	cm.mutex.Lock()
	cm.TotalRunning++ // before any return: the deferred function counts down on every one
	cm.mutex.Unlock()
	defer func() {
		job.mutex.Lock()
		job.IsRunning = false
		job.mutex.Unlock()
		cm.mutex.Lock()
		cm.TotalRunning--
		cm.mutex.Unlock()
		execWG.Done()
	}()
	if common.IsClosedChannel(cm.stopChannel) {
		log.Printf("[CRON] executeJob: Cron manager is stopping, aborting job %d", job.ID)
		return
	}

	job.mutex.Lock()
	job.LastRun = time.Now()
	startTime := job.LastRun
	job.mutex.Unlock()

	//job.addLogLine(fmt.Sprintf("[%s] Starting job execution: %s", startTime.Format("2006-01-02 15:04:05"), job.Command))

	// Execute command without timeout
	cmd := getShellCommand(job.Command)

	// Output goes through line writers that keep at most maxCronLogLineBytes of a line. Wait
	// returns once both streams are read to the end, or cronOutputWaitDelay after the command
	// exited while a background child still holds them open (issues.md #18).
	stdout := &cronLogWriter{job: job, stream: "STDOUT"}
	stderr := &cronLogWriter{job: job, stream: "STDERR"}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = cronOutputWaitDelay

	// Start command
	if err := cmd.Start(); err != nil {
		job.addLogLine(fmt.Sprintf("[%s] Failed to start command: %v", time.Now().Format("2006-01-02 15:04:05"), err))
		return
	}

	// Capture the process ID
	job.mutex.Lock()
	job.PID = cmd.Process.Pid
	job.mutex.Unlock()
	job.addLogLine(fmt.Sprintf("[%s] PID: %d, Command: '%s'", time.Now().Format("2006-01-02 15:04:05"), cmd.Process.Pid, job.Command))
	defer func() {
		// Clear the PID when done
		job.mutex.Lock()
		job.PID = 0
		job.mutex.Unlock()
	}()
	err := cmd.Wait()  // the writers are done when it returns
	stdout.flush(true) // a last line without a newline
	stderr.flush(true)

	duration := time.Since(startTime)
	if err != nil {
		job.addLogLine(fmt.Sprintf("[%s] Job completed with error after %v: %v", time.Now().Format("2006-01-02 15:04:05"), duration, err))
	} else {
		job.addLogLine(fmt.Sprintf("[%s] Job completed successfully after %v", time.Now().Format("2006-01-02 15:04:05"), duration))
	}

	// Update database with last run time and increment run count
	if err := cm.db.UpdateCronJobRunStats(job.ID); err != nil {
		job.addLogLine(fmt.Sprintf("[%s] Failed to update run stats in database: %v", time.Now().Format("2006-01-02 15:04:05"), err))
	}
}

// cronLogWriter logs each line written to it, keeping at most maxCronLogLineBytes of a line and
// counting the rest. It never fails a write, so the copy from the child's pipe goes on to the
// end after an overlong line: bufio.Scanner stopped at its token limit and left the child
// blocked on a full pipe and the scheduler waiting for it forever (issues.md #18). One writer
// per stream; os/exec calls it from one goroutine.
type cronLogWriter struct {
	job     *CronJob
	stream  string
	line    []byte
	dropped int
}

func (w *cronLogWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, found := bytes.Cut(p, []byte("\n"))
		keep := min(len(part), maxCronLogLineBytes-len(w.line))
		w.line = append(w.line, part[:keep]...)
		w.dropped += len(part) - keep
		if !found {
			break
		}
		w.flush(false)
		p = rest
	}
	return n, nil
}

// flush logs the pending line; at the end of the output (final) only if it is not empty.
func (w *cronLogWriter) flush(final bool) {
	if final && len(w.line) == 0 && w.dropped == 0 {
		return
	}
	text := string(bytes.TrimSuffix(w.line, []byte("\r")))
	if w.dropped > 0 {
		text += fmt.Sprintf(" [... %d more bytes not logged]", w.dropped)
	}
	w.job.addLogLine(fmt.Sprintf("[%s] %s: %s", time.Now().Format("2006-01-02 15:04:05"), w.stream, text))
	w.line, w.dropped = w.line[:0], 0
}

// addLogLine adds a line to the job's output log
func (job *CronJob) addLogLine(line string) {
	job.mutex.Lock()
	defer job.mutex.Unlock()

	job.Output = append(job.Output, line)

	// Keep only the last maxLogLines
	if len(job.Output) > maxLogLines {
		// Remove the oldest lines
		copy(job.Output, job.Output[len(job.Output)-maxLogLines:])
		job.Output = job.Output[:maxLogLines]
	}
}

// GetJobStatus returns the current status of a job
func (cm *CronJobManager) GetJobStatus(jobID int64) (*CronJob, bool) {
	cm.mutex.RLock()
	job, exists := cm.jobs[jobID]
	cm.mutex.RUnlock()
	return job, exists
}

// GetJobPID returns the PID of a running job, or 0 if not running
func (cm *CronJobManager) GetJobPID(jobID int64) int {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	if job, exists := cm.jobs[jobID]; exists {
		job.mutex.RLock()
		pid := job.PID
		job.mutex.RUnlock()
		return pid
	}
	return 0
}

// GetAllJobStatuses returns status of all jobs
func (cm *CronJobManager) GetAllJobStatuses() map[int64]*CronJob {
	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	result := make(map[int64]*CronJob)
	for id, job := range cm.jobs {
		job.mutex.RLock()
		// Create a copy of the job status
		jobCopy := &CronJob{
			ID:          job.ID,
			Command:     job.Command,
			IntervalMin: job.IntervalMin,
			IsActive:    job.IsActive,
			LastRun:     job.LastRun,
			IsRunning:   job.IsRunning,
			PID:         job.PID,
			Output:      nil, // Don't copy output for status overview
		}
		job.mutex.RUnlock()
		result[id] = jobCopy
	}
	return result
}
