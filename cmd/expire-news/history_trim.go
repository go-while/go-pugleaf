package main

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
)

const historyRetentionAfterExpiry = 24 * time.Hour

const createPendingHistory = `
	CREATE TABLE IF NOT EXISTS expire_history_pending (
		group_id INTEGER NOT NULL,
		article_num INTEGER NOT NULL,
		message_id TEXT NOT NULL,
		trim_at INTEGER NOT NULL,
		PRIMARY KEY (message_id, group_id)
	);
	CREATE INDEX IF NOT EXISTS expire_history_pending_due ON expire_history_pending (trim_at);
`

// A restored article that expires again replaces the old pending removal, so
// the first deadline cannot remove the newer copy's history prematurely.
func queueHistoryTrim(tx *sql.Tx, groupID, trimAt int64, placeholders string, articleNums []any) error {
	args := append([]any{groupID, trimAt}, articleNums...)
	_, err := tx.Exec(`
		INSERT INTO expire_history_pending (group_id, trim_at, article_num, message_id)
		SELECT ?, ?, article_num, message_id FROM articles
		WHERE article_num IN (`+placeholders+`) AND message_id <> ''
		ON CONFLICT (message_id, group_id) DO UPDATE SET
			article_num = excluded.article_num, trim_at = MAX(trim_at, excluded.trim_at)
	`, args...)
	if err != nil {
		return fmt.Errorf("schedule history trim: %w", err)
	}
	return nil
}

// Expiry without -trim-history keeps history. Cancel an old trim if a
// restored Message-ID is now being deleted under that policy.
func cancelHistoryTrim(tx *sql.Tx, placeholders string, articleNums []any) error {
	_, err := tx.Exec(`
		DELETE FROM expire_history_pending WHERE message_id IN (
			SELECT message_id FROM articles WHERE article_num IN (`+placeholders+`)
		)
	`, articleNums...)
	if err != nil && !strings.Contains(err.Error(), "no such table: expire_history_pending") {
		return fmt.Errorf("cancel pending history trim: %w", err)
	}
	return nil
}

type historyRemover interface {
	RemoveArticleAt(messageID string, groupID, articleNum int64)
	GetStats() history.HistoryStats
}

func trimGroupHistory(db *database.Database, groupName string, hist historyRemover, stop <-chan struct{}) error {
	groupDB, err := existingGroupDB(db, groupName)
	if err != nil || groupDB == nil {
		return err
	}
	defer groupDB.Return()
	return trimDueHistory(groupDB, hist, time.Now(), stop)
}

func trimDueHistory(groupDB *database.GroupDB, hist historyRemover, now time.Time, stop <-chan struct{}) error {
	var exists bool
	err := database.RetryableQueryRowScan(groupDB.DB,
		`SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'expire_history_pending')`, nil, &exists)
	if err != nil || !exists {
		return err
	}
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		var due bool
		err := database.RetryableQueryRowScan(groupDB.DB,
			`SELECT EXISTS (SELECT 1 FROM expire_history_pending WHERE trim_at <= ?)`, []any{now.UnixNano()}, &due)
		if err != nil || !due {
			return err
		}
		if err := trimHistoryBatch(groupDB, hist, now.UnixNano()); err != nil {
			return err
		}
	}
}

// Hold a group write transaction through the history flush. An importer can
// restore a Message-ID without consulting history. Its new location must not
// replace the old token between our existence check and RemoveArticleAt, which
// can fall back to dropping any token for the group.
func trimHistoryBatch(groupDB *database.GroupDB, hist historyRemover, cutoff int64) error {
	tx, err := groupDB.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`
		DELETE FROM expire_history_pending
		WHERE (group_id, message_id) IN (
			SELECT group_id, message_id FROM expire_history_pending
			WHERE trim_at <= ? ORDER BY trim_at LIMIT 500
		)
		RETURNING group_id, article_num, message_id
	`, cutoff)
	if err != nil {
		return err
	}
	type location struct {
		groupID, articleNum int64
		messageID           string
	}
	var entries []location
	for rows.Next() {
		var entry location
		if err := rows.Scan(&entry.groupID, &entry.articleNum, &entry.messageID); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, entry)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}

	// Check all candidates before queueing any asynchronous removals.
	missing := entries[:0]
	for _, entry := range entries {
		var stored bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM articles WHERE message_id = ?)`, entry.messageID).Scan(&stored); err != nil {
			return err
		}
		if !stored {
			missing = append(missing, entry)
		}
	}
	if len(missing) > 0 {
		if h, ok := hist.(*history.History); ok && h.IsRemote() {
			batch := make([]history.Removal, len(missing))
			for i, r := range missing {
				batch[i] = history.Removal{MessageID: r.messageID, GroupID: r.groupID, ArticleNum: r.articleNum}
			}
			if err := h.RemoveRemote(batch); err != nil {
				return err
			}
			return tx.Commit()
		}
		before := hist.GetStats()
		for _, entry := range missing {
			hist.RemoveArticleAt(entry.messageID, entry.groupID, entry.articleNum)
		}
		after := hist.GetStats()
		for after.Pending != 0 {
			time.Sleep(25 * time.Millisecond)
			after = hist.GetStats()
		}
		if after.Errors != before.Errors || after.TotalCommitted-before.TotalCommitted != int64(len(missing)) {
			return fmt.Errorf("history did not commit all %d removals", len(missing))
		}
	}
	return tx.Commit()
}
