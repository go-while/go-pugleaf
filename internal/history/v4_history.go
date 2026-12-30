package history

// History index v4 behind the History API: open, lookups and the writer's flush.

import (
	"errors"
	"fmt"
	"log"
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

// IsV4 reports whether the index runs in v4 mode.
func (h *History) IsV4() bool { return h != nil && h.enabled && (h.v4 != nil || h.IsRemote()) }

// v4Lookup returns the group ids of messageID: nil when it is not known, empty for a remembered reject
func (h *History) v4Lookup(messageID string) (groups []int64, found bool, err error) {
	locs, err := h.v4LookupLocations(messageID)
	if locs == nil {
		return nil, false, err
	}
	groups = make([]int64, 0, len(locs))
	for _, l := range locs {
		groups = append(groups, l.GroupID)
	}
	return groups, true, nil
}

func (h *History) v4LookupLocations(messageID string) ([]Location, error) {
	if h.IsRemote() {
		m, err := h.remoteBatch(h.remote.ctx, []string{messageID})
		return m[messageID], err
	}
	h.stats.lookups.Add(1)
	locs, found, err := h.v4.lookupLocs(V3Key(h.v4.salt[:], messageID))
	switch {
	case err != nil:
		return nil, h.v3ReadErr("lookup", err)
	case !found:
		return nil, nil
	case locs == nil:
		locs = []Location{}
	}
	h.stats.duplicates.Add(1)
	return locs, nil
}

func (h *History) v4LookupLocationsBatch(messageIDs []string) (map[string][]Location, error) {
	if h.IsRemote() {
		return h.remoteBatch(h.remote.ctx, messageIDs)
	}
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
	var salt []byte
	if h.IsRemote() {
		info, e := h.remote.identify(h.remote.ctx, true)
		if e != nil {
			h.finishKeyBatch(len(batch), len(batch), e)
			return
		}
		salt = info.Salt
	} else {
		salt = h.v4.salt[:]
	}
	for _, op := range batch {
		o := v4Op{kind: op.op, k: op.key, value: uint32(op.groupID)}
		switch op.op {
		case opAddKey:
			o.kind = opAdd
		case opRemoveKey:
			o.kind = opRemove
		default:
			o.k = V3Key(salt, op.messageID)
		}
		if op.articleNum < 0 || op.articleNum >= 1<<32 {
			failed++
			err = fmt.Errorf("v4 article number %d outside uint32", op.articleNum)
			continue
		}
		if op.articleNum > 0 {
			o.num = uint32(op.articleNum)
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
	var n int
	var werr error
	if h.IsRemote() {
		if len(ops) > 0 {
			n, werr = h.remote.write(h.remote.ctx, ops, true)
		}
	} else {
		n, werr = h.v4.write(ops)
	}
	failed += n
	if werr != nil {
		err = werr
	}
	h.finishKeyBatch(len(batch), failed, err)
}

func (h *History) finishKeyBatch(total, failed int, err error) {
	h.stats.committed.Add(int64(total - failed))
	if failed > 0 {
		log.Printf("[HISTORY] ERROR: %d of %d ops failed: %v", failed, total, err)
		h.stats.errors.Add(int64(failed))
		if h.IsRemote() {
			h.admissionErr.CompareAndSwap(nil, &err)
		} else {
			h.recordAdmissionError(fmt.Errorf("write history: %w", err))
		}
	}
}
