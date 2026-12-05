// Package database provides fetching progress tracking
package database

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// ProgressDB tracks fetching progress for newsgroups per backend
type ProgressDB struct {
	db  *sql.DB
	mux sync.RWMutex
}

// ProgressEntry represents the fetching progress for a newsgroup on a backend
type ProgressEntry struct {
	ID            int       `db:"id"`
	BackendName   string    `db:"backend_name"`
	NewsgroupName string    `db:"newsgroup_name"`
	LastArticle   int64     `db:"last_article"`
	LastFetched   time.Time `db:"last_fetched"`
	CreatedAt     time.Time `db:"created_at"`
	UpdatedAt     time.Time `db:"updated_at"`
}

// NewProgressDB creates a new progress tracking database
func NewProgressDB(dataDir string) (*ProgressDB, error) {
	// Ensure data directory exists
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create data directory: %w", err)
	}

	dbPath := filepath.Join(dataDir, "progress.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open progress database: %w", err)
	}

	progressDB := &ProgressDB{db: db}

	// Initialize schema
	if err := progressDB.initSchema(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to initialize schema: %w", err)
	}

	//log.Printf("Progress database initialized at: %s", dbPath)
	return progressDB, nil
}

const query_progressDB_initSchema = `
CREATE TABLE IF NOT EXISTS progress (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	backend_name TEXT NOT NULL,
	newsgroup_name TEXT NOT NULL,
	last_article INTEGER NOT NULL DEFAULT 0,
	last_fetched DATETIME,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(backend_name, newsgroup_name)
);

CREATE INDEX IF NOT EXISTS idx_progress_backend_group
ON progress(backend_name, newsgroup_name);

CREATE INDEX IF NOT EXISTS idx_progress_last_fetched
ON progress(last_fetched);

CREATE TABLE IF NOT EXISTS fetch_retries (
 backend_name TEXT NOT NULL,
 newsgroup_name TEXT NOT NULL,
 message_id TEXT NOT NULL,
 attempts INTEGER NOT NULL DEFAULT 0,
 next_attempt INTEGER,
 last_error TEXT NOT NULL,
 PRIMARY KEY (backend_name, newsgroup_name, message_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_fetch_retries_due ON fetch_retries(backend_name, next_attempt)
WHERE next_attempt IS NOT NULL;

CREATE TABLE IF NOT EXISTS fetch_stalls (
 backend_name TEXT NOT NULL,
 newsgroup_name TEXT NOT NULL,
 start_article INTEGER NOT NULL,
 stops INTEGER NOT NULL DEFAULT 0,
 last_stop INTEGER NOT NULL,
 PRIMARY KEY (backend_name, newsgroup_name)
) WITHOUT ROWID;
`

// initSchema creates the progress tracking table
// RetryableExec retries only busy/locked errors and is bounded by the SQLite
// retry wait, so a permanent error (permissions, read-only filesystem, a
// directory in place of the file) is returned instead of looping forever.
func (p *ProgressDB) initSchema() error {
	if _, err := RetryableExec(p.db, query_progressDB_initSchema); err != nil {
		return fmt.Errorf("progress schema: %w", err)
	}
	return nil
}

const query_GetLastArticle = `SELECT last_article FROM progress WHERE backend_name = ? AND newsgroup_name = ?`

// GetLastArticle returns the last fetched article number for a newsgroup on a backend
func (p *ProgressDB) GetLastArticle(backendName, newsgroupName string) (int64, error) {
	//p.mux.RLock()
	var lastArticle int64
	err := RetryableQueryRowScan(p.db, query_GetLastArticle, []interface{}{backendName, newsgroupName}, &lastArticle)
	if err == sql.ErrNoRows {
		//p.mux.RUnlock()
		//log.Printf("progressDB.GetLastArticle: provider '%s', newsgroup '%s' has no progress", backendName, newsgroupName)
		p.UpdateProgress(backendName, newsgroupName, 0) // Initialize progress
		return 0, nil                                   // No previous progress, start from 0
	}
	//p.mux.RUnlock()
	if err != nil {
		return -999, fmt.Errorf("failed to get last article: %w", err)
	}

	if lastArticle < 0 {
		log.Printf("[INFO] progressDB.GetLastArticle: provider '%s', newsgroup '%s' last_article %d", backendName, newsgroupName, lastArticle)
	}
	return lastArticle, nil
}

const query_UpdateProgress = `INSERT INTO progress (backend_name, newsgroup_name, last_article, last_fetched, updated_at)
VALUES (?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
ON CONFLICT(backend_name, newsgroup_name) DO UPDATE SET
	last_article = excluded.last_article,
	last_fetched = excluded.last_fetched,
	updated_at = excluded.updated_at
`

// query_clearPassedStall deletes the fetch_stalls row of a group whose cursor a completed run
// moved to or past its start article (the range that stalled is done).
const query_clearPassedStall = `DELETE FROM fetch_stalls WHERE backend_name=? AND newsgroup_name=? AND start_article<=?`

// UpdateProgress updates the fetching progress for a newsgroup on a backend. It is also used to
// set or restore a cursor (a date rescan), so it leaves fetch_stalls alone: only the checkpoint
// of a completed run (UpdateFetchProgress) ends a stall.
func (p *ProgressDB) UpdateProgress(backendName, newsgroupName string, lastArticle int64) error {
	//p.mux.Lock()
	//defer p.mux.Unlock()
	_, err := RetryableExec(p.db, query_UpdateProgress, backendName, newsgroupName, lastArticle)
	if err != nil {
		return fmt.Errorf("failed to update progress: %w", err)
	}
	log.Printf("Updated progress: %s/%s -> article %d", backendName, newsgroupName, lastArticle)
	return nil
}

// UpdateFetchProgress is the checkpoint of a completed download run: it records the failed
// ARTICLE requests, moves the cursor to end and deletes a fetch_stalls row whose range start
// the cursor reached, all in one transaction.
func (p *ProgressDB) UpdateFetchProgress(provider, group string, end int64, failures map[string]string) error {
	err := RetryableTransactionExec(p.db, func(tx *sql.Tx) error {
		if err := insertFetchRetries(tx, provider, group, failures); err != nil {
			return err
		}
		if _, err := tx.Exec(query_UpdateProgress, provider, group, end); err != nil {
			return err
		}
		_, err := tx.Exec(query_clearPassedStall, provider, group, end)
		return err
	})
	if err != nil {
		return fmt.Errorf("checkpoint fetch progress and retries: %w", err)
	}
	log.Printf("Updated progress: %s/%s -> article %d (%d failed ARTICLE requests recorded)", provider, group, end, len(failures))
	return nil
}

// CheckpointStalled is the checkpoint of a stalled range that passed only a part of itself (a
// record-mode run stopped because the provider answered nothing): like UpdateFetchProgress it
// records the failures and moves the cursor to end, and in the same transaction it starts the
// fetch_stalls row of the rest at end+1 with stops already counted, so the next run of the rest
// is in record mode at once. The row goes like any other when a completed run passes it.
func (p *ProgressDB) CheckpointStalled(provider, group string, end int64, failures map[string]string, stops int, now time.Time) error {
	err := RetryableTransactionExec(p.db, func(tx *sql.Tx) error {
		if err := insertFetchRetries(tx, provider, group, failures); err != nil {
			return err
		}
		if _, err := tx.Exec(query_UpdateProgress, provider, group, end); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO fetch_stalls (backend_name,newsgroup_name,start_article,stops,last_stop)
 VALUES (?,?,?,?,?)
 ON CONFLICT(backend_name,newsgroup_name) DO UPDATE SET
  start_article = excluded.start_article, stops = excluded.stops, last_stop = excluded.last_stop`,
			provider, group, end+1, stops, now.Unix())
		return err
	})
	if err != nil {
		return fmt.Errorf("checkpoint stalled range: %w", err)
	}
	log.Printf("Updated progress: %s/%s -> article %d (%d failed ARTICLE requests recorded, the rest stays in record mode)", provider, group, end, len(failures))
	return nil
}

// insertFetchRetries inserts failed ARTICLE requests as retry rows (0 attempts, due now); a row
// that exists already is kept as it is.
func insertFetchRetries(tx *sql.Tx, provider, group string, failures map[string]string) error {
	for id, reason := range failures {
		if _, err := tx.Exec(`INSERT INTO fetch_retries
        (backend_name,newsgroup_name,message_id,next_attempt,last_error)
        VALUES (?,?,?,unixepoch(),?) ON CONFLICT DO NOTHING`, provider, group, id, reason); err != nil {
			return err
		}
	}
	return nil
}

// RecordFetchFailures records failed ARTICLE requests as retry rows without moving the cursor
// (a stopped run that cannot pass any part of its range), in one transaction.
func (p *ProgressDB) RecordFetchFailures(provider, group string, failures map[string]string) error {
	if len(failures) == 0 {
		return nil
	}
	err := RetryableTransactionExec(p.db, func(tx *sql.Tx) error {
		return insertFetchRetries(tx, provider, group, failures)
	})
	if err != nil {
		return fmt.Errorf("record fetch retries: %w", err)
	}
	return nil
}

// fetch_stalls counts, per provider and group, the runs that were stopped at the same range
// start because the provider hung on ARTICLE after ARTICLE (the fetcher's consecutive-timeout
// stop). A range that stalls again and again is then fetched in record mode, so a long run of
// hung articles cannot freeze a group's cursor for good. One row per group: a stop at another
// start begins the count again; the row goes when the cursor reaches its start
// (UpdateFetchProgress, the checkpoint of a completed run; never a plain UpdateProgress, which
// also restores cursors) or by ClearFetchStall.

// RecordFetchStall counts one stopped run of provider/group at range start start and returns
// the stops counted at that start so far (1 after the first, or after a stop at another start).
func (p *ProgressDB) RecordFetchStall(provider, group string, start int64, now time.Time) (int, error) {
	var stops int
	err := RetryableTransactionExec(p.db, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO fetch_stalls (backend_name,newsgroup_name,start_article,stops,last_stop)
 VALUES (?,?,?,1,?)
 ON CONFLICT(backend_name,newsgroup_name) DO UPDATE SET
  stops = CASE WHEN fetch_stalls.start_article = excluded.start_article THEN fetch_stalls.stops+1 ELSE 1 END,
  start_article = excluded.start_article,
  last_stop = excluded.last_stop`, provider, group, start, now.Unix()); err != nil {
			return err
		}
		return tx.QueryRow(`SELECT stops FROM fetch_stalls WHERE backend_name=? AND newsgroup_name=?`, provider, group).Scan(&stops)
	})
	if err != nil {
		return 0, fmt.Errorf("record fetch stall %s/%s at %d: %w", provider, group, start, err)
	}
	return stops, nil
}

// FetchStalls returns the stopped runs counted for provider/group at range start start (0 when
// none, or when the row counts another start).
func (p *ProgressDB) FetchStalls(provider, group string, start int64) (int, error) {
	var stops int
	err := RetryableQueryRowScan(p.db, `SELECT stops FROM fetch_stalls WHERE backend_name=? AND newsgroup_name=? AND start_article=?`,
		[]interface{}{provider, group, start}, &stops)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("fetch stalls %s/%s at %d: %w", provider, group, start, err)
	}
	return stops, nil
}

// ClearFetchStall deletes the fetch_stalls row of provider/group.
func (p *ProgressDB) ClearFetchStall(provider, group string) error {
	if _, err := RetryableExec(p.db, `DELETE FROM fetch_stalls WHERE backend_name=? AND newsgroup_name=?`, provider, group); err != nil {
		return fmt.Errorf("clear fetch stall %s/%s: %w", provider, group, err)
	}
	return nil
}

// fetchRetryBackoff is the wait before the next try of a fetch_retries row after its n-th
// failed retry (index n-1); from the last step on the wait stays at the cap.
var fetchRetryBackoff = [...]time.Duration{
	time.Minute,
	10 * time.Minute,
	time.Hour,
	6 * time.Hour,
	24 * time.Hour,
}

// FetchRetryBackoff returns how long a fetch_retries row waits after its attempts-th failed
// retry before a run tries it again: 1 min, 10 min, 1 h, 6 h, then 24 h for every further
// failure (attempts < 1 counts as the first).
//
// A retry is never given up: it stays in fetch_retries until the article is stored or the
// provider answers that it does not have it. The growing wait keeps an article that fails
// every time (a reply that never ends costs a connection for the client's read timeout on
// each try) cheap.
func FetchRetryBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > len(fetchRetryBackoff) {
		attempts = len(fetchRetryBackoff)
	}
	return fetchRetryBackoff[attempts-1]
}

type FetchRetry struct {
	MessageID string
	Attempts  int
}

func (p *ProgressDB) DueFetchRetryGroups(provider string, now time.Time) (map[string]bool, error) {
	rows, err := RetryableQuery(p.db, `SELECT DISTINCT newsgroup_name FROM fetch_retries
 WHERE backend_name=? AND next_attempt<=?`, provider, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := make(map[string]bool)
	for rows.Next() {
		var group string
		if err := rows.Scan(&group); err != nil {
			return nil, err
		}
		groups[group] = true
	}
	return groups, rows.Err()
}

func (p *ProgressDB) DueFetchRetries(provider, group string, now time.Time, limit int) ([]FetchRetry, error) {
	rows, err := RetryableQuery(p.db, `SELECT message_id, attempts FROM fetch_retries
 WHERE backend_name=? AND newsgroup_name=? AND next_attempt<=?
 ORDER BY next_attempt,message_id LIMIT ?`, provider, group, now.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var retries []FetchRetry
	for rows.Next() {
		var retry FetchRetry
		if err := rows.Scan(&retry.MessageID, &retry.Attempts); err != nil {
			return nil, err
		}
		retries = append(retries, retry)
	}
	return retries, rows.Err()
}

// FinishFetchRetry ends one try of a retry row: reason "" (stored, or the provider does not
// have it) deletes the row, any other reason counts a failed retry (attempts+1) and makes the
// row due again after FetchRetryBackoff of the new count.
func (p *ProgressDB) FinishFetchRetry(provider, group string, retry FetchRetry, reason string, now time.Time) error {
	if reason == "" {
		_, err := RetryableExec(p.db, "DELETE FROM fetch_retries WHERE backend_name=? AND newsgroup_name=? AND message_id=?", provider, group, retry.MessageID)
		return err
	}
	// attempts counts the failed retries; this failure is retry.Attempts+1
	next := now.Add(FetchRetryBackoff(retry.Attempts + 1)).Unix()
	_, err := RetryableExec(p.db, `UPDATE fetch_retries SET attempts=attempts+1, next_attempt=?, last_error=?
 WHERE backend_name=? AND newsgroup_name=? AND message_id=? AND attempts=?`, next, reason, provider, group, retry.MessageID, retry.Attempts)
	return err
}

const query_GetAllProgress = `
SELECT id, backend_name, newsgroup_name, last_article,
		COALESCE(last_fetched, '') as last_fetched,
		created_at, updated_at
FROM progress
ORDER BY backend_name, newsgroup_name
`

// GetAllProgress returns all progress entries
func (p *ProgressDB) GetAllProgress() ([]*ProgressEntry, error) {
	//p.mux.RLock()
	//defer p.mux.RUnlock()
	rows, err := RetryableQuery(p.db, query_GetAllProgress)
	if err != nil {
		return nil, fmt.Errorf("failed to query progress: %w", err)
	}
	defer rows.Close()

	var entries []*ProgressEntry
	for rows.Next() {
		var entry ProgressEntry
		var lastFetchedStr string
		err := rows.Scan(&entry.ID, &entry.BackendName, &entry.NewsgroupName,
			&entry.LastArticle, &lastFetchedStr, &entry.CreatedAt, &entry.UpdatedAt)
		if err != nil {
			return nil, fmt.Errorf("failed to scan progress row: %w", err)
		}

		// Parse last_fetched if not empty
		if lastFetchedStr != "" {
			if t, err := time.Parse("2006-01-02 15:04:05", lastFetchedStr); err == nil {
				entry.LastFetched = t
			}
		}

		entries = append(entries, &entry)
	}

	return entries, nil
}

const query_GetProgressForBackend = `
SELECT id, backend_name, newsgroup_name, last_article,
		COALESCE(last_fetched, '') as last_fetched,
		created_at, updated_at
FROM progress
WHERE backend_name = ?
ORDER BY newsgroup_name
`

// GetProgressForBackend returns progress entries for a specific backend
func (p *ProgressDB) GetProgressForBackend(backendName string) ([]*ProgressEntry, error) {
	//p.mux.RLock()
	//defer p.mux.RUnlock()
	rows, err := RetryableQuery(p.db, query_GetProgressForBackend, backendName)
	if err != nil {
		return nil, fmt.Errorf("failed to query progress for backend: %w", err)
	}
	defer rows.Close()

	var entries []*ProgressEntry
	for rows.Next() {
		var entry ProgressEntry
		var lastFetchedStr string
		err := rows.Scan(&entry.ID, &entry.BackendName, &entry.NewsgroupName,
			&entry.LastArticle, &lastFetchedStr, &entry.CreatedAt, &entry.UpdatedAt)
		if err != nil {
			return nil, fmt.Errorf("failed to scan progress row: %w", err)
		}

		// Parse last_fetched if not empty
		if lastFetchedStr != "" {
			if t, err := time.Parse("2006-01-02 15:04:05", lastFetchedStr); err == nil {
				entry.LastFetched = t
			}
		}

		entries = append(entries, &entry)
	}

	return entries, nil
}

// Close closes the progress database
func (p *ProgressDB) Close() error {
	if p.db != nil {
		return p.db.Close()
	}
	return nil
}
