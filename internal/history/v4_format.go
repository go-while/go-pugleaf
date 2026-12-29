package history

// History index v4 format (plan .claude/plans/wip/history-v4.md): an own file format with 8 bytes per entry.
//
// 16 table files hist4_X.dat (X = top 4 key bits) and one journal hist4.jnl in the history directory; VERSION
// names the format. The key is V3Key, the first 64 bits of the salted MD5. A table file is a header bucket and 2^b
// data buckets. A bucket is an array of 8-byte words: word 0 holds its CRC-32C and its flags, the others are slots,
// used ones first. A slot holds 40 key bits (fingerprint), 22 bits of value (group id or reject day) and a 2-bit
// code. The 4 key bits before the fingerprint pick the file, the next b the home bucket, so the position carries
// them. When the home bucket is full a location goes to the next bucket (code v4Spilled, the home gets
// v4FlagSpilled); when that is full too the write fails (ErrV4Full: the index needs more buckets). No message-id
// and no article number is stored.
//
// This file holds the format; it does no I/O.

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math/bits"
	"os"
	"strconv"
)

const (
	V4FormatVersion     = 2 // test variant: 1 plus a 32-bit article number per slot
	V4VersionLine       = "pugleaf-history v4"
	V4DefaultBucketSize = 16 << 10 // on ZFS the recordsize of the history dataset must match
	V4MinBucketSize     = 4 << 10
	V4MaxBucketSize     = 64 << 10
	V4JournalFile       = "hist4.jnl"
	V4MaxGroupID        = 1<<v4ValueBits - 1 // a slot holds no larger group id
	V4MaxLog2Buckets    = 20                 // 4 file bits + 20 + 40 fingerprint bits = the 64 bits of the key
	V4WarnLoad          = 0.85               // every open warns above this

	v4FPBits    = 40
	v4MinFPBits = 32 // growing costs one bit per doubling
	v4ValueBits = 22

	v4TableMagic   = "PLHIST4\x00"
	v4JournalMagic = "PLHJRN4\x00"
	v4HeaderLen    = 40
)

// Slot codes. An empty slot is all zero.
const (
	v4Location uint8 = 1 // value = group id, in the home bucket
	v4Reject   uint8 = 2 // value = day of the remembered reject, in the home bucket (never spills)
	v4Spilled  uint8 = 3 // value = group id, in the bucket after the home bucket
)

// v4FlagSpilled: a location of this home bucket is or was stored in the next bucket
const v4FlagSpilled uint32 = 1

var (
	ErrV4Full   = errors.New("history v4: home bucket and next bucket full (run history-rebuild -v4-build to double the buckets)")
	errV4Header = errors.New("history v4: invalid table header")
)

// V4BuildLoad: a build fills the buckets to at most this. V4_TEST_LOAD changes it for the measurements.
var V4BuildLoad = func() float64 {
	if l, err := strconv.ParseFloat(os.Getenv("V4_TEST_LOAD"), 64); err == nil {
		return l
	}
	return 0.6
}()

var v4CRC = crc32.MakeTable(crc32.Castagnoli)

// V4FileName is the name of table file i.
func V4FileName(i int) string { return fmt.Sprintf("hist4_%x.dat", i) }

// v4Geom is the geometry of one table file
type v4Geom struct {
	b      uint // 2^b data buckets
	fpBits uint // valid fingerprint bits, from the top; the others are 0 (they were unknown when the file grew)
}

// locate returns the home bucket and the fingerprint of key k (its file is V3File(k))
func (g v4Geom) locate(k int64) (home, fp uint64) {
	u := uint64(k) << 4
	return u >> (64 - g.b), u << g.b >> (64 - v4FPBits) &^ (1<<(v4FPBits-g.fpBits) - 1)
}

// key is the inverse of locate, with 0 for the key bits the file does not hold
func (g v4Geom) key(file int, home, fp uint64) int64 {
	return int64(uint64(file)<<60 | home<<(60-g.b) | fp<<(60-v4FPBits)>>g.b)
}

// v4Slot packs a slot; v4Value and v4Code read it, slot>>24 is the fingerprint
func v4Slot(fp uint64, value uint32, code uint8) uint64 {
	return fp<<24 | uint64(value)<<2 | uint64(code)
}

func v4Value(slot uint64) uint32 { return uint32(slot>>2) & V4MaxGroupID }
func v4Code(slot uint64) uint8   { return uint8(slot & 3) }

// V4ValidBucketSize reports whether size is a power of two between V4MinBucketSize and V4MaxBucketSize.
func V4ValidBucketSize(size int) bool {
	return size >= V4MinBucketSize && size <= V4MaxBucketSize && size&(size-1) == 0
}

// v4Bucket is the image of one bucket
type v4Bucket []byte

func (p v4Bucket) word(i int) uint64       { return binary.LittleEndian.Uint64(p[i*8:]) }
func (p v4Bucket) setWord(i int, v uint64) { binary.LittleEndian.PutUint64(p[i*8:], v) }
func (p v4Bucket) flags() uint32           { return binary.LittleEndian.Uint32(p[4:]) }
func (p v4Bucket) setFlags(f uint32)       { binary.LittleEndian.PutUint32(p[4:], f) }

// words is the number of slots plus 1; the slots are words 1..words()-1. Behind them come the article numbers, 4 bytes
// each in the same order.
func (p v4Bucket) words() int { return V4Slots(len(p)) + 1 }

// V4Slots is the number of slots of a bucket: 8 bytes of checksum and flags, then 12 bytes per slot
func V4Slots(bucketSize int) int { return (bucketSize - 8) / 12 }

// num and setNum are the article number of slot i; 0 = unknown
func (p v4Bucket) num(i int) uint32       { return binary.LittleEndian.Uint32(p[p.words()*8+(i-1)*4:]) }
func (p v4Bucket) setNum(i int, n uint32) { binary.LittleEndian.PutUint32(p[p.words()*8+(i-1)*4:], n) }

// numWord is the 8-byte word that holds num(i), for the journal
func (p v4Bucket) numWord(i int) int { return p.words() + (i-1)/2 }

// used is the number of used slots (they are words 1..used)
func (p v4Bucket) used() int {
	lo, hi := 1, p.words()
	for lo < hi {
		if mid := (lo + hi) / 2; p.word(mid) == 0 {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo - 1
}

// sum is the CRC-32C of flags and slots. A bucket that is all zero is valid as it is (a hole of a sparse file).
func (p v4Bucket) sum() uint32 { return crc32.Checksum(p[4:], v4CRC) }

func (p v4Bucket) seal() { binary.LittleEndian.PutUint32(p, p.sum()) }

func (p v4Bucket) valid() bool {
	return binary.LittleEndian.Uint32(p) == p.sum() || p.zero()
}

func (p v4Bucket) zero() bool {
	for i := 0; i < len(p)/8; i++ {
		if p.word(i) != 0 {
			return false
		}
	}
	return true
}

// v4Header describes one table file. It is written once, by the build.
type v4Header struct {
	v4Geom
	bucketSize int
	file       int
	saltID     uint64
}

// v4SaltID ties the table files to VERSION without giving the salt away
func v4SaltID(salt [V3SaltSize]byte) uint64 {
	sum := sha256.Sum256(append([]byte("pugleaf-history v4 salt id "), salt[:]...))
	return binary.BigEndian.Uint64(sum[:])
}

// encode: magic (8), format, bucket size, file, b (4 each), salt id (8), fingerprint bits (4), CRC-32C (4)
func (h v4Header) encode() []byte {
	p := make([]byte, 0, v4HeaderLen)
	p = append(p, v4TableMagic...)
	for _, v := range []int{V4FormatVersion, h.bucketSize, h.file} {
		p = binary.LittleEndian.AppendUint32(p, uint32(v))
	}
	p = binary.LittleEndian.AppendUint32(p, uint32(h.b))
	p = binary.LittleEndian.AppendUint64(p, h.saltID)
	p = binary.LittleEndian.AppendUint32(p, uint32(h.fpBits))
	return binary.LittleEndian.AppendUint32(p, crc32.Checksum(p, v4CRC))
}

func v4DecodeHeader(p []byte) (h v4Header, err error) {
	if len(p) < v4HeaderLen || string(p[:8]) != v4TableMagic ||
		crc32.Checksum(p[:v4HeaderLen-4], v4CRC) != binary.LittleEndian.Uint32(p[v4HeaderLen-4:]) {
		return h, errV4Header
	}
	u32 := func(off int) int { return int(binary.LittleEndian.Uint32(p[off:])) }
	if v := u32(8); v != V4FormatVersion {
		return h, fmt.Errorf("%w: format %d (this build reads %d)", errV4Header, v, V4FormatVersion)
	}
	h = v4Header{bucketSize: u32(12), file: u32(16), saltID: binary.LittleEndian.Uint64(p[24:]),
		v4Geom: v4Geom{b: uint(u32(20)), fpBits: uint(u32(32))}}
	if !V4ValidBucketSize(h.bucketSize) || h.b > V4MaxLog2Buckets || h.fpBits < v4MinFPBits || h.fpBits > v4FPBits {
		return h, fmt.Errorf("%w: %d-byte buckets, 2^%d of them, %d fingerprint bits", errV4Header, h.bucketSize, h.b, h.fpBits)
	}
	return h, nil
}

// V4Log2Buckets is the smallest b so that 2^b buckets hold slots at V4BuildLoad. At least 1: a full bucket needs
// another one to spill into.
func V4Log2Buckets(slots int64, bucketSize int) (uint, error) {
	need := uint64(float64(slots)/V4BuildLoad/float64(V4Slots(bucketSize))) + 1
	b := max(uint(bits.Len64(need-1)), 1)
	if b > V4MaxLog2Buckets {
		return 0, fmt.Errorf("history v4: %d entries per file need more than 2^%d buckets of %d bytes", slots, V4MaxLog2Buckets, bucketSize)
	}
	return b, nil
}

// The journal is a redo log: a header, then records. A batch record holds the new value of every bucket word one
// flush changes, word 0 (CRC and flags) of every changed bucket included, so a replay can check the bucket it
// repaired. A record without entries says that the batch of the same number is in the tables.
const (
	v4JournalHeaderLen = 64
	v4RecordHeaderLen  = 16
	v4EntryLen         = 16
	v4MaxRecord        = 1 << 30
)

// v4JournalHeader is written by every checkpoint
type v4JournalHeader struct {
	seq    uint64   // changes with every checkpoint
	bootID [16]byte // boot of the checkpoint; all zero = replay every batch
}

// encode: magic (8), seq (8), boot id (16), zero, CRC-32C (4)
func (h v4JournalHeader) encode() []byte {
	p := make([]byte, v4JournalHeaderLen)
	copy(p, v4JournalMagic)
	binary.LittleEndian.PutUint64(p[8:], h.seq)
	copy(p[16:32], h.bootID[:])
	binary.LittleEndian.PutUint32(p[60:], crc32.Checksum(p[:60], v4CRC))
	return p
}

func v4DecodeJournalHeader(p []byte) (h v4JournalHeader, ok bool) {
	if len(p) < v4JournalHeaderLen || string(p[:8]) != v4JournalMagic ||
		crc32.Checksum(p[:60], v4CRC) != binary.LittleEndian.Uint32(p[60:]) {
		return h, false
	}
	h.seq = binary.LittleEndian.Uint64(p[8:])
	copy(h.bootID[:], p[16:32])
	return h, true
}

// v4Entry is the new value of one bucket word. pos orders the entries by file, bucket and word.
type v4Entry struct{ pos, value uint64 }

func v4Pos(file int, bucket uint64, word int) uint64 {
	return uint64(file)<<56 | bucket<<16 | uint64(word)
}

func (e v4Entry) at() (file int, bucket uint64, word int) {
	return int(e.pos >> 56), e.pos >> 16 & (1<<40 - 1), int(e.pos & 0xffff)
}

// v4EncodeRecord: CRC-32C over seq and the rest (4), payload length (4), batch number (8), entries (pos, value)
func v4EncodeRecord(seq, batch uint64, entries []v4Entry) []byte {
	p := make([]byte, v4RecordHeaderLen, v4RecordHeaderLen+len(entries)*v4EntryLen)
	binary.LittleEndian.PutUint32(p[4:], uint32(len(entries)*v4EntryLen))
	binary.LittleEndian.PutUint64(p[8:], batch)
	for _, e := range entries {
		p = binary.LittleEndian.AppendUint64(p, e.pos)
		p = binary.LittleEndian.AppendUint64(p, e.value)
	}
	binary.LittleEndian.PutUint32(p, v4RecordSum(seq, p))
	return p
}

func v4RecordSum(seq uint64, rec []byte) uint32 {
	return crc32.Update(crc32.Checksum(binary.LittleEndian.AppendUint64(nil, seq), v4CRC), v4CRC, rec[4:])
}

// v4DecodeRecord parses the record at the start of p; n is its length, 0 when p starts with no valid record
func v4DecodeRecord(seq uint64, p []byte) (batch uint64, entries []v4Entry, n int) {
	if len(p) < v4RecordHeaderLen {
		return 0, nil, 0
	}
	size := int(binary.LittleEndian.Uint32(p[4:]))
	n = v4RecordHeaderLen + size
	if size > v4MaxRecord || size%v4EntryLen != 0 || len(p) < n || v4RecordSum(seq, p[:n]) != binary.LittleEndian.Uint32(p) {
		return 0, nil, 0
	}
	entries = make([]v4Entry, 0, size/v4EntryLen)
	for q := p[v4RecordHeaderLen:n]; len(q) > 0; q = q[v4EntryLen:] {
		entries = append(entries, v4Entry{binary.LittleEndian.Uint64(q), binary.LittleEndian.Uint64(q[8:])})
	}
	return binary.LittleEndian.Uint64(p[8:]), entries, n
}
