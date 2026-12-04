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

// UpdateProgress updates the fetching progress for a newsgroup on a backend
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

// UpdateFetchProgress records failed ARTICLE requests in the same transaction as the cursor.
func (p *ProgressDB) UpdateFetchProgress(provider, group string, end int64, failures map[string]string) error {
	if len(failures) == 0 {
		return p.UpdateProgress(provider, group, end)
	}
	err := RetryableTransactionExec(p.db, func(tx *sql.Tx) error {
		for id, reason := range failures {
			if _, err := tx.Exec(`INSERT INTO fetch_retries
        (backend_name,newsgroup_name,message_id,next_attempt,last_error)
        VALUES (?,?,?,unixepoch(),?) ON CONFLICT DO NOTHING`, provider, group, id, reason); err != nil {
				return err
			}
		}
		_, err := tx.Exec(query_UpdateProgress, provider, group, end)
		return err
	})
	if err != nil {
		return fmt.Errorf("checkpoint fetch progress and retries: %w", err)
	}
	log.Printf("Updated progress: %s/%s -> article %d (%d failed ARTICLE requests recorded)", provider, group, end, len(failures))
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
