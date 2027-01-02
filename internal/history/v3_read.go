package history

// History index v3 reads (plan history-v3 section 5): a loc row gives its locations in blob
// order, a rej row only gives a non-nil empty result, nothing gives nil. Same statistics as v2.

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// v3ReadErr counts a failed read, or turns it into ErrHistoryClosed when Close landed meanwhile
func (h *History) v3ReadErr(what string, err error) error {
	if h.dbClosed.Load() {
		return ErrHistoryClosed
	}
	h.stats.errors.Add(1)
	return fmt.Errorf("history %s failed: %w", what, err)
}

func (h *History) v3Exists(messageID string) (bool, error) {
	k := h.v3.key(messageID)
	h.stats.lookups.Add(1)
	var one int
	err := h.v3.exists[V3File(k)].QueryRow(k).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, h.v3ReadErr("exists query", err)
	}
	h.stats.duplicates.Add(1)
	return true, nil
}

func (h *History) v3LookupLocations(messageID string) ([]Location, error) {
	k := h.v3.key(messageID)
	h.stats.lookups.Add(1)
	var kind int
	var blob []byte
	err := h.v3.lookup[V3File(k)].QueryRow(k).Scan(&kind, &blob)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, h.v3ReadErr("lookup query", err)
	}
	h.stats.duplicates.Add(1)
	if kind == 0 {
		return []Location{}, nil // remembered reject: known, no location
	}
	locs, err := V3DecodeLocs(blob)
	if err != nil {
		h.stats.errors.Add(1)
		return nil, fmt.Errorf("history lookup: key %d: %w", k, err)
	}
	return locs, nil
}

func (h *History) v3LookupGroups(messageID string) ([]int64, error) {
	locs, err := h.v3LookupLocations(messageID)
	if locs == nil || err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(locs))
	for _, l := range locs {
		ids = append(ids, l.GroupID)
	}
	return ids, nil
}

// v3LookupLocationsBatch is LookupLocationsBatch in v3 mode: keys grouped per file, chunked IN
// lists, one query per chunk. Input ids that share a key get the same result (each its own slice).
func (h *History) v3LookupLocationsBatch(messageIDs []string) (map[string][]Location, error) {
	keyOf := make(map[string]int64, len(messageIDs))
	var perFile [V3NumFiles][]int64
	for _, id := range messageIDs {
		if id == "" {
			continue
		}
		if _, dup := keyOf[id]; dup {
			continue
		}
		k := h.v3.key(id)
		keyOf[id] = k
		perFile[V3File(k)] = append(perFile[V3File(k)], k)
	}
	if len(keyOf) == 0 {
		return nil, nil
	}
	h.stats.lookups.Add(int64(len(keyOf)))
	found := make(map[int64]*v3Row, len(keyOf))
	for i, keys := range perFile {
		if len(keys) == 0 {
			continue
		}
		db, err := h.db.GetShardedDB(i, false)
		if err != nil {
			return nil, fmt.Errorf("failed to get database connection: %v", err)
		}
		slices.Sort(keys)
		keys = slices.Compact(keys)
		query := func(q string, args []any) (*sql.Rows, error) { return db.Query(q, args...) }
		if err := v3ReadChunks(keys, query, found); err != nil {
			return nil, h.v3ReadErr("batch lookup", err)
		}
	}
	out := make(map[string][]Location, len(keyOf))
	decoded := make(map[int64][]Location, len(found))
	for id, k := range keyOf {
		r := found[k]
		if r == nil {
			continue
		}
		locs, ok := decoded[k]
		if !ok {
			if r.hasLoc {
				var err error
				if locs, err = V3DecodeLocs(r.blob); err != nil {
					h.stats.errors.Add(1)
					return nil, fmt.Errorf("history batch lookup: key %d: %w", k, err)
				}
			}
			decoded[k] = locs
		}
		own := make([]Location, len(locs)) // non-nil, also for a reject only
		copy(own, locs)
		out[id] = own
	}
	h.stats.duplicates.Add(int64(len(out)))
	return out, nil
}
