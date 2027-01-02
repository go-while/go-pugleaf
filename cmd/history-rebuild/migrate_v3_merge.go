package main

// -v3-migrate pass 2: sort each bucket, merge the records of each key, write the v3 rows in key
// order.

import (
	"bufio"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/history"
)

// v3Sink takes the merged rows in ascending key order
type v3Sink interface {
	putLoc(k uint64, v []byte) error
	putRej(k uint64, day int64) error
}

// v3LocSet is a list of locations with a map index once it grows
type v3LocSet struct {
	locs []history.Location
	idx  map[int64]int
}

func (s *v3LocSet) reset() {
	s.locs = s.locs[:0]
	s.idx = nil
}

func (s *v3LocSet) find(gid int64) int {
	if s.idx != nil {
		if i, ok := s.idx[gid]; ok {
			return i
		}
		return -1
	}
	for i := range s.locs {
		if s.locs[i].GroupID == gid {
			return i
		}
	}
	return -1
}

func (s *v3LocSet) add(l history.Location) {
	s.locs = append(s.locs, l)
	switch {
	case s.idx != nil:
		s.idx[l.GroupID] = len(s.locs) - 1
	case len(s.locs) > 32:
		s.idx = make(map[int64]int, 2*len(s.locs))
		for i, x := range s.locs {
			s.idx[x.GroupID] = i
		}
	}
}

// v3KeyFold collects the records of one key. Its size is bounded by the groups of the key, not by
// the number of records, so a long run of one key can be streamed through it.
type v3KeyFold struct {
	k        uint64
	h2       uint64
	shared   bool
	v2       v3LocSet // v2 locations in token order, first token per group
	gdb      v3LocSet // group DB locations
	rej      bool
	rejDay   int64
	conflict bool
}

func (f *v3KeyFold) reset(r v3Rec) {
	f.k, f.h2 = r.k, r.h2
	f.shared, f.rej, f.rejDay, f.conflict = false, false, 0, false
	f.v2.reset()
	f.gdb.reset()
}

func (f *v3KeyFold) add(r v3Rec, m *v3Merger) {
	if r.h2 != f.h2 {
		f.shared = true
	}
	gid := int64(r.gid)
	switch {
	case r.gid == 0:
		if !f.rej || r.num > f.rejDay {
			f.rejDay = r.num
		}
		f.rej = true
	case r.order < v3OrderGroupDB:
		if f.v2.find(gid) < 0 {
			f.v2.add(history.Location{GroupID: gid, ArticleNum: r.num})
		}
	default:
		i := f.gdb.find(gid)
		if i < 0 {
			f.gdb.add(history.Location{GroupID: gid, ArticleNum: r.num})
			return
		}
		cur := f.gdb.locs[i].ArticleNum
		switch {
		case r.num == cur || r.num == 0:
		case cur == 0:
			f.gdb.locs[i].ArticleNum = r.num
		default:
			keep := max(cur, r.num)
			m.st.NumConflicts++
			if m.loggedConflicts < v3MaxLogged {
				m.loggedConflicts++
				log.Printf("%s key %016x group %d: group DB numbers %d and %d, keeping %d", v3Log, f.k, gid, cur, r.num, keep)
			}
			f.gdb.locs[i].ArticleNum = keep
		}
	}
}

// result merges: v2 locations first (their order), the group DB number wins (fills 0), then the
// group DB locations of groups v2 lacks, sorted by group id
func (f *v3KeyFold) result(st *v3MigrateStats) []history.Location {
	out := make([]history.Location, 0, len(f.v2.locs)+len(f.gdb.locs))
	out = append(out, f.v2.locs...)
	for i := range out {
		j := f.gdb.find(out[i].GroupID)
		if j < 0 {
			continue
		}
		n := f.gdb.locs[j].ArticleNum
		switch {
		case n <= 0 || n == out[i].ArticleNum:
		case out[i].ArticleNum == 0:
			st.NumsFilled++
			out[i].ArticleNum = n
		default:
			st.NumsChanged++
			out[i].ArticleNum = n
		}
	}
	extra := len(out)
	for _, l := range f.gdb.locs {
		if f.v2.find(l.GroupID) < 0 {
			out = append(out, l)
		}
	}
	sort.Slice(out[extra:], func(a, b int) bool { return out[extra+a].GroupID < out[extra+b].GroupID })
	st.LocsAdded += int64(len(out) - extra)
	return out
}

// v3Merger turns spill files into rows
type v3Merger struct {
	ctx             context.Context
	workDir         string
	memRecs         int64
	sink            v3Sink
	st              *v3MigrateStats
	fold            v3KeyFold
	recs            []v3Rec
	loggedShared    int
	loggedConflicts int
}

func v3CmpRec(a, b v3Rec) int {
	if c := cmp.Compare(a.k, b.k); c != 0 {
		return c
	}
	if c := cmp.Compare(a.h2, b.h2); c != 0 {
		return c
	}
	return cmp.Compare(a.order, b.order)
}

// processSpill writes the rows of one spill file covering the top `bits` key bits. A file that fits
// in -mem (and covers at least 12 bits) is sorted in RAM; a larger one is split by the next 4 key
// bits, unless all its records have one key: then it is streamed.
func (m *v3Merger) processSpill(path string, bits int) error {
	if err := m.ctx.Err(); err != nil {
		return err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Size()%v3RecSize != 0 {
		return fmt.Errorf("%s: size %d is not a multiple of %d", path, fi.Size(), v3RecSize)
	}
	n := fi.Size() / v3RecSize
	if n == 0 {
		return nil
	}
	if bits >= 12 && n <= m.memRecs {
		return m.sortAndMerge(path, n)
	}
	first, single := true, true
	var k0 uint64
	if err := v3ReadRecs(path, func(r v3Rec) error {
		if first {
			k0, first = r.k, false
		} else if r.k != k0 {
			single = false
			return errV3StopScan
		}
		return nil
	}); err != nil && !errors.Is(err, errV3StopScan) {
		return err
	}
	if single {
		m.st.StreamedKeys++
		log.Printf("%s key %016x: %d records over the -mem budget: streamed", v3Log, k0, n)
		return m.stream(path)
	}
	if bits+4 > 64 {
		return fmt.Errorf("%s: cannot split further", path)
	}
	return m.split(path, bits)
}

var errV3StopScan = errors.New("stop scan")

// split writes the records into 16 files by the next 4 key bits and processes them in order
func (m *v3Merger) split(path string, bits int) error {
	m.st.SubSplits++
	dir := filepath.Join(m.workDir, fmt.Sprintf("split%02d", bits))
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	shift := uint(64 - bits - 4)
	var files [16]*os.File
	var bufs [16]*bufio.Writer
	closeAll := func() {
		for _, f := range files {
			if f != nil {
				_ = f.Close()
			}
		}
	}
	for i := range files {
		f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("s%x.spill", i)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			closeAll()
			return err
		}
		files[i] = f
		bufs[i] = bufio.NewWriterSize(f, 64<<10)
	}
	var b [v3RecSize]byte
	err := v3ReadRecs(path, func(r v3Rec) error {
		r.put(b[:])
		_, err := bufs[(r.k>>shift)&0xf].Write(b[:])
		return err
	})
	for i, f := range files {
		ferr := bufs[i].Flush()
		if cerr := f.Close(); ferr == nil {
			ferr = cerr
		}
		files[i] = nil
		if err == nil {
			err = ferr
		}
	}
	if err != nil {
		return err
	}
	for i := 0; i < 16; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("s%x.spill", i))
		if err := m.processSpill(sub, bits+4); err != nil {
			return err
		}
		if err := os.Remove(sub); err != nil {
			return err
		}
	}
	return os.Remove(dir)
}

// sortAndMerge loads a spill file, sorts it by (key, second hash, source order) and merges per key
func (m *v3Merger) sortAndMerge(path string, n int64) error {
	if int64(cap(m.recs)) < n {
		m.recs = make([]v3Rec, 0, n)
	}
	recs := m.recs[:0]
	if err := v3ReadRecs(path, func(r v3Rec) error {
		recs = append(recs, r)
		return nil
	}); err != nil {
		return err
	}
	slices.SortFunc(recs, v3CmpRec)
	for i, r := range recs {
		if i == 0 || r.k != m.fold.k {
			if i > 0 {
				if err := m.emit(); err != nil {
					return err
				}
			}
			m.fold.reset(r)
		}
		m.fold.add(r, m)
	}
	m.recs = recs[:0]
	return m.emit()
}

// stream merges a spill file whose records all have one key, in file order
func (m *v3Merger) stream(path string) error {
	first := true
	if err := v3ReadRecs(path, func(r v3Rec) error {
		if first {
			m.fold.reset(r)
			first = false
		}
		m.fold.add(r, m)
		return nil
	}); err != nil {
		return err
	}
	return m.emit()
}

// emit writes the folded key: a loc row when it has locations (its reject is dropped), else a
// rej row
func (m *v3Merger) emit() error {
	f := &m.fold
	if f.shared {
		m.st.SharedKeys++
		if m.loggedShared < v3MaxLogged {
			m.loggedShared++
			log.Printf("%s key %016x is shared by different message-ids: their locations are merged", v3Log, f.k)
		}
	}
	locs := f.result(m.st)
	if len(locs) > 0 {
		if f.rej {
			m.st.RejectsDropped++
		}
		m.st.LocRows++
		return m.sink.putLoc(f.k, history.V3EncodeLocs(locs))
	}
	if f.rej {
		m.st.RejRows++
		return m.sink.putRej(f.k, f.rejDay)
	}
	return nil
}

// v3FileWriter appends rows in ascending key order to one hist3_X.sqlite3.new
type v3FileWriter struct {
	ctx      context.Context
	path     string
	file     int
	db       *sql.DB
	conn     *sql.Conn
	tx       *sql.Tx
	insLoc   *sql.Stmt // prepared per transaction
	insRej   *sql.Stmt
	inTx     int
	last     uint64
	haveLast bool
	locRows  int64
	rejRows  int64
}

const v3RowsPerTx = 1 << 20

// newV3FileWriter: the writer uses a background context (a cancellable one makes the driver start a
// goroutine per statement); the merger checks for interrupts between spill files.
func newV3FileWriter(path string, file int) (*v3FileWriter, error) {
	ctx := context.Background()
	db, err := sql.Open("sqlite3", v3DSN(path, ""))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	w := &v3FileWriter{ctx: ctx, path: path, file: file, db: db}
	if w.conn, err = db.Conn(ctx); err != nil {
		w.abort()
		return nil, err
	}
	// page size before the first table; no journal and no syncs while bulk loading (a crash
	// leaves a partial .new that a re-run removes)
	for _, q := range []string{
		fmt.Sprintf("PRAGMA page_size = %d", history.V3PageSize),
		"PRAGMA journal_mode = OFF",
		"PRAGMA synchronous = OFF",
		"PRAGMA cache_size = -65536",
		history.V3SchemaLoc,
		history.V3SchemaRej,
	} {
		if _, err := w.conn.ExecContext(ctx, q); err != nil {
			w.abort()
			return nil, fmt.Errorf("%s: %s: %w", path, q, err)
		}
	}
	return w, nil
}

// next checks the key order and the file, and opens a transaction when needed
func (w *v3FileWriter) next(k uint64) error {
	if int(k>>60) != w.file {
		return fmt.Errorf("key %016x does not belong to file %x", k, w.file)
	}
	if w.haveLast && k <= w.last {
		return fmt.Errorf("key %016x after %016x: not ascending", k, w.last)
	}
	w.last, w.haveLast = k, true
	if w.tx == nil {
		tx, err := w.conn.BeginTx(w.ctx, nil)
		if err != nil {
			return err
		}
		w.tx = tx
		if w.insLoc, err = tx.PrepareContext(w.ctx, "INSERT INTO loc(k, v) VALUES(?, ?)"); err != nil {
			return err
		}
		if w.insRej, err = tx.PrepareContext(w.ctx, "INSERT INTO rej(k, day) VALUES(?, ?)"); err != nil {
			return err
		}
	}
	return nil
}

func (w *v3FileWriter) afterRow() error {
	if w.inTx++; w.inTx >= v3RowsPerTx {
		return w.commit()
	}
	return nil
}

func (w *v3FileWriter) commit() error {
	if w.tx == nil {
		return nil
	}
	err := w.tx.Commit() // closes the statements of the transaction
	w.tx, w.inTx, w.insLoc, w.insRej = nil, 0, nil, nil
	return err
}

func (w *v3FileWriter) putLoc(k uint64, v []byte) error {
	if err := w.next(k); err != nil {
		return err
	}
	if _, err := w.insLoc.ExecContext(w.ctx, int64(k), v); err != nil {
		return err
	}
	w.locRows++
	return w.afterRow()
}

func (w *v3FileWriter) putRej(k uint64, day int64) error {
	if err := w.next(k); err != nil {
		return err
	}
	if _, err := w.insRej.ExecContext(w.ctx, int64(k), day); err != nil {
		return err
	}
	w.rejRows++
	return w.afterRow()
}

// finish: commit, index, WAL, verify, close, no -wal left, fsync
func (w *v3FileWriter) finish() error {
	if err := w.commit(); err != nil {
		w.abort()
		return err
	}
	if err := w.finishOpen(); err != nil {
		w.abort()
		return fmt.Errorf("%s: %w", w.path, err)
	}
	err := w.conn.Close()
	if cerr := w.db.Close(); err == nil {
		err = cerr
	}
	w.conn, w.db = nil, nil
	if err != nil {
		return fmt.Errorf("close %s: %w", w.path, err)
	}
	if k, err := v3PathKind(w.path + "-wal"); err != nil {
		return err
	} else if k != 0 {
		return fmt.Errorf("%s-wal still exists after close", w.path)
	}
	if err := v3RemoveIfExists(w.path + "-shm"); err != nil {
		return err
	}
	return v3FsyncFile(w.path)
}

func (w *v3FileWriter) finishOpen() error {
	ctx := w.ctx
	if _, err := w.conn.ExecContext(ctx, history.V3SchemaRejDay); err != nil {
		return err
	}
	var mode string
	if err := w.conn.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("journal_mode is %q, want wal", mode)
	}
	var ps int
	if err := w.conn.QueryRowContext(ctx, "PRAGMA page_size").Scan(&ps); err != nil {
		return err
	}
	if ps != history.V3PageSize {
		return fmt.Errorf("page_size %d, want %d", ps, history.V3PageSize)
	}
	var check string
	if err := w.conn.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return fmt.Errorf("quick_check: %s", check)
	}
	var nLoc, nRej int64
	if err := w.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM loc").Scan(&nLoc); err != nil {
		return err
	}
	if err := w.conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM rej").Scan(&nRej); err != nil {
		return err
	}
	if nLoc != w.locRows || nRej != w.rejRows {
		return fmt.Errorf("rows loc %d rej %d, wrote %d and %d", nLoc, nRej, w.locRows, w.rejRows)
	}
	return nil
}

// abort closes without finishing (the partial file stays for a re-run to remove)
func (w *v3FileWriter) abort() {
	if w.tx != nil {
		_ = w.tx.Rollback() // closes the statements of the transaction
		w.tx, w.insLoc, w.insRej = nil, nil, nil
	}
	if w.conn != nil {
		_ = w.conn.Close()
		w.conn = nil
	}
	if w.db != nil {
		_ = w.db.Close()
		w.db = nil
	}
}

// pass2File writes hist3_X.sqlite3.new from the spill files of file f, then its done marker. The
// spill is read only while spill.done in the work directory names this run, salt, sources and
// history directory (the work directory is also locked for the whole job).
func (m *v3Migration) pass2File(ctx context.Context, f int) error {
	if kv, ok := m.readSpillDone(); !ok || kv["levels"] != strconv.Itoa(m.levels) {
		return fmt.Errorf("%s: the spill in %s is not the one of this run (spill.done missing, or of another run or history directory): not reading it; run again",
			history.V3NewFileName(f), m.workDir)
	}
	start := time.Now()
	newp := filepath.Join(m.hd, history.V3NewFileName(f))
	if err := v3RemoveDBFiles(newp); err != nil {
		return err
	}
	w, err := newV3FileWriter(newp, f)
	if err != nil {
		return err
	}
	mg := &v3Merger{ctx: ctx, workDir: m.workDir, memRecs: m.memRecs, sink: w, st: m.st}
	idxs, bits := v3SpillBuckets(m.levels, f)
	last := time.Now()
	for j, idx := range idxs {
		if err := mg.processSpill(filepath.Join(m.workDir, v3SpillName(m.levels, idx)), bits); err != nil {
			w.abort()
			return fmt.Errorf("%s: %w", history.V3NewFileName(f), err)
		}
		if m.o.crashAt == "pass2" && f == m.o.crashFile && j == 0 {
			w.abort()
			return errV3SimulatedCrash
		}
		if time.Since(last) >= v3ProgressEvery {
			last = time.Now()
			log.Printf("%s pass 2: %s bucket %d/%d, %d loc rows, %d rej rows, %.0f rows/s", v3Log, history.V3NewFileName(f),
				j+1, len(idxs), w.locRows, w.rejRows, float64(w.locRows+w.rejRows)/time.Since(start).Seconds())
		}
	}
	if err := w.finish(); err != nil {
		return err
	}
	if err := v3WriteFileAtomic(m.hd, history.V3DoneFileName(f), m.doneMarker(f, w.locRows, w.rejRows), 0600); err != nil {
		return err
	}
	m.done[f] = true
	for _, idx := range idxs {
		if err := v3RemoveIfExists(filepath.Join(m.workDir, v3SpillName(m.levels, idx))); err != nil {
			return err
		}
	}
	fi, err := os.Stat(newp)
	if err != nil {
		return err
	}
	log.Printf("%s pass 2: %s done: %d loc rows, %d rej rows, %s in %v", v3Log, history.V3NewFileName(f),
		w.locRows, w.rejRows, formatBytes(uint64(fi.Size())), time.Since(start).Truncate(time.Second))
	return nil
}
