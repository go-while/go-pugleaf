package history

// History index v4 behind the History API: open, lookups and the writer's flush.

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

var errV4JustBuilt = errors.New("history: the index was replaced just now, start again")

// openV4 opens the v4 index of dir. It holds history.init.lock shared until Close, so no build can replace the
// files underneath, and reads VERSION under it.
func (h *History) openV4(dir string) error {
	if h.config.Format != HistoryFormatAuto {
		return fmt.Errorf("history directory %s holds a v4 index (VERSION): v%d mode refused", dir, h.config.Format)
	}
	unlock, err := lockV3InitNoWait(filepath.Join(dir, V3InitLockFile), false)
	if err != nil {
		return fmt.Errorf("history init lock: %w", err)
	}
	ver, err := readV3Version(dir)
	if err == nil && (ver == nil || !ver.IsV4()) {
		err = errV4JustBuilt
	}
	if err == nil {
		h.v4, err = openV4Index(dir, ver, unlock)
	}
	if err != nil {
		unlock()
		return err
	}
	load, err := h.v4.load()
	if err != nil {
		log.Printf("[HISTORY] ERROR: v4: %v", err)
	}
	log.Printf("[HISTORY] v4 index opened: %s (%d-byte buckets, about %.0f%% full)", dir, h.v4.bsize, load*100)
	if load > V4WarnLoad {
		log.Printf("[HISTORY] WARN: the v4 index is nearly full and will refuse new entries: stop all services and run history-rebuild -v4-build")
	}
	return nil
}

// v4Lookup returns the group ids of messageID: nil when it is not known, empty for a remembered reject
func (h *History) v4Lookup(messageID string) (groups []int64, found bool, err error) {
	h.stats.lookups.Add(1)
	groups, found, err = h.v4.lookup(V3Key(h.v4.salt[:], messageID))
	if err != nil {
		return nil, false, h.v3ReadErr("lookup", err)
	}
	if found {
		h.stats.duplicates.Add(1)
		if groups == nil {
			groups = []int64{}
		}
	}
	return groups, found, nil
}

// v4LookupLocations: the index holds no article numbers, so they are 0 (unknown)
func (h *History) v4LookupLocations(messageID string) ([]Location, error) {
	groups, found, err := h.v4Lookup(messageID)
	if !found {
		return nil, err
	}
	locs := make([]Location, 0, len(groups))
	for _, g := range groups {
		locs = append(locs, Location{GroupID: g})
	}
	return locs, nil
}

func (h *History) v4LookupLocationsBatch(messageIDs []string) (map[string][]Location, error) {
	out := make(map[string][]Location)
	done := make(map[string]bool, len(messageIDs))
	for _, id := range messageIDs {
		if id == "" || done[id] {
			continue
		}
		done[id] = true
		locs, err := h.v4LookupLocations(id)
		if err != nil {
			return nil, err
		}
		if locs != nil {
			out[id] = locs
		}
	}
	if len(done) == 0 {
		return nil, nil
	}
	return out, nil
}

// flushV4 writes one batch. Failed ops are logged, counted and reported to the importer (recordAdmissionError).
func (h *History) flushV4(batch []historyOp) {
	ops := make([]v4Op, 0, len(batch))
	failed := 0
	var err error
	today := uint32(unixDay(h.now()))
	for _, op := range batch {
		o := v4Op{kind: op.op, k: op.key, value: uint32(op.groupID)}
		switch op.op {
		case opAddKey:
			o.kind = opAdd
		case opRemoveKey:
			o.kind = opRemove
		default:
			o.k = V3Key(h.v4.salt[:], op.messageID)
		}
		if op.op == opReject {
			o.value = today
		} else if op.groupID > V4MaxGroupID {
			failed++
			err = fmt.Errorf("group id %d is over the limit of the v4 index (%d)", op.groupID, V4MaxGroupID)
			continue
		}
		ops = append(ops, o)
	}
	n, werr := h.v4.write(ops)
	failed += n
	if werr != nil {
		err = werr
	}
	h.stats.committed.Add(int64(len(batch) - failed))
	if failed > 0 {
		log.Printf("[HISTORY] ERROR: v4: %d of %d ops failed: %v", failed, len(batch), err)
		h.stats.errors.Add(int64(failed))
		h.recordAdmissionError(fmt.Errorf("write history: %w", err))
	}
}

// V4Verify checks every bucket of the index in dir. Other processes may have it open; their writes wait while a file
// is read.
func V4Verify(dir string) (V4Stats, error) {
	unlock, err := lockV3InitNoWait(filepath.Join(dir, V3InitLockFile), false)
	if err != nil {
		return V4Stats{}, err
	}
	ver, err := readV3Version(dir)
	if err == nil && (ver == nil || !ver.IsV4()) {
		err = fmt.Errorf("%s holds no v4 index: %w", dir, os.ErrNotExist)
	}
	var x *v4Index
	if err == nil {
		x, err = openV4Index(dir, ver, unlock)
	}
	if err != nil {
		unlock()
		return V4Stats{}, err
	}
	st, err := x.verify()
	return st, errors.Join(err, x.close())
}
