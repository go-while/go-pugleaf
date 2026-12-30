package history

// History index v4: writing a new table file from slots in bucket order (history-rebuild -v4-build).

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
)

// V4Builder writes one table file from entries in ascending key order.
type V4Builder struct {
	h      v4Header
	f      *os.File
	w      *bufio.Writer
	path   string
	cur    v4Bucket
	bucket uint64   // of cur
	used   int      // slots in cur
	spill  []uint64 // locations of cur that go to the next bucket
	spillN []uint32 // their numbers
	lastFP uint64   // of the last entry
	same   []uint64 // the last locations, as long as their fingerprint is lastFP
	rej    int      // word of the reject with lastFP; 0 = none
	Slots  uint64
	Merged uint64 // entries of different keys that are the same entry here, and rejects of a key with a location
}

// NewV4Builder creates path (a new file) for table file number file with 2^log2Buckets buckets.
func NewV4Builder(path string, file, bucketSize int, log2Buckets uint, salt [V3SaltSize]byte) (*V4Builder, error) {
	return newV4Builder(path, v4Header{v4Geom: v4Geom{b: log2Buckets, fpBits: v4FPBits}, bucketSize: bucketSize,
		file: file, saltID: v4SaltID(salt)})
}

func newV4Builder(path string, h v4Header) (*V4Builder, error) {
	if !V4ValidBucketSize(h.bucketSize) || h.b < 1 || h.b > V4MaxLog2Buckets {
		return nil, fmt.Errorf("history v4: no table of 2^%d buckets of %d bytes", h.b, h.bucketSize)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	b := &V4Builder{h: h, f: f, w: bufio.NewWriterSize(f, 1<<20), path: path, cur: make(v4Bucket, h.bucketSize)}
	header := make([]byte, h.bucketSize)
	copy(header, h.encode())
	if _, err := b.w.Write(header); err != nil {
		b.Abort()
		return nil, err
	}
	return b, nil
}

// AddLocation stores "key k is in group groupID".
func (b *V4Builder) AddLocation(k, groupID int64) error { return b.AddLocationAt(k, groupID, 0) }

// AddLocationAt is AddLocation with the article number.
func (b *V4Builder) AddLocationAt(k, groupID, num int64) error {
	if num < 0 || num >= 1<<32 {
		return fmt.Errorf("v4 article number %d outside uint32", num)
	}
	if groupID <= 0 || groupID > V4MaxGroupID {
		return fmt.Errorf("history v4: group id %d is outside 1..%d", groupID, V4MaxGroupID)
	}
	return b.add(k, uint32(groupID), v4Location, uint32(num))
}

// AddReject stores "key k was rejected on day".
func (b *V4Builder) AddReject(k, day int64) error {
	return b.add(k, uint32(min(max(day, 0), V4MaxGroupID)), v4Reject, 0)
}

func (b *V4Builder) add(k int64, value uint32, code uint8, num uint32) error {
	bucket, fp := b.h.locate(k)
	if V3File(k) != b.h.file {
		return fmt.Errorf("history v4: key %016x does not belong to file %x", uint64(k), b.h.file)
	}
	return b.put(bucket, v4Slot(fp, value, code), num)
}

// put adds a slot to its home bucket; the buckets must come in ascending order
func (b *V4Builder) put(bucket uint64, slot uint64, num uint32) error {
	if bucket < b.bucket {
		return fmt.Errorf("history v4: bucket %d after bucket %d", bucket, b.bucket)
	}
	for b.bucket < bucket {
		if err := b.flush(); err != nil {
			return err
		}
	}
	// v4 keeps fewer key bits than v3, so keys that follow each other can be one key here
	if fp := slot >> 24; fp != b.lastFP {
		b.lastFP, b.same, b.rej = fp, b.same[:0], 0
	}
	reject := v4Code(slot) == v4Reject
	switch {
	case reject && len(b.same) > 0, slices.Contains(b.same, slot):
		b.Merged++
		return nil
	case b.rej != 0:
		b.Merged++
		if reject {
			slot = max(slot, b.cur.word(b.rej))
		}
		b.cur.setWord(b.rej, slot)
		b.cur.setNum(b.rej, num)
	case b.used < b.cur.words()-1:
		b.used++
		b.cur.setWord(b.used, slot)
		b.cur.setNum(b.used, num)
		if reject {
			b.rej = b.used
		}
	case !reject:
		b.spill = append(b.spill, slot&^3|uint64(v4Spilled))
		b.spillN = append(b.spillN, num)
	default: // a reject can not spill: a location makes room
		i := b.used
		for i > 0 && v4Code(b.cur.word(i)) != v4Location {
			i--
		}
		if i == 0 {
			return ErrV4Full
		}
		b.spill = append(b.spill, b.cur.word(i)&^3|uint64(v4Spilled))
		b.spillN = append(b.spillN, b.cur.num(i))
		b.cur.setWord(i, slot)
		b.cur.setNum(i, num)
		b.rej = i
	}
	if !reject {
		b.same, b.rej = append(b.same, slot), 0
	}
	return nil
}

// flush writes the current bucket and starts the next one with the locations that spilled
func (b *V4Builder) flush() error {
	if len(b.spill) > 0 {
		b.cur.setFlags(v4FlagSpilled)
	}
	b.Slots += uint64(b.used)
	if b.used > 0 {
		b.cur.seal()
	}
	if _, err := b.w.Write(b.cur); err != nil {
		return err
	}
	clear(b.cur)
	b.bucket++
	b.used, b.same, b.rej = 0, b.same[:0], 0
	if len(b.spill) > b.cur.words()-1 {
		return ErrV4Full
	}
	for i, s := range b.spill {
		b.used++
		b.cur.setWord(b.used, s)
		b.cur.setNum(b.used, b.spillN[i])
	}
	b.spill, b.spillN = b.spill[:0], b.spillN[:0]
	return nil
}

// Finish writes the remaining buckets, fsyncs and closes the file.
func (b *V4Builder) Finish() (err error) {
	defer func() {
		if err != nil {
			b.Abort()
		}
	}()
	for b.bucket < 1<<b.h.b {
		if err := b.flush(); err != nil {
			return err
		}
	}
	if err := b.w.Flush(); err != nil {
		return err
	}
	if b.used > 0 { // the last bucket spilled into the first
		if err := b.wrap(); err != nil {
			return err
		}
	}
	if err := b.f.Sync(); err != nil {
		return err
	}
	return b.f.Close()
}

// wrap adds the slots in cur to bucket 0
func (b *V4Builder) wrap() error {
	first := make(v4Bucket, b.h.bucketSize)
	if _, err := b.f.ReadAt(first, int64(b.h.bucketSize)); err != nil {
		return err
	}
	n := first.used()
	if n+b.used > first.words()-1 {
		return ErrV4Full
	}
	for i := 1; i <= b.used; i++ {
		first.setWord(n+i, b.cur.word(i))
		first.setNum(n+i, b.cur.num(i))
	}
	b.Slots += uint64(b.used)
	first.seal()
	_, err := b.f.WriteAt(first, int64(b.h.bucketSize))
	return err
}

// Abort closes and removes the unfinished file.
func (b *V4Builder) Abort() {
	_ = b.f.Close()
	_ = os.Remove(b.path)
}

// V4Publish turns the finished files hist4_X.dat.new of dir into the v4 index of dir. VERSION is written last: until then
// the directory is what it was. The caller holds history.init.lock exclusively.
func V4Publish(dir string, ver V3Version) error {
	for i := range V3NumFiles {
		p := filepath.Join(dir, V4FileName(i))
		if err := os.Rename(p+".new", p); err != nil {
			return err
		}
	}
	jnl, err := os.OpenFile(filepath.Join(dir, V4JournalFile), os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	err = jnl.Sync()
	if cerr := jnl.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	if err := v3WriteFileAtomic(dir, V3VersionFile, V3FormatVersionFile(ver)); err != nil {
		return err
	}
	log.Printf("[HISTORY] v4 index created in %s", dir)
	return nil
}

// V4GrowAbove: V4Grow leaves an index alone that is less full than this
const V4GrowAbove = 0.5

// V4Grow doubles the buckets of the v4 index of dir, file by file, when it is more than half full or with always.
// Every file is replaced by a rename and is valid on its own; when a run was interrupted some files have twice the
// buckets of the others, and the next run does only those others. Remembered rejects and ids whose article is gone
// stay. The caller holds history.init.lock exclusively.
func V4Grow(ctx context.Context, dir string, always bool) error {
	x, err := v4OpenForBuild(dir)
	if err != nil {
		return err
	}
	return errors.Join(x.growAll(ctx, dir, always), x.close())
}

func (x *v4Index) growAll(ctx context.Context, dir string, always bool) error {
	smallest, largest := uint(V4MaxLog2Buckets), uint(0)
	for _, t := range x.tables {
		smallest, largest = min(smallest, t.b), max(largest, t.b)
	}
	load, err := x.load()
	if err != nil {
		return err
	}
	switch {
	case smallest != largest:
		log.Printf("[HISTORY] v4: finishing an interrupted run")
	case load < V4GrowAbove && !always:
		log.Printf("[HISTORY] the v4 index is about %.0f%% full: nothing to do", load*100)
		return nil
	default:
		log.Printf("[HISTORY] the v4 index is about %.0f%% full: doubling its buckets", load*100)
	}
	// the journal names buckets by their old numbers: it must be empty before the first file is replaced
	if err := x.locked(x.checkpoint); err != nil {
		return err
	}
	for i, t := range x.tables {
		if t.b != smallest {
			continue
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("stopped before file %x, run it again to finish: %w", i, err)
		}
		if err := x.grow(dir, i, t); err != nil {
			return fmt.Errorf("history v4: grow file %x: %w", i, err)
		}
	}
	return nil
}

// grow writes table t with twice the buckets: home bucket j becomes 2j or 2j+1 by the top fingerprint bit
func (x *v4Index) grow(dir string, file int, t *v4Table) error {
	if t.fpBits <= v4MinFPBits || t.b >= V4MaxLog2Buckets {
		return errors.New("it can not grow any more, build a new index from the group databases")
	}
	path := filepath.Join(dir, V4FileName(file))
	if err := os.Remove(path + ".new"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	b, err := newV4Builder(path+".new", v4Header{v4Geom: v4Geom{b: t.b + 1, fpBits: t.fpBits - 1}, bucketSize: x.bsize,
		file: file, saltID: v4SaltID(x.salt)})
	if err != nil {
		return err
	}
	if err := x.locked(func() error { return x.copyTable(t, b) }); err != nil {
		b.Abort()
		return err
	}
	if err := b.Finish(); err != nil {
		return err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return err
	}
	log.Printf("[HISTORY] v4 file %x: 2^%d buckets, %d entries", file, t.b+1, b.Slots)
	return syncDir(dir)
}

func (x *v4Index) copyTable(t *v4Table, b *V4Builder) error {
	home, next := make(v4Bucket, x.bsize), make(v4Bucket, x.bsize)
	first := make(v4Bucket, x.bsize)
	if err := x.readForWrite(t, 0, first); err != nil {
		return err
	}
	copy(home, first)
	for j := uint64(0); j < t.buckets(); j++ {
		if j+1 == t.buckets() {
			copy(next, first)
		} else if err := x.readForWrite(t, j+1, next); err != nil {
			return err
		}
		var half [2][]v4Entry // slot and number
		add := func(p v4Bucket, spilled bool) {
			for i := 1; i <= p.used(); i++ {
				s := p.word(i)
				if code := v4Code(s); (code == v4Spilled) == spilled {
					if spilled {
						code = v4Location
					}
					// the fingerprint moves up by one bit, its top bit becomes the last bit of the bucket number
					half[s>>63] = append(half[s>>63], v4Entry{v4Slot(s>>24<<1&(1<<v4FPBits-1), v4Value(s), code), uint64(p.num(i))})
				}
			}
		}
		add(home, false)
		if home.flags()&v4FlagSpilled != 0 {
			add(next, true)
		}
		for bit, slots := range half {
			for _, s := range slots {
				if err := b.put(2*j+uint64(bit), s.pos, uint32(s.value)); err != nil {
					return err
				}
			}
		}
		home, next = next, home
	}
	return nil
}
