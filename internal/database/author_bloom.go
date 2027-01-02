package database

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
)

// Author bloom filters (plan archive-author-and-text-search): one filter per newsgroup over the
// author keys (common.AuthorKey) of its articles, all of them in one file, loaded into the RAM
// of the web process. A lookup tests a key against every group's filter and opens only the
// groups that say "maybe". A filter never forgets a key, so it has no false negatives as long
// as every article up to its high-water mark was added.
//
// The file is optional: without it nothing is loaded, no updater runs and the From search is
// off. Only cmd/author-convert creates it.

// AuthorBloomFileName is the name of the bloom file below <data>/cfg.
const AuthorBloomFileName = "author-bloom.bin"

// DefaultAuthorBloomBitsPerKey is the filter size per distinct author key. 20 bits with 14
// hashes give about 0.007% false positives per group: with ~137k groups a key not present
// anywhere still opens ~9 group databases.
const DefaultAuthorBloomBitsPerKey = 20

// authorBloomNewGroupKeys is the number of keys a filter created by an update (a group that
// is not in the file yet) is sized for at least.
const authorBloomNewGroupKeys = 1024

// authorBloomMinKeys is the number of keys SetGroup sizes a filter for at least. A filter never
// grows, and one made for a handful of authors says "maybe" to every address after a few dozen
// new ones. At 20 bits per key the minimum is 160 bytes, about 23 MB for 145,000 groups.
const authorBloomMinKeys = 64

// authorBloomMagic starts the file; the last byte is the format version.
const authorBloomMagic = "PLAUTHB1"

// AuthorBloomPath returns the path of the bloom file of a data directory.
func AuthorBloomPath(dataDir string) string {
	return filepath.Join(dataDir, "cfg", AuthorBloomFileName)
}

// authorFilter is the bloom filter of one group.
type authorFilter struct {
	hw   int64    // every article numbered up to hw is in the filter
	k    uint8    // number of hash functions
	bits []uint64 // len(bits)*64 bits, never empty
}

// authorHash returns the two hashes of a key the filter positions are derived from
// (Kirsch-Mitzenmacher: position i = h1 + i*h2 mod m). The values are part of the file format.
func authorHash(key string) (h1, h2 uint64) {
	f := fnv.New64a()
	_, _ = f.Write([]byte(key))
	h1 = f.Sum64()
	// splitmix64 finalizer of h1 as the second hash, odd so the steps never repeat early
	z := h1 + 0x9e3779b97f4a7c15
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	h2 = (z ^ (z >> 31)) | 1
	return h1, h2
}

// newAuthorFilter returns an empty filter sized for n keys at bitsPerKey bits each.
func newAuthorFilter(n, bitsPerKey int) *authorFilter {
	if bitsPerKey < 1 {
		bitsPerKey = DefaultAuthorBloomBitsPerKey
	}
	k := int(math.Round(float64(bitsPerKey) * math.Ln2))
	if k < 1 {
		k = 1
	}
	if k > 30 {
		k = 30
	}
	words := (n*bitsPerKey + 63) / 64
	if words < 1 {
		words = 1
	}
	return &authorFilter{k: uint8(k), bits: make([]uint64, words)}
}

func (f *authorFilter) add(h1, h2 uint64) {
	m := uint64(len(f.bits)) * 64
	for i := uint64(0); i < uint64(f.k); i++ {
		p := (h1 + i*h2) % m
		f.bits[p/64] |= 1 << (p % 64)
	}
}

func (f *authorFilter) has(h1, h2 uint64) bool {
	m := uint64(len(f.bits)) * 64
	for i := uint64(0); i < uint64(f.k); i++ {
		p := (h1 + i*h2) % m
		if f.bits[p/64]&(1<<(p%64)) == 0 {
			return false
		}
	}
	return true
}

// AuthorBloom is the set of per-group author filters. It is safe for concurrent use.
type AuthorBloom struct {
	mu     sync.RWMutex
	groups map[string]*authorFilter
	dirty  atomic.Bool     // changed since it was loaded or last saved
	noKey  map[string]bool // groups UpdateAuthorBloom found without author_key (not saved)
}

// NewAuthorBloom returns an empty set.
func NewAuthorBloom() *AuthorBloom {
	return &AuthorBloom{groups: make(map[string]*authorFilter), noKey: make(map[string]bool)}
}

func (b *AuthorBloom) noAuthorKey(group string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.noKey[group]
}

func (b *AuthorBloom) setNoAuthorKey(group string) {
	b.mu.Lock()
	b.noKey[group] = true
	b.mu.Unlock()
}

// SetGroup replaces the filter of group with one built from keys (the distinct author keys of
// every article numbered up to hw), sized for at least authorBloomMinKeys keys.
func (b *AuthorBloom) SetGroup(group string, hw int64, keys []string, bitsPerKey int) {
	f := newAuthorFilter(max(len(keys), authorBloomMinKeys), bitsPerKey)
	f.hw = hw
	for _, key := range keys {
		f.add(authorHash(key))
	}
	b.mu.Lock()
	b.groups[group] = f
	b.dirty.Store(true)
	b.mu.Unlock()
}

// AddKeys adds keys to the filter of group and raises its high-water mark to hw (never lowers
// it). A group without a filter gets a new one, sized for at least authorBloomNewGroupKeys keys.
func (b *AuthorBloom) AddKeys(group string, keys []string, hw int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.groups[group]
	if f == nil {
		f = newAuthorFilter(max(len(keys), authorBloomNewGroupKeys), DefaultAuthorBloomBitsPerKey)
		b.groups[group] = f
	}
	for _, key := range keys {
		f.add(authorHash(key))
	}
	if hw > f.hw {
		f.hw = hw
	}
	b.dirty.Store(true)
}

// Remove drops the filters of deleted groups: a group created later with the same name starts at
// article 1 again, below the old high-water mark.
func (b *AuthorBloom) Remove(groups ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, group := range groups {
		delete(b.groups, group)
		delete(b.noKey, group)
	}
	b.dirty.Store(true)
}

// HighWater returns the high-water mark of group; ok is false when the group has no filter.
func (b *AuthorBloom) HighWater(group string) (hw int64, ok bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	f := b.groups[group]
	if f == nil {
		return 0, false
	}
	return f.hw, true
}

// Len returns the number of groups with a filter.
func (b *AuthorBloom) Len() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.groups)
}

// Bytes returns the size of all filters in bytes.
func (b *AuthorBloom) Bytes() int64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	var n int64
	for _, f := range b.groups {
		n += int64(len(f.bits)) * 8
	}
	return n
}

// Dirty reports whether the set changed since it was loaded or last saved.
func (b *AuthorBloom) Dirty() bool {
	return b.dirty.Load()
}

// Candidates returns the groups whose filter may hold key, sorted by name. An empty key has
// no candidates.
func (b *AuthorBloom) Candidates(key string) []string {
	if key == "" {
		return nil
	}
	h1, h2 := authorHash(key)
	var out []string
	b.mu.RLock()
	for name, f := range b.groups {
		if f.has(h1, h2) {
			out = append(out, name)
		}
	}
	b.mu.RUnlock()
	sort.Strings(out)
	return out
}

// Save writes the set to path atomically (a temp file in the same directory, synced, then
// renamed over path).
func (b *AuthorBloom) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o644); err != nil { // CreateTemp makes 0600; the web may run as another user
		return fail(err)
	}
	b.mu.RLock()
	b.dirty.Store(false) // no writer runs while the read lock is held; a failed save sets it again
	names := make([]string, 0, len(b.groups))
	for name := range b.groups {
		names = append(names, name)
	}
	sort.Strings(names)
	w := bufio.NewWriterSize(tmp, 1<<20)
	err = writeAuthorBloom(w, names, b.groups)
	if err == nil {
		err = w.Flush()
	}
	b.mu.RUnlock()
	if err == nil {
		err = tmp.Sync()
	}
	if err != nil {
		b.dirty.Store(true)
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		b.dirty.Store(true)
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		b.dirty.Store(true)
		_ = os.Remove(tmpName)
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// writeAuthorBloom writes the file format: magic, uint32 group count, then per group uint16
// name length, name, int64 high-water mark, uint8 hash count, uint32 word count, the words
// (all little-endian).
func writeAuthorBloom(w io.Writer, names []string, groups map[string]*authorFilter) error {
	var buf [8]byte
	if _, err := io.WriteString(w, authorBloomMagic); err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(buf[:4], uint32(len(names)))
	if _, err := w.Write(buf[:4]); err != nil {
		return err
	}
	for _, name := range names {
		f := groups[name]
		if len(name) > math.MaxUint16 {
			return fmt.Errorf("group name too long: %d bytes", len(name))
		}
		binary.LittleEndian.PutUint16(buf[:2], uint16(len(name)))
		if _, err := w.Write(buf[:2]); err != nil {
			return err
		}
		if _, err := io.WriteString(w, name); err != nil {
			return err
		}
		binary.LittleEndian.PutUint64(buf[:], uint64(f.hw))
		if _, err := w.Write(buf[:]); err != nil {
			return err
		}
		buf[0] = f.k
		if _, err := w.Write(buf[:1]); err != nil {
			return err
		}
		binary.LittleEndian.PutUint32(buf[:4], uint32(len(f.bits)))
		if _, err := w.Write(buf[:4]); err != nil {
			return err
		}
		for _, word := range f.bits {
			binary.LittleEndian.PutUint64(buf[:], word)
			if _, err := w.Write(buf[:]); err != nil {
				return err
			}
		}
	}
	return nil
}

// LoadAuthorBloom reads the bloom file at path. A missing file returns an error that matches
// os.ErrNotExist.
func LoadAuthorBloom(path string) (*AuthorBloom, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return nil, err
	}
	r := bufio.NewReaderSize(fh, 1<<20)
	var buf [8]byte
	if _, err := io.ReadFull(r, buf[:8]); err != nil || string(buf[:8]) != authorBloomMagic {
		return nil, fmt.Errorf("%s: not an author bloom file (format %s)", path, authorBloomMagic)
	}
	readErr := func(err error) error {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return fmt.Errorf("%s: %w", path, err)
	}
	if _, err := io.ReadFull(r, buf[:4]); err != nil {
		return nil, readErr(err)
	}
	count := binary.LittleEndian.Uint32(buf[:4])
	b := NewAuthorBloom()
	for i := uint32(0); i < count; i++ {
		if _, err := io.ReadFull(r, buf[:2]); err != nil {
			return nil, readErr(err)
		}
		name := make([]byte, binary.LittleEndian.Uint16(buf[:2]))
		if _, err := io.ReadFull(r, name); err != nil {
			return nil, readErr(err)
		}
		if _, err := io.ReadFull(r, buf[:8]); err != nil {
			return nil, readErr(err)
		}
		f := &authorFilter{hw: int64(binary.LittleEndian.Uint64(buf[:8]))}
		if _, err := io.ReadFull(r, buf[:1]); err != nil {
			return nil, readErr(err)
		}
		f.k = buf[0]
		if _, err := io.ReadFull(r, buf[:4]); err != nil {
			return nil, readErr(err)
		}
		words := binary.LittleEndian.Uint32(buf[:4])
		if f.k == 0 || words == 0 || int64(words)*8 > st.Size() {
			return nil, fmt.Errorf("%s: group %q has a filter of %d words, the file has %d bytes", path, name, words, st.Size())
		}
		f.bits = make([]uint64, words)
		for j := range f.bits {
			if _, err := io.ReadFull(r, buf[:8]); err != nil {
				return nil, readErr(err)
			}
			f.bits[j] = binary.LittleEndian.Uint64(buf[:8])
		}
		b.groups[string(name)] = f
	}
	if _, err := r.ReadByte(); err != io.EOF {
		return nil, fmt.Errorf("%s: trailing data after %d groups", path, count)
	}
	return b, nil
}
