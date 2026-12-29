package main

// Top-up in v3 mode (plan history-v3 section 9): the default mode (history-rebuild without a mode
// flag) scans the group DBs as in v2 (runGroups, processGroup, processRange, rebuild.committed)
// and, per article_num range, looks the message-ids up in one batch and sends a key-level add
// through the writer for every location the index lacks: the group is missing, or it holds
// another or no article number (a numbered add is authoritative). Locations already present with
// their number are not written again. Live: the services may keep running. A v4 index holds no numbers: there an add
// is sent when the group is missing.

import (
	"fmt"

	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// v3KeyIndex is the part of *history.History the v3 top-up uses (tests pass a fake)
type v3KeyIndex interface {
	IsV3() bool
	IsV4() bool
	KeyOf(messageID string) (int64, bool)
	AddLocationByKey(k, groupID, articleNum int64) error
	LookupLocationsBatch(messageIDs []string) (map[string][]history.Location, error)
}

// v3Article is one group DB row of a range
type v3Article struct {
	messageID string
	num       int64
}

// v3IndexOf returns h as a key index when it runs in v3 or v4 mode
func v3IndexOf(h historyIndex) (v3KeyIndex, bool) {
	ki, ok := h.(v3KeyIndex)
	if !ok || !ki.IsV3() && !ki.IsV4() {
		return nil, false
	}
	return ki, true
}

// v3TopUpRange sends the adds of one range. An error (lookup, closed index) ends the group:
// runGroups counts it (exit 1) and goes on with the next group, whose progress entry passes it;
// a run that is not interrupted removes rebuild.committed at its end, so the next run starts
// with the first group again and covers it.
func v3TopUpRange(h v3KeyIndex, group *models.Newsgroup, arts []v3Article, stats *RebuildStats) error {
	if len(arts) == 0 {
		return nil
	}
	ids := make([]string, len(arts))
	for i, a := range arts {
		ids[i] = a.messageID
	}
	found, err := h.LookupLocationsBatch(ids)
	if err != nil {
		return fmt.Errorf("batch lookup of %d message-ids: %w", len(ids), err)
	}
	for _, a := range arts {
		num := max(a.num, 0)
		if l, ok := findLocation(found[a.messageID], group.ID); ok && (l.ArticleNum == num || num == 0 || h.IsV4()) {
			stats.HistoryPresent++
			continue
		}
		k, ok := h.KeyOf(a.messageID)
		if !ok {
			return fmt.Errorf("history index left v3 or v4 mode")
		}
		if err := h.AddLocationByKey(k, group.ID, num); err != nil {
			return fmt.Errorf("add location of group %d: %w", group.ID, err)
		}
		stats.HistoryQueued++
	}
	return nil
}
