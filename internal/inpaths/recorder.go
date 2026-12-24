package inpaths

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxCrosspostIDs = 262144

// Recorder counts committed paths and publishes UTC-day dumps. Its caller
// stops article workers before closing it to include their last batches.
type Recorder struct {
	dir, process string

	mu            sync.Mutex
	active        *counter
	previous      *counter
	closed        bool
	crossposts    map[[16]byte]struct{}
	crosspostRing [][16]byte
	nextCrosspost int

	wake     chan struct{}
	stop     chan struct{}
	done     chan struct{}
	closeErr error
}

// Open starts a recorder for a process identity used in the dump file names.
func Open(dataDir, process string) (*Recorder, error) {
	if process == "" || strings.ContainsAny(process, "/\\\x00") {
		return nil, fmt.Errorf("invalid inpaths process identity %q", process)
	}
	dir := filepath.Join(dataDir, "logs", "path")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("create inpaths directory: %w", err)
	}
	r := &Recorder{
		dir:     dir,
		process: process,
		active:  newCounter(time.Now().Unix()),
		wake:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	go r.run()
	return r, nil
}

// Add records a newly committed path. A nonempty crosspostID identifies a
// crosspost that may have arrived independently for several groups.
func (r *Recorder) Add(path, crosspostID string) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	var key [16]byte
	if crosspostID != "" {
		digest := sha256.Sum256([]byte(crosspostID))
		copy(key[:], digest[:])
		if _, exists := r.crossposts[key]; exists {
			r.mu.Unlock()
			return
		}
	}
	now := time.Now().Unix()
	rolled := r.rotateLocked(now, false)
	counted, limited := r.active.add(path, now)
	if counted && crosspostID != "" {
		if r.crossposts == nil {
			r.crossposts = make(map[[16]byte]struct{})
		}
		// Evict in arrival order so new crossposts keep counting after the
		// cache fills. Duplicate hits don't refresh the arrival order.
		if len(r.crosspostRing) < maxCrosspostIDs {
			r.crosspostRing = append(r.crosspostRing, key)
		} else {
			delete(r.crossposts, r.crosspostRing[r.nextCrosspost])
			r.crosspostRing[r.nextCrosspost] = key
			r.nextCrosspost = (r.nextCrosspost + 1) % maxCrosspostIDs
		}
		r.crossposts[key] = struct{}{}
	}
	r.mu.Unlock()
	if rolled {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
	if limited {
		log.Print("[INPATHS] daily site or link limit reached")
	}
}

// Close flushes the last nonempty bucket and waits for the writer to stop.
func (r *Recorder) Close() error {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.stop)
	}
	r.mu.Unlock()
	<-r.done
	return r.closeErr
}

// rotateLocked keeps at most one detached bucket while a dump is pending.
// If a write fails, the next active bucket can span more than a day.
func (r *Recorder) rotateLocked(now int64, final bool) bool {
	if r.previous != nil || (!final && now/daySeconds <= r.active.start/daySeconds) {
		return false
	}
	if r.active.articles > 0 {
		r.active.end = max(r.active.end, now)
		r.previous = r.active
	}
	r.active = newCounter(now)
	return r.previous != nil
}

func (r *Recorder) run() {
	defer close(r.done)
	timer := time.NewTimer(untilNextDay(time.Now()))
	defer timer.Stop()
	for {
		select {
		case <-r.stop:
			r.closeErr = r.flush(time.Now().Unix(), true)
			return
		case <-r.wake:
		case <-timer.C:
		}
		now := time.Now()
		wait := untilNextDay(now)
		if err := r.flush(now.Unix(), false); err != nil {
			log.Printf("[INPATHS] %v", err)
			wait = time.Minute
		}
		timer.Reset(wait)
	}
}

func untilNextDay(at time.Time) time.Duration {
	return at.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(at)
}

func (r *Recorder) flush(now int64, final bool) error {
	for {
		r.mu.Lock()
		r.rotateLocked(now, final)
		previous := r.previous
		r.mu.Unlock()
		if previous == nil {
			return nil
		}
		if err := r.publish(previous.snapshot()); err != nil {
			if final {
				// Close has stopped admissions. A failed older dump should
				// not prevent a separate attempt to save the active bucket.
				r.mu.Lock()
				active := r.active
				r.mu.Unlock()
				if active.articles > 0 {
					active.end = max(active.end, now)
					return errors.Join(err, r.publish(active.snapshot()))
				}
			}
			return err
		}
		r.mu.Lock()
		r.previous = nil
		r.mu.Unlock()
	}
}

func (r *Recorder) publish(s Snapshot) error {
	name := "inpaths." + strconv.FormatInt(s.End, 10) + "." + r.process + "." + rand.Text()
	file, err := os.CreateTemp(r.dir, ".inpaths-tmp-")
	if err != nil {
		return fmt.Errorf("create inpaths dump: %w", err)
	}
	defer os.Remove(file.Name())
	if err := WriteDump(file, s); err != nil {
		file.Close()
		return fmt.Errorf("write inpaths dump: %w", err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return fmt.Errorf("sync inpaths dump: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close inpaths dump: %w", err)
	}
	if err := os.Rename(file.Name(), filepath.Join(r.dir, name)); err != nil {
		return fmt.Errorf("publish inpaths dump: %w", err)
	}
	return nil
}
