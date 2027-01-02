package history

// History index v3 reject prune (plan history-v3 section 6): rej rows older than the cutoff day
// are deleted per file in portions of pruneRejectBatch, through the rej_day index. The schedule,
// the lock and the worker are those of history_rejects.go.

import "fmt"

// one portion of expired rejects of one file. args: ?1 day, ?2 limit
const sqlV3PruneRejects = `DELETE FROM rej WHERE k IN (SELECT k FROM rej WHERE day < ?1 LIMIT ?2)`

// v3PruneFile deletes at most pruneRejectBatch expired rejects of one file; more reports a full
// portion. A busy file is retried a few times (pruneRetry).
func (h *History) v3PruneFile(dbIndex int, day int64) (deleted int64, more bool, err error) {
	db, err := h.db.GetShardedDB(dbIndex, true)
	if err != nil {
		return 0, false, fmt.Errorf("prune rejects: failed to get database connection: %v", err)
	}
	var n int64
	if err = h.pruneRetry(func() error {
		res, xerr := db.Exec(sqlV3PruneRejects, day, pruneRejectBatch)
		if xerr != nil {
			return fmt.Errorf("prune rejects of database %x: delete failed: %v", dbIndex, xerr)
		}
		n, xerr = res.RowsAffected()
		if xerr != nil {
			return fmt.Errorf("prune rejects of database %x: rows affected: %v", dbIndex, xerr)
		}
		return nil
	}); err != nil {
		return 0, false, err
	}
	h.stats.pruned.Add(n)
	return n, n == pruneRejectBatch, nil
}
