package history

// History index v3 writer (plan history-v3 section 4): per file one BEGIN IMMEDIATE transaction
// on the file's pinned connection reads the affected loc and rej rows, applies the ops in their
// original order with the v2 rules (V3ApplyAdd, V3ApplyRemove, the reject rules) and writes the
// changed rows sorted by key. SQLite serializes the writers of all processes, so no update is
// lost.

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sqlV3PutLoc = `INSERT INTO loc(k,v) VALUES(?1,?2) ON CONFLICT(k) DO UPDATE SET v=excluded.v`
	sqlV3DelLoc = `DELETE FROM loc WHERE k=?1`
	sqlV3PutRej = `INSERT INTO rej(k,day) VALUES(?1,?2) ON CONFLICT(k) DO UPDATE SET day=excluded.day`
	sqlV3DelRej = `DELETE FROM rej WHERE k=?1`
)

// v3InChunk bounds the keys of one IN list: numbered parameters ?1..?n, below SQLite's host
// parameter limit of old builds (999).
const v3InChunk = 500

// v3PadSizes are the statement shapes of the chunked reads: a chunk is padded to the next size
// by repeating its last key, so a few cached statements serve every batch.
var v3PadSizes = [...]int{1, 4, 16, 64, 256, v3InChunk}

// v3ReadQueries holds the read query of every pad size
var v3ReadQueries = func() map[int]string {
	m := make(map[int]string, len(v3PadSizes))
	for _, n := range v3PadSizes {
		m[n] = v3ReadQuery(n)
	}
	return m
}()

// v3ReadQuery selects the loc and rej rows of n keys (?1..?n): kind 1 = loc with its blob,
// kind 0 = rej with its day.
func v3ReadQuery(n int) string {
	var in strings.Builder
	for i := 1; i <= n; i++ {
		if i > 1 {
			in.WriteByte(',')
		}
		in.WriteByte('?')
		in.WriteString(strconv.Itoa(i))
	}
	return "SELECT 1, k, v FROM loc WHERE k IN (" + in.String() + ") UNION ALL SELECT 0, k, day FROM rej WHERE k IN (" + in.String() + ")"
}

func v3PadSize(n int) int {
	for _, size := range v3PadSizes {
		if n <= size {
			return size
		}
	}
	return v3InChunk
}

// v3Row is what a file holds for one key
type v3Row struct {
	blob   []byte
	hasLoc bool
	hasRej bool
	day    int64
}

// v3ReadChunks reads the rows of keys in chunks through query and adds them to out
func v3ReadChunks(keys []int64, query func(q string, args []any) (*sql.Rows, error), out map[int64]*v3Row) error {
	for rest := keys; len(rest) > 0; {
		n := min(len(rest), v3InChunk)
		size := v3PadSize(n)
		args := make([]any, size)
		for i := range args {
			args[i] = rest[min(i, n-1)]
		}
		rows, err := query(v3ReadQueries[size], args)
		if err != nil {
			return err
		}
		if err := v3ScanRows(rows, out); err != nil {
			return err
		}
		rest = rest[n:]
	}
	return nil
}

func v3ScanRows(rows *sql.Rows, out map[int64]*v3Row) error {
	defer rows.Close()
	for rows.Next() {
		var kind int
		var k int64
		var val any
		if err := rows.Scan(&kind, &k, &val); err != nil {
			return err
		}
		r := out[k]
		if r == nil {
			r = &v3Row{}
			out[k] = r
		}
		if kind == 1 {
			r.hasLoc = true
			switch b := val.(type) {
			case []byte:
				r.blob = b
			case string:
				r.blob = []byte(b)
			case nil:
				r.blob = nil
			default:
				r.blob = []byte{0} // not a blob: fails to decode
			}
		} else {
			r.hasRej = true
			r.day, _ = val.(int64)
		}
	}
	return rows.Err()
}

// v3Op is a queued op with its key
type v3Op struct {
	historyOp
	k int64
}

// v3State is the working state of one key during a transaction
type v3State struct {
	locs    []Location
	orig    []byte // stored blob
	hadLoc  bool
	rej     bool
	day     int64
	hadRej  bool
	origDay int64
	bad     error // stored blob does not decode: the key's ops fail, the row stays
}

func newV3State(r *v3Row) *v3State {
	s := &v3State{}
	if r == nil {
		return s
	}
	if r.hasLoc {
		locs, err := V3DecodeLocs(r.blob)
		if err != nil {
			s.bad = err
			return s
		}
		s.locs, s.orig, s.hadLoc = locs, r.blob, true
	}
	if r.hasRej {
		s.rej, s.hadRej, s.day, s.origDay = true, true, r.day, r.day
	}
	return s
}

// stmtRaw returns the cached statement for a complete query (v3), preparing it on first use
func (w *dbWriter) stmtRaw(query string) (*sql.Stmt, error) {
	key := "v3\x00" + query
	if stmt, ok := w.stmts[key]; ok {
		return stmt, nil
	}
	stmt, err := w.conn.PrepareContext(context.Background(), query)
	if err != nil {
		return nil, err
	}
	w.stmts[key] = stmt
	return stmt, nil
}

// queryRaw runs a cached read statement on the writer's connection
func (w *dbWriter) queryRaw(query string, args []any) (*sql.Rows, error) {
	stmt, err := w.stmtRaw(query)
	if err != nil {
		return nil, err
	}
	return stmt.Query(args...)
}

// flushV3 writes batch grouped by file (op order kept within a file), files in parallel
func (h *History) flushV3(batch []historyOp) {
	var perFile [V3NumFiles][]v3Op
	for _, op := range batch {
		k := op.key
		if op.op != opAddKey && op.op != opRemoveKey {
			k = h.v3.key(op.messageID)
		}
		i := V3File(k)
		perFile[i] = append(perFile[i], v3Op{historyOp: op, k: k})
	}
	var wg sync.WaitGroup
	for i := range perFile {
		ops := perFile[i]
		if len(ops) == 0 {
			continue
		}
		wg.Add(1)
		go func(dbIdx int, ops []v3Op) {
			defer wg.Done()
			committed, err := h.v3ExecFile(dbIdx, ops)
			if err != nil {
				log.Printf("[HISTORY] ERROR: dropping %d ops for database %x: %v", len(ops), dbIdx, err)
				h.stats.errors.Add(1)
				h.recordAdmissionError(fmt.Errorf("write history database %x: %w", dbIdx, err))
				return
			}
			h.stats.committed.Add(committed)
		}(i, ops)
	}
	wg.Wait()
}

// v3ExecFile writes the ops of one file in one transaction and returns the number of committed
// ops (no-ops included). Ops of a key whose stored blob does not decode fail: Errors, admission
// error, row left as it is.
func (h *History) v3ExecFile(dbIndex int, ops []v3Op) (committed int64, err error) {
	start := time.Now()
	w, err := h.writer(dbIndex)
	if err != nil {
		return 0, err
	}
	keys := make([]int64, 0, len(ops))
	for _, op := range ops {
		keys = append(keys, op.k)
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)

	// cache warm-up outside the transaction: the pages are read without holding the write lock
	if werr := v3ReadChunks(keys, w.queryRaw, make(map[int64]*v3Row, len(keys))); werr != nil && HistoryDEBUG {
		log.Printf("[HISTORY] warm-up read of database %x: %v", dbIndex, werr)
	}

	if err = h.beginWrite(dbIndex, w); err != nil {
		// the connection may be the problem (e.g. sql.ErrConnDone): drop it, the next flush opens a fresh one
		w.close()
		h.writers[dbIndex] = nil
		return 0, fmt.Errorf("failed to begin transaction: %v", err)
	}
	defer func() {
		if err != nil {
			if _, rerr := w.conn.ExecContext(context.Background(), "ROLLBACK"); rerr != nil {
				log.Printf("[HISTORY] ERROR: rollback failed: %v", rerr)
			}
			log.Printf("ERROR HISTORY Rolling back transaction due to error: %v", err)
			os.Exit(1) // as v2 (executeDBTransaction): a failed write transaction ends the process
		}
	}()

	rows := make(map[int64]*v3Row, len(keys))
	if err = v3ReadChunks(keys, w.queryRaw, rows); err != nil {
		err = fmt.Errorf("read rows of database %x: %v", dbIndex, err)
		return 0, err
	}
	state := make(map[int64]*v3State, len(keys))
	today := unixDay(h.now())
	for _, op := range ops {
		s := state[op.k]
		if s == nil {
			s = newV3State(rows[op.k])
			state[op.k] = s
			if s.bad != nil {
				log.Printf("[HISTORY] ERROR: database %x key %d: stored locations do not decode, its ops fail: %v", dbIndex, op.k, s.bad)
			}
		}
		if s.bad != nil {
			h.stats.errors.Add(1)
			h.recordAdmissionError(fmt.Errorf("history database %x key %d: %w", dbIndex, op.k, s.bad))
			continue
		}
		switch op.op {
		case opAdd, opAddKey:
			s.locs, _ = V3ApplyAdd(s.locs, op.groupID, op.articleNum)
			s.rej = false // an add replaces a remembered reject
		case opRemove, opRemoveKey:
			s.locs, _ = V3ApplyRemove(s.locs, op.groupID)
		case opReject:
			if len(s.locs) == 0 { // a reject of a message-id with locations is a no-op
				s.rej, s.day = true, today
			}
		default:
			err = fmt.Errorf("unknown history op %d", op.op)
			return 0, err
		}
		committed++
	}

	for _, k := range keys {
		s := state[k]
		if s == nil || s.bad != nil {
			continue
		}
		if err = h.v3WriteKey(w, k, s); err != nil {
			err = fmt.Errorf("database %x key %d: %v", dbIndex, k, err)
			return 0, err
		}
	}

	if _, err = w.conn.ExecContext(context.Background(), "COMMIT"); err != nil {
		err = fmt.Errorf("failed to commit transaction: %v", err)
		return 0, err
	}
	if HistoryDEBUG {
		log.Printf("[HISTORY] v3ExecFile: dbIndex=%d, committed %d ops (%d keys) in %v", dbIndex, committed, len(keys), time.Since(start))
	}
	return committed, nil
}

// v3WriteKey writes the rows of one key that changed
func (h *History) v3WriteKey(w *dbWriter, k int64, s *v3State) error {
	exec := func(query string, args ...any) error {
		stmt, err := w.stmtRaw(query)
		if err != nil {
			return err
		}
		_, err = stmt.Exec(args...)
		return err
	}
	if len(s.locs) == 0 {
		if s.hadLoc {
			if err := exec(sqlV3DelLoc, k); err != nil {
				return fmt.Errorf("delete loc: %v", err)
			}
		}
	} else if blob := V3EncodeLocs(s.locs); !s.hadLoc || !bytes.Equal(blob, s.orig) {
		if err := exec(sqlV3PutLoc, k, blob); err != nil {
			return fmt.Errorf("write loc: %v", err)
		}
	}
	switch {
	case s.rej && (!s.hadRej || s.day != s.origDay):
		if err := exec(sqlV3PutRej, k, s.day); err != nil {
			return fmt.Errorf("write rej: %v", err)
		}
	case !s.rej && s.hadRej:
		if err := exec(sqlV3DelRej, k); err != nil {
			return fmt.Errorf("delete rej: %v", err)
		}
	}
	return nil
}

// AddLocationByKey queues "the message-id with v3 key k is stored in groupID as articleNum (0 =
// unknown)", for maintenance tools that work on keys (v3 and v4 mode). Same rules and accounting
// as AddArticleAt; blocks when the queue is full.
func (h *History) AddLocationByKey(k, groupID, articleNum int64) error {
	return h.enqueueKey(opAddKey, k, groupID, articleNum)
}

// RemoveLocationByKey queues "the message-id with v3 key k is no longer stored in groupID"
// (v3 and v4 mode). As RemoveArticleAt, the group's location goes whatever number it holds.
func (h *History) RemoveLocationByKey(k, groupID, articleNum int64) error {
	return h.enqueueKey(opRemoveKey, k, groupID, articleNum)
}

func (h *History) enqueueKey(kind uint8, k, groupID, articleNum int64) error {
	if _, ok := h.KeyOf(""); !ok {
		return ErrHistoryNotV3
	}
	if groupID <= 0 {
		if n := h.invalidOps.Add(1); n <= 10 || n%10000 == 0 {
			log.Printf("[HISTORY] WARN: ignoring invalid key op=%d groupID=%d (invalid ops: %d)", kind, groupID, n)
		}
		return fmt.Errorf("history: invalid group id %d", groupID)
	}
	if err := h.acquireAdmission(nil); err != nil {
		return err
	}
	if !h.queueOp(historyOp{op: kind, key: k, groupID: groupID, articleNum: articleNum}) {
		return ErrHistoryClosed
	}
	return nil
}
