package history

// History index v4: open, lookups, journal, writer, reject prune, verify. The format is in v4_format.go.
//
// Locks. A process holds history.init.lock shared as long as the index is open; a build holds it exclusively. Writes
// run under wmu (goroutines of this process) and then the exclusive flock on the journal (other processes).
//
// A write (writeLocked): change the images of the buckets in memory, append one batch record to the journal, fsync it,
// write the buckets into the tables, append the record that says so. The tables are fsynced only by the checkpoint,
// which then empties the journal. jEnd is the end of the last batch this process knows to be in the tables; it never
// moves past a batch whose table writes failed.
//
// Catch-up, before every write and at open: when the journal is not as this process left it, read what is new and
// replay a batch that is not marked as written (its writer died or failed). Every batch since the last checkpoint is
// replayed when the page cache may be gone: another boot id in the journal header, or none. A replay fsyncs the
// journal first and writes each bucket once, with the last value of every word, so a lookup never sees an older state.
// Without a boot id (not Linux) every open does that.
//
// Lookups take no lock. A bucket whose checksum does not match is either being written (read again) or was left half
// written by a killed process: then the lookup runs the catch-up, too. Only a lookup that needs two buckets, because
// the home bucket has spilled, takes the write lock: one write can change both.
//
// Assumption about the disk, as in SQLite: a power loss leaves a sector old or new and does not change bytes nobody
// wrote. Replay checks the checksum of every bucket it repaired and leaves a bucket that is still wrong unreadable.

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	v4CheckpointInterval = 30 * time.Second
	v4CheckpointBytes    = 64 << 20
	v4ChunkOps           = 4096 // ops per batch record: bounds the bucket images in memory
	v4PruneBuckets       = 256  // buckets per prune portion
	v4ReadRetries        = 5
	v4SampleBuckets      = 2 // buckets per file read at open to estimate the load
)

// v4Table is one open table file
type v4Table struct {
	v4Geom
	f *os.File
}

func (t *v4Table) buckets() uint64           { return 1 << t.b }
func (t *v4Table) next(bucket uint64) uint64 { return (bucket + 1) & (t.buckets() - 1) }

// v4Op is one write: opAdd, opRemove (value = group id) or opReject (value = day)
type v4Op struct {
	kind  uint8
	k     int64
	value uint32
	num   uint32 // opAdd: article number, 0 = unknown
}

type v4Index struct {
	salt      [V3SaltSize]byte
	bsize     int
	tables    [V3NumFiles]*v4Table
	jnl       *os.File
	unlockDir func() // releases history.init.lock
	bootID    [16]byte
	bufs      sync.Pool // *v4Bucket

	wmu      sync.Mutex // guards the fields below and every write
	jEnd     int64      // the journal up to here is in the tables; 0 = not known, read it all
	jSeq     uint64
	batch    uint64 // highest batch number seen
	opened   bool   // the first catch-up is done: the machine did not reboot since
	redoAll  bool   // a checkpoint failed: replay every batch before the next one
	lastCkpt time.Time

	// testStop (tests only) is called at the named steps of a write; an error ends the write there
	testStop func(step string) error
}

func (x *v4Index) stop(step string) error {
	if x.testStop == nil {
		return nil
	}
	return x.testStop(step)
}

// v4BootUnsure in the journal header: a checkpoint failed, every process replays all batches
var v4BootUnsure = [16]byte(bytes.Repeat([]byte{0xff}, 16))

func (x *v4Index) offset(bucket uint64) int64 { return int64(bucket+1) * int64(x.bsize) }

// v4BootID is the kernel's boot id, all zero when it is not known
func v4BootID() (id [16]byte) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return id
	}
	raw, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(string(b)), "-", ""))
	if err == nil && len(raw) == len(id) {
		copy(id[:], raw)
	}
	return id
}

// openV4Index opens the index that VERSION ver describes. The caller holds history.init.lock shared; the index
// takes it over (unlockDir) when the open succeeds.
func openV4Index(dir string, ver *V3Version, unlockDir func()) (*v4Index, error) {
	x := &v4Index{salt: ver.Salt, bsize: ver.BucketSize, bootID: v4BootID(), lastCkpt: time.Now()}
	x.bufs.New = func() any { p := make(v4Bucket, x.bsize); return &p }
	err := x.openFiles(dir)
	if err == nil {
		err = x.locked(func() error { return nil })
	}
	if err != nil {
		x.closeFiles()
		return nil, fmt.Errorf("history v4: %w", err)
	}
	x.opened, x.unlockDir = true, unlockDir
	return x, nil
}

func (x *v4Index) openFiles(dir string) (err error) {
	if x.jnl, err = os.OpenFile(filepath.Join(dir, V4JournalFile), os.O_RDWR, 0); err != nil {
		return err
	}
	saltID := v4SaltID(x.salt)
	for i := range x.tables {
		f, err := os.OpenFile(filepath.Join(dir, V4FileName(i)), os.O_RDWR, 0)
		if err != nil {
			return err
		}
		x.tables[i] = &v4Table{f: f}
		buf := make([]byte, v4HeaderLen)
		if _, err := f.ReadAt(buf, 0); err != nil {
			return fmt.Errorf("%s: read header: %w", f.Name(), err)
		}
		h, err := v4DecodeHeader(buf)
		if err != nil {
			return fmt.Errorf("%s: %w", f.Name(), err)
		}
		if h.file != i || h.bucketSize != x.bsize || h.saltID != saltID {
			return fmt.Errorf("%s does not belong to this index (file %d, %d-byte buckets, or another salt)", f.Name(), h.file, h.bucketSize)
		}
		x.tables[i].v4Geom = h.v4Geom
		if st, err := f.Stat(); err != nil {
			return err
		} else if want := x.offset(x.tables[i].buckets()); st.Size() != want {
			return fmt.Errorf("%s has %d bytes instead of %d", f.Name(), st.Size(), want)
		}
	}
	return nil
}

func (x *v4Index) closeFiles() {
	for _, t := range x.tables {
		if t != nil {
			_ = t.f.Close()
		}
	}
	if x.jnl != nil {
		_ = x.jnl.Close()
	}
}

// close writes a checkpoint and closes the files. A failed checkpoint loses nothing: the journal stays.
func (x *v4Index) close() error {
	err := x.locked(func() error {
		if x.jEnd <= v4JournalHeaderLen {
			return nil
		}
		return x.checkpoint()
	})
	x.wmu.Lock()
	defer x.wmu.Unlock()
	x.closeFiles()
	x.unlockDir()
	return err
}

// locked runs fn as the only writer of the index, after a catch-up
func (x *v4Index) locked(fn func() error) error {
	x.wmu.Lock()
	defer x.wmu.Unlock()
	if err := flockExclusive(x.jnl); err != nil {
		return fmt.Errorf("lock %s: %w", x.jnl.Name(), err)
	}
	defer funlock(x.jnl)
	if err := x.catchUp(); err != nil {
		return err
	}
	return fn()
}

// catchUp brings the tables and this process up to date with the journal
func (x *v4Index) catchUp() error {
	st, err := x.jnl.Stat()
	if err != nil {
		return err
	}
	buf := make([]byte, v4JournalHeaderLen)
	if _, err := x.jnl.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read journal header: %w", err)
	}
	h, ok := v4DecodeJournalHeader(buf)
	if !ok {
		if st.Size() > v4JournalHeaderLen {
			return fmt.Errorf("%s: damaged header (rebuild the index with history-rebuild)", x.jnl.Name())
		}
		// new, or stopped inside a checkpoint: the tables were durable before it emptied the journal
		return x.startJournal(h.seq)
	}
	all := x.redoAll || h.bootID == v4BootUnsure || !x.opened && (h.bootID != x.bootID || x.bootID == [16]byte{})
	from := x.jEnd
	switch {
	case all, x.jEnd == 0, x.jSeq != h.seq:
		from = v4JournalHeaderLen
	case x.jEnd == st.Size():
		return nil
	}
	return x.recover(h.seq, from, st.Size(), all)
}

// recover replays the journal from offset from: the batches not marked as written, or all of them (after a
// possible loss of the page cache, followed by a checkpoint). Cut off an unfinished tail only if no valid
// record follows it. Replaying a prefix across an interior fault can roll back a newer table entry.
func (x *v4Index) recover(seq uint64, from, size int64, all bool) error {
	buf := make([]byte, max(size-from, 0))
	if _, err := x.jnl.ReadAt(buf, from); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read journal: %w", err)
	}
	batches := make(map[uint64][]v4Entry)
	var numbers []uint64 // of batches, in journal order
	end := from
	for {
		n, entries, length := v4DecodeRecord(seq, buf[end-from:])
		if length == 0 {
			if off, ok := x.findLaterRecord(seq, buf[end-from:]); ok {
				return fmt.Errorf("%s: damaged journal at offset %d before valid record at %d (rebuild the index with history-rebuild)", x.jnl.Name(), end, end+off)
			}
			break
		}
		end += int64(length)
		x.batch = max(x.batch, n)
		if len(entries) > 0 {
			batches[n] = entries
			numbers = append(numbers, n)
		} else if !all {
			delete(batches, n)
		}
	}
	var entries []v4Entry
	for _, n := range numbers {
		entries = append(entries, batches[n]...)
	}
	if len(entries) > 0 {
		log.Printf("[HISTORY] v4: replaying %d batches of the journal (%d changes, all=%v)", len(batches), len(entries), all)
		// the record may exist only in the page cache of a machine that is about to lose power
		if err := x.jnl.Sync(); err != nil {
			return fmt.Errorf("sync journal: %w", err)
		}
		if err := x.replay(entries); err != nil {
			return fmt.Errorf("replay journal: %w", err)
		}
	}
	if end < size {
		log.Printf("[HISTORY] v4: cutting an unfinished record of %d bytes off the journal", size-end)
		if err := x.jnl.Truncate(end); err != nil {
			return fmt.Errorf("cut journal: %w", err)
		}
	}
	if all {
		x.jSeq, x.jEnd = seq, end
		return x.checkpoint()
	}
	for n := range batches {
		if err := x.markWritten(seq, n, &end); err != nil {
			return err
		}
	}
	x.jSeq, x.jEnd = seq, end // together, and only now: an end belongs to its sequence
	return nil
}

func v4AllZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// findLaterRecord reports whether a checksum-valid record follows an unreadable record at the start of rem.
// Both record headers and entries are 16 bytes, so later records stay 16-byte aligned even if a damaged length
// is wrong. To avoid O(N^2) CRC hashing over a large unfinished tail (e.g. file=1 entries whose upper pos bytes
// decode as 16 MiB), completion markers (size 0) are checked everywhere in O(N), while non-empty records are
// checked at the declared next boundary, at the exact end of rem, or for small records (<= 4 KiB) within a
// linear budget; records over 4 KiB in the middle are not scanned when the damaged length is also wrong.
//
// Because markWritten does not fsync, an ordinary power loss during the next batch's fsync can leave one or
// more 16-byte marker slots all zero while the unacknowledged final batch record behind them is complete.
// An all-zero gap before a non-empty record ending at the exact end of rem is therefore treated as an
// unfinished tail (returns false) so recovery cuts it off as before.
func (x *v4Index) findLaterRecord(seq uint64, rem []byte) (int64, bool) {
	if len(rem) < 2*v4RecordHeaderLen {
		return 0, false
	}
	isLostMarkerTail := func(off, sz int) bool {
		return sz > 0 && off+v4RecordHeaderLen+sz == len(rem) && v4AllZero(rem[:off])
	}
	validEntry := func(p []byte) bool {
		e := v4Entry{pos: binary.LittleEndian.Uint64(p[v4RecordHeaderLen:])}
		file, bucket, word := e.at()
		return file < len(x.tables) && bucket < x.tables[file].buckets() && word < x.bsize/8
	}
	validAt := func(off int) (int, bool) {
		p := rem[off:]
		if len(p) < v4RecordHeaderLen {
			return 0, false
		}
		sz := int(binary.LittleEndian.Uint32(p[4:]))
		batch := binary.LittleEndian.Uint64(p[8:])
		n := v4RecordHeaderLen + sz
		if batch == 0 || sz > v4MaxRecord || sz%v4EntryLen != 0 || len(p) < n {
			return 0, false
		}
		if sz > 0 && !validEntry(p) {
			return 0, false
		}
		return sz, v4RecordSum(seq, p[:n]) == binary.LittleEndian.Uint32(p)
	}
	// Check the declared next record boundary first (handles a damaged payload or CRC with intact length).
	if decl := int(binary.LittleEndian.Uint32(rem[4:])); decl <= v4MaxRecord && decl%v4EntryLen == 0 {
		if next := v4RecordHeaderLen + decl; next+v4RecordHeaderLen <= len(rem) {
			if sz, ok := validAt(next); ok {
				if isLostMarkerTail(next, sz) {
					return 0, false
				}
				return int64(next), true
			}
		}
	}
	budget := max(int64(4<<20), int64(len(rem))*4)
	for off := v4RecordHeaderLen; off+v4RecordHeaderLen <= len(rem); off += v4EntryLen {
		p := rem[off:]
		sz := int(binary.LittleEndian.Uint32(p[4:]))
		batch := binary.LittleEndian.Uint64(p[8:])
		n := v4RecordHeaderLen + sz
		if batch == 0 || sz > v4MaxRecord || sz%v4EntryLen != 0 || len(p) < n {
			continue
		}
		if sz == 0 {
			if v4RecordSum(seq, p[:v4RecordHeaderLen]) == binary.LittleEndian.Uint32(p) {
				return int64(off), true
			}
			continue
		}
		if off+n != len(rem) && sz > 4096 {
			continue
		}
		if !validEntry(p) || budget < int64(n) {
			continue
		}
		budget -= int64(n)
		if v4RecordSum(seq, p[:n]) == binary.LittleEndian.Uint32(p) {
			if isLostMarkerTail(off, sz) {
				return 0, false
			}
			return int64(off), true
		}
	}
	return 0, false
}

// markWritten appends the record "batch n is in the tables" at *end
func (x *v4Index) markWritten(seq, n uint64, end *int64) error {
	rec := v4EncodeRecord(seq, n, nil)
	if _, err := x.jnl.WriteAt(rec, *end); err != nil {
		return fmt.Errorf("write journal: %w", err)
	}
	*end += int64(len(rec))
	return nil
}

// replay writes the last value of every word in entries into the tables, each bucket once
func (x *v4Index) replay(entries []v4Entry) error {
	slices.SortStableFunc(entries, func(a, b v4Entry) int { return cmp.Compare(a.pos, b.pos) })
	img := make(v4Bucket, x.bsize)
	for i := 0; i < len(entries); {
		file, bucket, _ := entries[i].at()
		if file >= len(x.tables) || bucket >= x.tables[file].buckets() {
			return fmt.Errorf("entry for bucket %d of file %x: no such bucket", bucket, file)
		}
		t := x.tables[file]
		if _, err := t.f.ReadAt(img, x.offset(bucket)); err != nil {
			return err
		}
		for ; i < len(entries); i++ {
			f, b, word := entries[i].at()
			if f != file || b != bucket {
				break
			}
			if word >= len(img)/8 {
				return fmt.Errorf("entry for word %d of a bucket", word)
			}
			img.setWord(word, entries[i].value)
		}
		if !img.valid() {
			log.Printf("[HISTORY] ERROR: v4 file %x bucket %d is damaged beyond the journal: lookups of its ids will fail (rebuild the index)", file, bucket)
		}
		if _, err := t.f.WriteAt(img, x.offset(bucket)); err != nil {
			return err
		}
	}
	return nil
}

// checkpoint makes the tables durable, then empties the journal
func (x *v4Index) checkpoint() error {
	var wg sync.WaitGroup
	errs := make([]error, len(x.tables))
	for i, t := range x.tables {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = t.f.Sync()
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		// the kernel reports a failed write once and then forgets it, so a later fsync alone proves nothing
		x.redoAll, x.jEnd = true, 0
		_, werr := x.jnl.WriteAt(v4JournalHeader{seq: x.jSeq, bootID: v4BootUnsure}.encode(), 0)
		return errors.Join(fmt.Errorf("checkpoint: %w", err), werr)
	}
	if err := x.stop("tables synced"); err != nil {
		return err
	}
	return x.startJournal(x.jSeq)
}

// startJournal empties the journal and writes a header with a new sequence number. The old journal is gone for
// good before the header is written, so a header that did not make it to the disk means an empty journal.
func (x *v4Index) startJournal(seq uint64) error {
	h := v4JournalHeader{seq: max(seq+1, uint64(time.Now().UnixNano())), bootID: x.bootID}
	err := x.jnl.Truncate(0)
	if err == nil {
		err = x.jnl.Sync()
	}
	if err == nil {
		err = x.stop("journal emptied")
	}
	if err == nil {
		_, err = x.jnl.WriteAt(h.encode(), 0)
	}
	if err == nil {
		err = x.jnl.Sync()
	}
	if err != nil {
		x.jEnd = 0
		return fmt.Errorf("start journal: %w", err)
	}
	x.jSeq, x.jEnd, x.redoAll, x.lastCkpt = h.seq, v4JournalHeaderLen, false, time.Now()
	return nil
}

// read reads a bucket into p. On a wrong checksum it reads again (another process may be writing the bucket), then
// runs the catch-up (a killed process may have left it half written).
func (x *v4Index) read(t *v4Table, bucket uint64, p v4Bucket) error {
	for try := 0; ; try++ {
		if _, err := t.f.ReadAt(p, x.offset(bucket)); err != nil {
			return err
		}
		switch {
		case p.valid():
			return nil
		case try < v4ReadRetries:
			time.Sleep(time.Millisecond)
		case try == v4ReadRetries:
			if err := x.locked(func() error { return nil }); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s bucket %d: wrong checksum (rebuild the index with history-rebuild)", filepath.Base(t.f.Name()), bucket)
		}
	}
}

// lookup returns the group ids stored for key k; found is also true for a remembered reject
func (x *v4Index) lookup(k int64) (groups []int64, found bool, err error) {
	locs, found, err := x.lookupLocs(k)
	for _, l := range locs {
		groups = append(groups, l.GroupID)
	}
	return groups, found, err
}

func (x *v4Index) lookupLocs(k int64) (groups []Location, found bool, err error) {
	t := x.tables[V3File(k)]
	bucket, fp := t.locate(k)
	buf := x.bufs.Get().(*v4Bucket)
	defer x.bufs.Put(buf)
	p := *buf
	scan := func(code uint8) {
		for i := 1; i < p.words(); i++ {
			s := p.word(i)
			if s == 0 {
				break
			}
			if s>>24 != fp {
				continue
			}
			switch c := v4Code(s); {
			case c == code:
				groups = append(groups, Location{GroupID: int64(v4Value(s)), ArticleNum: int64(p.num(i))})
				found = true
			case c == v4Reject && code == v4Location:
				found = true
			}
		}
	}
	if err := x.read(t, bucket, p); err != nil {
		return nil, false, err
	}
	if p.flags()&v4FlagSpilled == 0 {
		scan(v4Location)
		return groups, found, nil
	}
	err = x.locked(func() error {
		if err := x.readForWrite(t, bucket, p); err != nil {
			return err
		}
		scan(v4Location)
		if err := x.readForWrite(t, t.next(bucket), p); err != nil {
			return err
		}
		scan(v4Spilled)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return groups, found, nil
}

// v4Page is a bucket a write works on
type v4Page struct {
	bucket uint64
	img    v4Bucket
	used   int
	words  map[int]struct{} // changed words
}

func (p *v4Page) set(word int, v uint64) {
	p.img.setWord(word, v)
	p.words[word] = struct{}{}
}

// append adds a slot; the caller checked that there is room
func (p *v4Page) append(slot uint64, num uint32) {
	p.used++
	p.set(p.used, slot)
	p.setNum(p.used, num)
}

func (p *v4Page) setNum(i int, num uint32) {
	if p.img.num(i) != num {
		p.img.setNum(i, num)
		p.words[p.img.numWord(i)] = struct{}{}
	}
}

// remove empties a slot and moves the last one there, so the used slots stay together
func (p *v4Page) removeNumber(word int, num uint32) {
	if n := p.img.num(word); num == 0 || n == 0 || n == num {
		p.remove(word)
	}
}

func (p *v4Page) remove(word int) {
	p.set(word, p.img.word(p.used))
	p.setNum(word, p.img.num(p.used))
	p.set(p.used, 0)
	p.setNum(p.used, 0)
	p.used--
}

func (p *v4Page) full() bool { return p.used == p.img.words()-1 }

// find returns the word of the first slot with fingerprint fp and code, of group value unless that is 0; or 0
func (p *v4Page) find(fp uint64, code uint8, value uint32) int {
	for i := 1; i <= p.used; i++ {
		if s := p.img.word(i); s>>24 == fp && v4Code(s) == code && (value == 0 || v4Value(s) == value) {
			return i
		}
	}
	return 0
}

// v4Write collects the changes of one write to one table
type v4Write struct {
	x     *v4Index
	file  int
	t     *v4Table
	pages map[uint64]*v4Page

	failed int   // ops that failed
	err    error // the first reason
}

func (w *v4Write) page(bucket uint64) (*v4Page, error) {
	if p := w.pages[bucket]; p != nil {
		return p, nil
	}
	p := &v4Page{bucket: bucket, img: make(v4Bucket, w.x.bsize), words: make(map[int]struct{})}
	if err := w.x.readForWrite(w.t, bucket, p.img); err != nil {
		return nil, err
	}
	p.used = p.img.used()
	w.pages[bucket] = p
	return p, nil
}

// readForWrite reads a bucket under the write locks, while nobody else writes
func (x *v4Index) readForWrite(t *v4Table, bucket uint64, p v4Bucket) error {
	if _, err := t.f.ReadAt(p, x.offset(bucket)); err != nil {
		return err
	}
	if !p.valid() {
		return fmt.Errorf("%s bucket %d: wrong checksum (rebuild the index with history-rebuild)", filepath.Base(t.f.Name()), bucket)
	}
	return nil
}

// apply changes the images for one op with the v2 rules: an add replaces a remembered reject, a reject of an id with
// a location is a no-op, a remove takes the group's location. An error leaves the images as they were.
func (w *v4Write) apply(op v4Op) error {
	bucket, fp := w.t.locate(op.k)
	home, err := w.page(bucket)
	if err != nil {
		return err
	}
	var next *v4Page // only when a location spilled
	if home.img.flags()&v4FlagSpilled != 0 {
		if next, err = w.page(w.t.next(bucket)); err != nil {
			return err
		}
	}
	rej := home.find(fp, v4Reject, 0)
	switch op.kind {
	case opReject:
		slot := v4Slot(fp, op.value, v4Reject)
		switch {
		case home.find(fp, v4Location, 0) != 0 || next != nil && next.find(fp, v4Spilled, 0) != 0:
		case rej != 0:
			home.set(rej, slot)
		case home.full(): // not remembered: the peer can offer it again
		default:
			home.append(slot, 0)
		}
	case opRemove:
		if i := home.find(fp, v4Location, op.value); i != 0 {
			home.removeNumber(i, op.num)
		} else if next != nil {
			if i := next.find(fp, v4Spilled, op.value); i != 0 {
				next.removeNumber(i, op.num)
			}
		}
	case opAdd:
		slot := v4Slot(fp, op.value, v4Location)
		if i := home.find(fp, v4Location, op.value); i != 0 {
			if op.num != 0 { // a number is authoritative, as in v3
				home.setNum(i, op.num)
			}
			return nil
		}
		if next != nil {
			if i := next.find(fp, v4Spilled, op.value); i != 0 {
				if op.num != 0 {
					next.setNum(i, op.num)
				}
				return nil
			}
		}
		switch {
		case rej != 0:
			home.set(rej, slot)
			home.setNum(rej, op.num)
		case !home.full():
			home.append(slot, op.num)
		default:
			if next == nil {
				if next, err = w.page(w.t.next(bucket)); err != nil {
					return err
				}
			}
			if next.full() {
				return ErrV4Full
			}
			next.append(v4Slot(fp, op.value, v4Spilled), op.num)
			home.img.setFlags(home.img.flags() | v4FlagSpilled)
			home.words[0] = struct{}{}
		}
	}
	return nil
}

// write applies ops in chunks. Ops of one key keep their order. failed counts the ops that are not in the index
// (or may not be), err is the first reason.
func (x *v4Index) write(ops []v4Op) (failed int, err error) {
	slices.SortStableFunc(ops, func(a, b v4Op) int { return cmp.Compare(uint64(a.k), uint64(b.k)) })
	for chunk := range slices.Chunk(ops, v4ChunkOps) {
		n := 0
		cerr := x.locked(func() (err error) {
			n, err = x.writeLocked(chunk)
			return err
		})
		if cerr != nil && n == 0 {
			n = len(chunk)
		}
		failed += n
		if err == nil {
			err = cerr
		}
	}
	return failed, err
}

// writeLocked writes one chunk, the files in parallel. failed > 0 with an error: these ops failed, the others are
// written; failed 0 with an error: the whole chunk failed.
func (x *v4Index) writeLocked(ops []v4Op) (failed int, err error) {
	var writes []*v4Write
	var wg sync.WaitGroup
	for len(ops) > 0 {
		file, n := V3File(ops[0].k), 1
		for n < len(ops) && V3File(ops[n].k) == file {
			n++
		}
		w := &v4Write{x: x, file: file, t: x.tables[file], pages: make(map[uint64]*v4Page)}
		part := ops[:n]
		writes, ops = append(writes, w), ops[n:]
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.applyAll(part)
		}()
	}
	wg.Wait()
	for _, w := range writes {
		failed += w.failed
		if err == nil {
			err = w.err
		}
	}
	if cerr := x.commit(writes); cerr != nil {
		return 0, cerr
	}
	return failed, err
}

func (w *v4Write) applyAll(ops []v4Op) {
	for _, op := range ops {
		if err := w.apply(op); err != nil {
			w.failed++
			if w.err == nil {
				w.err = fmt.Errorf("file %x: %w", w.file, err)
			}
		}
	}
}

// commit makes the changes of writes durable in the journal and writes them into the tables. After an error jEnd
// still points before the batch, so the next catch-up finds out what is missing.
func (x *v4Index) commit(writes []*v4Write) error {
	var entries []v4Entry
	for _, w := range writes {
		for b, p := range w.pages {
			if len(p.words) == 0 {
				delete(w.pages, b)
				continue
			}
			p.img.seal()
			p.words[0] = struct{}{}
			for word := range p.words { // word(word) reads any 8 bytes of the bucket, numbers included
				entries = append(entries, v4Entry{v4Pos(w.file, p.bucket, word), p.img.word(word)})
			}
		}
	}
	if len(entries) == 0 {
		return nil
	}
	batch := x.batch + 1
	rec := v4EncodeRecord(x.jSeq, batch, entries)
	if _, err := x.jnl.WriteAt(rec, x.jEnd); err != nil {
		return fmt.Errorf("write journal: %w", err)
	}
	if err := x.stop("journal written"); err != nil {
		return err
	}
	if err := x.jnl.Sync(); err != nil {
		// the record may be lost: take it out, so that no later batch stands behind a bad one
		return errors.Join(fmt.Errorf("sync journal: %w", err), x.jnl.Truncate(x.jEnd))
	}
	if err := x.stop("journal synced"); err != nil {
		return err
	}
	var wg sync.WaitGroup
	errs := make([]error, len(writes))
	for i, w := range writes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = w.writeTable()
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("write table: %w", err)
	}
	end := x.jEnd + int64(len(rec))
	if err := x.markWritten(x.jSeq, batch, &end); err != nil {
		log.Printf("[HISTORY] WARN: v4: %v (the next write replays the batch)", err)
		return nil
	}
	x.batch, x.jEnd = batch, end
	if x.jEnd >= v4CheckpointBytes || time.Since(x.lastCkpt) >= v4CheckpointInterval {
		if err := x.checkpoint(); err != nil {
			log.Printf("[HISTORY] ERROR: v4: %v (the journal is kept)", err)
		}
	}
	return nil
}

func (w *v4Write) writeTable() error {
	for _, b := range slices.Sorted(maps.Keys(w.pages)) { // in file order: cheaper for the disk
		p := w.pages[b]
		if _, err := w.t.f.WriteAt(p.img, w.x.offset(p.bucket)); err != nil {
			return err
		}
		if err := w.x.stop("bucket written"); err != nil {
			return err
		}
	}
	return nil
}

// prune removes the rejects older than day from the buckets of one portion of a file
func (x *v4Index) prune(file, portion int, day int64) (deleted int64, err error) {
	t := x.tables[file]
	err = x.locked(func() error {
		w := &v4Write{x: x, file: file, t: t, pages: make(map[uint64]*v4Page)}
		first := uint64(portion) * v4PruneBuckets
		for b := first; b < min(first+v4PruneBuckets, t.buckets()); b++ {
			p, err := w.page(b)
			if err != nil {
				return err
			}
			for i := p.used; i > 0; i-- { // backwards: remove moves a slot this loop has checked
				if s := p.img.word(i); v4Code(s) == v4Reject && int64(v4Value(s)) < day {
					p.remove(i)
					deleted++
				}
			}
			if len(p.words) == 0 {
				delete(w.pages, b)
			}
		}
		return x.commit([]*v4Write{w})
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// prunePortions is the number of prune portions of a file
func (x *v4Index) prunePortions(file int) int {
	return int((x.tables[file].buckets() + v4PruneBuckets - 1) / v4PruneBuckets)
}

// load estimates how full the index is from a few buckets of every file
func (x *v4Index) load() (float64, error) {
	p := make(v4Bucket, x.bsize)
	used, slots := 0, 0
	for _, t := range x.tables {
		for i := uint64(0); i < v4SampleBuckets; i++ {
			if err := x.read(t, i*t.buckets()/v4SampleBuckets, p); err != nil {
				return 0, err
			}
			used += p.used()
			slots += p.words() - 1
		}
	}
	return float64(used) / float64(slots), nil
}

// V4Stats is the result of a full check
type V4Stats struct {
	Buckets, Slots            uint64
	Locations, Spilled        uint64 // Locations includes the spilled ones
	Rejects                   uint64
	BadChecksum               uint64
	BadSlots                  uint64 // after an empty slot, without a code, or a location without a group
	LostSpills                uint64 // spilled locations whose home bucket does not say so: lookups miss them
	MinFPBits, MaxLog2Buckets uint
	FullBuckets, SpilledFlags uint64
	BucketSize                int
}

// Damaged reports whether the check found damage
func (s V4Stats) Damaged() bool { return s.BadChecksum+s.BadSlots+s.LostSpills > 0 }

// verify checks every bucket, one file at a time under the write lock
func (x *v4Index) verify() (V4Stats, error) {
	st := V4Stats{BucketSize: x.bsize, MinFPBits: v4FPBits}
	for _, t := range x.tables {
		st.MinFPBits, st.MaxLog2Buckets = min(st.MinFPBits, t.fpBits), max(st.MaxLog2Buckets, t.b)
		if err := x.locked(func() error { return x.verifyTable(t, &st) }); err != nil {
			return st, fmt.Errorf("history v4: verify %s: %w", filepath.Base(t.f.Name()), err)
		}
	}
	return st, nil
}

func (x *v4Index) verifyTable(t *v4Table, st *V4Stats) error {
	r := io.NewSectionReader(t.f, x.offset(0), x.offset(t.buckets())-x.offset(0))
	buf := make([]byte, 256*x.bsize)
	last := make(v4Bucket, x.bsize)
	if err := x.readForWrite(t, t.buckets()-1, last); err != nil {
		clear(last) // counted below
	}
	spilled := last.flags()&v4FlagSpilled != 0 // of the bucket before
	for left := t.buckets(); left > 0; {
		n := min(left, 256)
		left -= n
		part := buf[:int(n)*x.bsize]
		if _, err := io.ReadFull(r, part); err != nil {
			return err
		}
		for p := range slices.Chunk(part, x.bsize) {
			spilled = st.count(v4Bucket(p), spilled)
		}
	}
	return nil
}

// count adds one bucket; spilled is the flag of the bucket before, the result that of this one
func (st *V4Stats) count(p v4Bucket, spilled bool) bool {
	st.Buckets++
	if !p.valid() {
		st.BadChecksum++
	}
	used := p.used()
	st.Slots += uint64(used)
	if used == p.words()-1 {
		st.FullBuckets++
	}
	for i := 1; i < p.words(); i++ {
		s := p.word(i)
		switch code := v4Code(s); {
		case i > used && s == 0:
		case i > used, code == 0, code != v4Reject && v4Value(s) == 0:
			st.BadSlots++
		case code == v4Reject:
			st.Rejects++
		default:
			st.Locations++
			if code == v4Spilled {
				st.Spilled++
				if !spilled {
					st.LostSpills++
				}
			}
		}
	}
	if p.flags()&v4FlagSpilled != 0 {
		st.SpilledFlags++
		return true
	}
	return false
}
