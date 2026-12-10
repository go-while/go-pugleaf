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

	v3NoFileNeed = 4096 + 256 // open files for the one-level spill plus the SQLite files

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
	dir     string
	levels  int
	skip    [history.V3NumFiles]bool
	files   []*os.File
	bufs    []*bufio.Writer
	records int64
	b       [v3RecSize]byte
}

func newV3Spill(dir string, levels int, skip [history.V3NumFiles]bool) (*v3Spill, error) {
	n, size := 4096, v3SpillBuf1
	if levels == 2 {
		n, size = 256, v3SpillBuf2
	}
	s := &v3Spill{dir: dir, levels: levels, skip: skip, files: make([]*os.File, n), bufs: make([]*bufio.Writer, n)}
	for f := 0; f < history.V3NumFiles; f++ {
		if skip[f] {
			continue
		}
		idxs, _ := v3SpillBuckets(levels, f)
		for _, idx := range idxs {
			fh, err := os.OpenFile(filepath.Join(dir, v3SpillName(levels, idx)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				s.abort()
				return nil, err
			}
			s.files[idx] = fh
			s.bufs[idx] = bufio.NewWriterSize(fh, size)
		}
	}
	return s, nil
}

func (s *v3Spill) add(r v3Rec) error {
	if s.skip[int(r.k>>60)] {
		return nil
	}
	r.put(s.b[:])
	if _, err := s.bufs[v3SpillIndex(s.levels, r.k)].Write(s.b[:]); err != nil {
		return err
	}
	s.records++
	return nil
}

// close flushes, fsyncs and closes every spill file (a reused spill must survive a crash)
func (s *v3Spill) close() error {
	for i, fh := range s.files {
		if fh == nil {
			continue
		}
		err := s.bufs[i].Flush()
		if err == nil {
			err = fh.Sync()
		}
		if cerr := fh.Close(); err == nil {
			err = cerr
		}
		s.files[i] = nil
		if err != nil {
			s.abort()
			return fmt.Errorf("spill file %s: %w", fh.Name(), err)
		}
	}
	return nil
}

func (s *v3Spill) abort() {
	for i, fh := range s.files {
		if fh != nil {
			_ = fh.Close()
			s.files[i] = nil
		}
	}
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
	sp, err := newV3Spill(m.workDir, m.levels, m.done)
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
	m.st.SpillRecords = sp.records
	if err := v3FsyncDir(m.workDir); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "pugleaf-history v3 spill\nrun-id %s\nsalt-sha256 %s\nsources %s\nlevels %d\n", m.runID, m.saltHash, m.srcHash, m.levels)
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
