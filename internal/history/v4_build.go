package history

// History index v4: writing a new table file from slots in bucket order (history-rebuild -v4-build).

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

// V4Builder writes one table file from entries in ascending key order.
type V4Builder struct {
	h       v4Header
	f       *os.File
	w       *bufio.Writer
	path    string
	cur     v4Bucket
	bucket  uint64   // of cur
	used    int      // slots in cur
	late    []uint64 // rejects of cur: they get the room the locations leave
	spill   []uint64 // locations of cur that go to the next bucket
	Slots   uint64
	Dropped uint64 // rejects without room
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
func (b *V4Builder) AddLocation(k, groupID int64) error {
	if groupID <= 0 || groupID > V4MaxGroupID {
		return fmt.Errorf("history v4: group id %d is outside 1..%d", groupID, V4MaxGroupID)
	}
	return b.add(k, uint32(groupID), v4Location)
}

// AddReject stores "key k was rejected on day".
func (b *V4Builder) AddReject(k, day int64) error {
	return b.add(k, uint32(min(max(day, 0), V4MaxGroupID)), v4Reject)
}

func (b *V4Builder) add(k int64, value uint32, code uint8) error {
	bucket, fp := b.h.locate(k)
	if V3File(k) != b.h.file {
		return fmt.Errorf("history v4: key %016x does not belong to file %x", uint64(k), b.h.file)
	}
	return b.put(bucket, v4Slot(fp, value, code))
}

// put adds a slot to its home bucket; the buckets must come in ascending order
func (b *V4Builder) put(bucket uint64, slot uint64) error {
	if bucket < b.bucket {
		return fmt.Errorf("history v4: bucket %d after bucket %d", bucket, b.bucket)
	}
	for b.bucket < bucket {
		if err := b.flush(); err != nil {
			return err
		}
	}
	switch {
	case v4Code(slot) == v4Reject:
		b.late = append(b.late, slot)
	case b.used < b.cur.words()-1:
		b.used++
		b.cur.setWord(b.used, slot)
	default:
		b.spill = append(b.spill, slot&^3|uint64(v4Spilled))
	}
	return nil
}

// finishBucket places the rejects of the current bucket and seals it
func (b *V4Builder) finishBucket() {
	for _, s := range b.late {
		if b.used == b.cur.words()-1 {
			b.Dropped++
			continue
		}
		b.used++
		b.cur.setWord(b.used, s)
	}
	b.late = b.late[:0]
	if len(b.spill) > 0 {
		b.cur.setFlags(v4FlagSpilled)
	}
	b.Slots += uint64(b.used)
	if b.used > 0 {
		b.cur.seal()
	}
}

// flush writes the current bucket and starts the next one with the locations that spilled
func (b *V4Builder) flush() error {
	b.finishBucket()
	if _, err := b.w.Write(b.cur); err != nil {
		return err
	}
	clear(b.cur)
	b.bucket++
	b.used = 0
	if len(b.spill) > b.cur.words()-1 {
		return ErrV4Full
	}
	for _, s := range b.spill {
		b.used++
		b.cur.setWord(b.used, s)
	}
	b.spill = b.spill[:0]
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
