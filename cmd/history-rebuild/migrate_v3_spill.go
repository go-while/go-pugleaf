package main

// -v3-migrate pass 1: spill records into bucket files by the top key bits.

import (
	"bufio"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/binary"
	"fmt"
	"hash"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
)

const (
	// v3RecSize is the size of one spill record: key 8 + second hash 8 + article number (or reject
	// day) 8 + group id 4 + source order 4 bytes.
	v3RecSize = 32

	v3OrderGroupDB uint32 = 1 << 31   // group DB location (v2 locations use their token index)
	v3OrderReject  uint32 = 1<<32 - 1 // reject (group id 0)

	v3SpillBuf1 = 16 << 10 // write buffer per spill file, one level (4096 x 16 KiB = 64 MiB)
	v3SpillBuf2 = 64 << 10 // two levels (256 x 64 KiB = 16 MiB)
)

// v3Rec is one spill record
type v3Rec struct {
	k     uint64 // V3Key as unsigned
	h2    uint64 // bytes 8..15 of the same MD5: tells apart different message-ids with one key
	num   int64  // article number (0 = unknown), or the reject day
	gid   uint32 // group id, 0 = reject
	order uint32 // v2 token index, v3OrderGroupDB or v3OrderReject
}

func (r *v3Rec) put(b []byte) {
	binary.LittleEndian.PutUint64(b[0:], r.k)
	binary.LittleEndian.PutUint64(b[8:], r.h2)
	binary.LittleEndian.PutUint64(b[16:], uint64(r.num))
	binary.LittleEndian.PutUint32(b[24:], r.gid)
	binary.LittleEndian.PutUint32(b[28:], r.order)
}

func v3GetRec(b []byte) v3Rec {
	return v3Rec{
		k:     binary.LittleEndian.Uint64(b[0:]),
		h2:    binary.LittleEndian.Uint64(b[8:]),
		num:   int64(binary.LittleEndian.Uint64(b[16:])),
		gid:   binary.LittleEndian.Uint32(b[24:]),
		order: binary.LittleEndian.Uint32(b[28:]),
	}
}

// v3Hasher computes the key (as history.V3Key) and the second hash with one MD5
type v3Hasher struct {
	salt []byte
	h    hash.Hash
	sum  [md5.Size]byte
}

func newV3Hasher(salt []byte) *v3Hasher { return &v3Hasher{salt: salt, h: md5.New()} }

func (x *v3Hasher) key(id []byte) (k, h2 uint64) {
	x.h.Reset()
	x.h.Write(x.salt)
	x.h.Write(id)
	s := x.h.Sum(x.sum[:0])
	return binary.BigEndian.Uint64(s[0:8]), binary.BigEndian.Uint64(s[8:16])
}

// v3SpillName is the name of spill file idx (levels 1: 12-bit bucket, 2: 8-bit first level)
func v3SpillName(levels, idx int) string {
	if levels == 1 {
		return fmt.Sprintf("b%03x.spill", idx)
	}
	return fmt.Sprintf("a%02x.spill", idx)
}

// v3SpillIndex is the spill file of key k
func v3SpillIndex(levels int, k uint64) int {
	if levels == 1 {
		return int(k >> 52)
	}
	return int(k >> 56)
}

// v3SpillBuckets lists the spill files of v3 file f in key order and the key bits they cover
func v3SpillBuckets(levels, f int) (idxs []int, bits int) {
	if levels == 1 {
		for i := 0; i < 256; i++ {
			idxs = append(idxs, f<<8|i)
		}
		return idxs, 12
	}
	for i := 0; i < 16; i++ {
		idxs = append(idxs, f<<4|i)
	}
	return idxs, 8
}

// v3RecSink takes spill records (the spill files, or a test)
type v3RecSink interface {
	add(r v3Rec) error
}

// v3Spill writes records into the spill files; files of v3 files already done get nothing
type v3Spill struct {
	levels  int
	skip    [history.V3NumFiles]bool
	bf      *v3BucketFiles
	records int64
	b       [v3RecSize]byte
}

// newV3Spill creates the spill files of every v3 file not done; at most maxOpen of them are open
// at once (v3SpillOpenBudget)
func newV3Spill(dir string, levels int, skip [history.V3NumFiles]bool, maxOpen int) (*v3Spill, error) {
	n, size := 4096, v3SpillBuf1
	if levels == 2 {
		n, size = 256, v3SpillBuf2
	}
	paths := make([]string, n)
	for f := 0; f < history.V3NumFiles; f++ {
		if skip[f] {
			continue
		}
		idxs, _ := v3SpillBuckets(levels, f)
		for _, idx := range idxs {
			paths[idx] = filepath.Join(dir, v3SpillName(levels, idx))
		}
	}
	bf, err := newV3BucketFiles(paths, size, maxOpen)
	if err != nil {
		return nil, err
	}
	return &v3Spill{levels: levels, skip: skip, bf: bf}, nil
}

func (s *v3Spill) add(r v3Rec) error {
	if s.skip[int(r.k>>60)] {
		return nil
	}
	r.put(s.b[:])
	if err := s.bf.write(v3SpillIndex(s.levels, r.k), s.b[:]); err != nil {
		return err
	}
	s.records++
	return nil
}

// close flushes, fsyncs and closes every spill file (a reused spill must survive a crash)
func (s *v3Spill) close() error { return s.bf.close(true) }

func (s *v3Spill) abort() { s.bf.abort() }

// maxOpen is the largest number of spill files that were open at once
func (s *v3Spill) maxOpen() int { return s.bf.peak }

// v3BucketFiles appends to many bucket files, each through its own buffer, with at most maxOpen
// of them open at once: a buffer that runs full opens its file (O_APPEND) and, when maxOpen files
// are open, the file opened first is closed. Every file is created (empty) up front. With a high
// enough open file limit every file stays open until close; with a low one the buckets take
// turns, so a job never needs more descriptors than the limit allows (round-0 review finding C).
type v3BucketFiles struct {
	paths    []string // "" = no file at this index
	files    []*os.File
	bufs     []*bufio.Writer
	unsynced []bool // closed after a write and not fsynced since
	open     []int  // indexes with an open file, oldest first
	maxOpen  int
	peak     int
}

func newV3BucketFiles(paths []string, bufSize, maxOpen int) (*v3BucketFiles, error) {
	b := &v3BucketFiles{
		paths:    paths,
		files:    make([]*os.File, len(paths)),
		bufs:     make([]*bufio.Writer, len(paths)),
		unsynced: make([]bool, len(paths)),
		maxOpen:  max(maxOpen, 1),
	}
	for i, p := range paths {
		if p == "" {
			continue
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("spill file %s: %w", p, err)
		}
		b.bufs[i] = bufio.NewWriterSize(v3BucketSink{b: b, i: i}, bufSize)
	}
	return b, nil
}

// v3BucketSink is the io.Writer under the buffer of bucket i
type v3BucketSink struct {
	b *v3BucketFiles
	i int
}

func (s v3BucketSink) Write(p []byte) (int, error) {
	f, err := s.b.file(s.i)
	if err != nil {
		return 0, err
	}
	return f.Write(p)
}

// file returns the open file of bucket i, opening it (and closing the oldest open one) as needed
func (b *v3BucketFiles) file(i int) (*os.File, error) {
	if f := b.files[i]; f != nil {
		return f, nil
	}
	for len(b.open) >= b.maxOpen {
		j := b.open[0]
		b.open = b.open[1:]
		err := b.files[j].Close()
		b.files[j] = nil
		b.unsynced[j] = true
		if err != nil {
			return nil, fmt.Errorf("spill file %s: %w", b.paths[j], err)
		}
	}
	f, err := os.OpenFile(b.paths[i], os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return nil, err
	}
	b.files[i] = f
	b.unsynced[i] = false // the fsync of this descriptor at close covers the earlier writes
	b.open = append(b.open, i)
	b.peak = max(b.peak, len(b.open))
	return f, nil
}

// write appends p to bucket i (through its buffer)
func (b *v3BucketFiles) write(i int, p []byte) error {
	_, err := b.bufs[i].Write(p)
	return err
}

// close flushes every buffer and closes every file; with sync every file written to is fsynced
// first (files closed earlier are opened once more for that, one at a time)
func (b *v3BucketFiles) close(sync bool) error {
	for i, w := range b.bufs {
		if w == nil {
			continue
		}
		if err := w.Flush(); err != nil {
			b.abort()
			return fmt.Errorf("spill file %s: %w", b.paths[i], err)
		}
	}
	for len(b.open) > 0 {
		i := b.open[0]
		b.open = b.open[1:]
		f := b.files[i]
		b.files[i] = nil
		var err error
		if sync {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			b.abort()
			return fmt.Errorf("spill file %s: %w", b.paths[i], err)
		}
	}
	if !sync {
		return nil
	}
	for i, todo := range b.unsynced {
		if !todo {
			continue
		}
		f, err := os.OpenFile(b.paths[i], os.O_WRONLY|os.O_APPEND, 0)
		if err == nil {
			err = f.Sync()
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			return fmt.Errorf("spill file %s: %w", b.paths[i], err)
		}
		b.unsynced[i] = false
	}
	return nil
}

// abort closes the open files without flushing
func (b *v3BucketFiles) abort() {
	for _, i := range b.open {
		if f := b.files[i]; f != nil {
			_ = f.Close()
			b.files[i] = nil
		}
	}
	b.open = nil
}

const (
	// v3FDHeadroom is the number of descriptors kept free beside the spill files: the 16 SQLite
	// files a job holds (the locked v2 or hist3 files, or the read-only hist3 opens of -trim, each
	// with -wal and -shm), a group DB, the file being written, sort runs, the standard streams
	// and the Go runtime
	v3FDHeadroom = 96
	// v3MinSpillOpen is the fewest spill files a job keeps open at once; with less room it refuses
	v3MinSpillOpen = 4
	// v3FDInUseUnknown stands for the descriptors this process holds where they can not be counted
	v3FDInUseUnknown = 64
)

// the open file limit, its raise and the count of open descriptors (tests replace them)
var (
	v3NoFileLimitFn = v3NoFileLimit
	v3RaiseNoFileFn = v3RaiseNoFile
	v3OpenFDsFn     = v3OpenFDs
)

// v3SpillRoom raises the soft RLIMIT_NOFILE (up to the hard limit) towards want spill files plus
// the descriptors this process holds and v3FDHeadroom, and returns the room left for spill files
// (want when no limit is known), the limit, the descriptors held and the limit that would fit all
func v3SpillRoom(want int) (avail int64, lim uint64, inUse int, need uint64) {
	inUse = v3OpenFDsFn()
	if inUse < 0 {
		inUse = v3FDInUseUnknown
	}
	need = uint64(want + inUse + v3FDHeadroom)
	if _, err := v3RaiseNoFileFn(need); err != nil {
		log.Printf("%s RLIMIT_NOFILE: %v", v3Log, err)
	}
	lim = v3NoFileLimitFn()
	if lim == 0 {
		return int64(want), 0, inUse, need // no limit known (or none)
	}
	return int64(lim) - int64(inUse) - v3FDHeadroom, lim, inUse, need
}

// v3SpillOpenBudget returns how many of want spill files may be open at once (v3SpillRoom): want
// when the limit allows, else what is left of the soft limit. It refuses when fewer than
// v3MinSpillOpen fit, naming the hard limit needed.
func v3SpillOpenBudget(want int) (int, error) {
	avail, lim, inUse, need := v3SpillRoom(want)
	if avail >= int64(want) {
		return want, nil
	}
	if avail < v3MinSpillOpen {
		return 0, fmt.Errorf("the open file limit (RLIMIT_NOFILE %d, after raising the soft limit to the hard limit) leaves no room for the spill files: "+
			"this process holds %d descriptors and keeps %d for SQLite files; raise the hard limit to at least %d (%d for all %d spill files at once), "+
			"e.g. ulimit -Hn / ulimit -n in the shell or LimitNOFILE= in a systemd unit, and run again",
			lim, inUse, v3FDHeadroom, inUse+v3FDHeadroom+v3MinSpillOpen, need, want)
	}
	log.Printf("%s RLIMIT_NOFILE %d: at most %d of the %d spill files are open at once (a hard limit of %d keeps all open)", v3Log, lim, avail, want, need)
	return int(avail), nil
}

// v3Pass1 reads the sources and hands records to out
type v3Pass1 struct {
	st     *v3MigrateStats
	out    v3RecSink
	hx     *v3Hasher
	migDay int64
	seen   v3LocSet
	logged int
	last   time.Time
}

// v2Row spills one v2 row. Tokens in token order; a group listed twice keeps its first token; a
// reject token gives a reject record; a row without a usable token gives a reject record of the
// migration day.
func (p *v3Pass1) v2Row(mid, ng []byte) error {
	if len(mid) == 0 {
		p.st.V2EmptyIDs++
		return nil
	}
	p.st.V2Rows++
	k, h2 := p.hx.key(mid)
	p.seen.reset()
	usable := false
	idx := uint32(0)
	csv := string(ng)
	for len(csv) > 0 {
		var part string
		part, csv, _ = strings.Cut(csv, ",")
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if len(part) > 1 && part[0] == 'r' { // reject token, as history.IsRejectToken
			day, err := strconv.ParseInt(part[1:], 10, 64)
			if err != nil {
				p.st.V2BadTokens++
				continue
			}
			if err := p.out.add(v3Rec{k: k, h2: h2, num: day, order: v3OrderReject}); err != nil {
				return err
			}
			p.st.V2Rejects++
			usable = true
			continue
		}
		// "gid" or "gid:num", parsed as history.parseLocations does
		idStr, numStr, hasNum := strings.Cut(part, ":")
		gid, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || gid <= 0 || gid > math.MaxUint32 {
			p.st.V2BadTokens++
			continue
		}
		var num int64
		if hasNum {
			if n, err := strconv.ParseInt(numStr, 10, 64); err == nil && n > 0 {
				num = n
			}
		}
		if p.seen.find(gid) >= 0 {
			p.st.V2DupTokens++
			continue
		}
		p.seen.add(history.Location{GroupID: gid})
		if err := p.out.add(v3Rec{k: k, h2: h2, num: num, gid: uint32(gid), order: idx}); err != nil {
			return err
		}
		idx++
		p.st.V2Tokens++
		usable = true
	}
	if !usable {
		p.st.V2EmptyRows++
		if p.logged < v3MaxLogged {
			p.logged++
			log.Printf("%s v2 row without a usable token: %q (newsgroups %q): kept as a reject of day %d", v3Log, mid, ng, p.migDay)
		}
		return p.out.add(v3Rec{k: k, h2: h2, num: p.migDay, order: v3OrderReject})
	}
	return nil
}

// groupRow spills one group DB row
func (p *v3Pass1) groupRow(gid uint32, mid []byte, num int64) error {
	if len(mid) == 0 {
		p.st.GroupEmptyIDs++
		return nil
	}
	if num < 0 {
		num = 0
	}
	k, h2 := p.hx.key(mid)
	p.st.GroupRows++
	return p.out.add(v3Rec{k: k, h2: h2, num: num, gid: gid, order: v3OrderGroupDB})
}

func (p *v3Pass1) progress(what string) {
	if time.Since(p.last) < v3ProgressEvery {
		return
	}
	p.last = time.Now()
	el := time.Since(p.st.Start).Seconds()
	log.Printf("%s pass 1 (%s): %d v2 rows, %d group rows, %.0f rows/s", v3Log, what, p.st.V2Rows, p.st.GroupRows,
		float64(p.st.V2Rows+p.st.GroupRows)/el)
}

// pass1 spills every v2 row (read inside the exclusive transactions) and every group DB row
func (m *v3Migration) pass1(ctx context.Context) error {
	start := time.Now()
	sp, err := newV3Spill(m.workDir, m.levels, m.done, m.maxOpen)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			sp.abort()
		}
	}()
	p := &v3Pass1{st: m.st, out: sp, hx: newV3Hasher(m.salt[:]), migDay: m.st.MigrationDay, last: time.Now()}
	log.Printf("%s pass 1: spilling %d v2 files and %d group DBs into %s (%d level(s))", v3Log, m.v2Count, len(m.groups), m.workDir, m.levels)
	for _, l := range m.locks {
		if l == nil {
			continue
		}
		if err := p.v2File(ctx, l); err != nil {
			return err
		}
	}
	if m.o.crashAt == "pass1" {
		return errV3SimulatedCrash
	}
	for i, g := range m.groups {
		if fp := m.groupFP[i]; fp.missing || fp.noArticles {
			m.st.GroupsMissing++
			if m.o.Verbose {
				log.Printf("%s group %q (id %d): no group DB file or articles table", v3Log, g.Name, g.ID)
			}
			continue
		}
		if err := p.group(ctx, g); err != nil {
			return fmt.Errorf("group %q (%s): %w", g.Name, g.Path, err)
		}
		m.st.GroupsScanned++
	}
	if err := sp.close(); err != nil {
		return err
	}
	m.st.SpillRecords, m.st.SpillOpenMax = sp.records, sp.maxOpen()
	if err := v3FsyncDir(m.workDir); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "pugleaf-history v3 spill\nrun-id %s\nsalt-sha256 %s\nsources %s\nhistory %s\nlevels %d\n", m.runID, m.saltHash, m.srcHash, m.root, m.levels)
	for _, c := range m.st.v3Pass1Counters() {
		fmt.Fprintf(&b, "c.%s %d\n", c.name, *c.p)
	}
	if err := v3WriteFileAtomic(m.workDir, v3SpillDoneFile, b.String(), 0600); err != nil {
		return err
	}
	ok = true
	log.Printf("%s pass 1 done: %d v2 rows, %d group rows, %d records in %v", v3Log, m.st.V2Rows, m.st.GroupRows,
		sp.records, time.Since(start).Truncate(time.Second))
	return nil
}

// v2File spills the tables of one v2 file through its locked connection
func (p *v3Pass1) v2File(ctx context.Context, l *v3V2Lock) error {
	tables, err := v3V2Tables(ctx, l.conn)
	if err != nil {
		return fmt.Errorf("%s: list tables: %w", l.path, err)
	}
	for _, t := range tables {
		if err := p.v2Table(ctx, l.conn, t); err != nil {
			return fmt.Errorf("%s table %s: %w", l.path, t, err)
		}
	}
	return nil
}

// v3V2Tables lists the tables _00.._ff of a v2 file
func v3V2Tables(ctx context.Context, conn *sql.Conn) ([]string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name GLOB '_[0-9a-f][0-9a-f]' ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func (p *v3Pass1) v2Table(ctx context.Context, conn *sql.Conn, table string) error {
	// a cancellable context makes the driver start a goroutine per row: ctx is checked below
	rows, err := conn.QueryContext(context.Background(), `SELECT message_id, newsgroups FROM "`+table+`"`)
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var mid, ng sql.RawBytes
		if err := rows.Scan(&mid, &ng); err != nil {
			return err
		}
		if err := p.v2Row(mid, ng); err != nil {
			return err
		}
		if n++; n&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			p.progress("v2")
		}
	}
	return rows.Err()
}

// group spills the rows of one group DB (opened read-only)
func (p *v3Pass1) group(ctx context.Context, g v3Group) error {
	db, err := v3OpenGroupDB(g.Path)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := database.RetryableQuery(db, "SELECT message_id, article_num FROM articles")
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var mid sql.RawBytes
		var num sql.NullInt64
		if err := rows.Scan(&mid, &num); err != nil {
			return err
		}
		if err := p.groupRow(uint32(g.ID), mid, num.Int64); err != nil {
			return err
		}
		if n++; n&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			p.progress("group DBs")
		}
	}
	return rows.Err()
}

// v3ReadRecs calls fn for every record of a spill file, in file order
func v3ReadRecs(path string, fn func(r v3Rec) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, 32768*v3RecSize)
	for {
		n, err := io.ReadFull(f, buf)
		if n%v3RecSize != 0 {
			return fmt.Errorf("%s: truncated record", path)
		}
		for i := 0; i < n; i += v3RecSize {
			if ferr := fn(v3GetRec(buf[i : i+v3RecSize])); ferr != nil {
				return ferr
			}
		}
		switch err {
		case nil:
		case io.EOF, io.ErrUnexpectedEOF:
			return nil
		default:
			return err
		}
	}
}
