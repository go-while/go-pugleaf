package history

// Reading a v4 index by keys, for history-rebuild. Other processes may have the index open.

import (
	"errors"
	"fmt"
	"path/filepath"
)

// V4Reader is an open v4 index without a History around it.
type V4Reader struct{ x *v4Index }

// OpenV4Reader opens the v4 index of dir.
func OpenV4Reader(dir string) (*V4Reader, error) {
	unlock, err := lockV3InitNoWait(filepath.Join(dir, V3InitLockFile), false)
	if err != nil {
		return nil, err
	}
	x, err := v4OpenForBuild(dir)
	if err != nil {
		unlock()
		return nil, err
	}
	x.unlockDir = unlock
	return &V4Reader{x: x}, nil
}

func (r *V4Reader) Close() error { return r.x.close() }

// KeyMask has the key bits that file holds: V3Key & mask is the key Locations gives for a message-id.
func (r *V4Reader) KeyMask(file int) int64 {
	t := r.x.tables[file]
	return -1 << (60 - t.b - t.fpBits)
}

// Entries estimates the number of entries. When the sample can not be read it is what fits into the index.
func (r *V4Reader) Entries() int64 {
	load, err := r.x.load()
	if err != nil {
		load = 1
	}
	slots := int64(0)
	for _, t := range r.x.tables {
		slots += int64(t.buckets()) * int64(V4Slots(r.x.bsize))
	}
	return int64(load * float64(slots))
}

// Lookup returns the groups of key k; found is also true for a remembered reject.
func (r *V4Reader) Lookup(k int64) (groups []int64, found bool, err error) { return r.x.lookup(k) }

func (r *V4Reader) LookupLocations(k int64) ([]Location, bool, error) { return r.x.lookupLocs(k) }

// Locations calls fn for every location of file, in no order, and returns the number of rejects. A location that another
// process moves between two buckets meanwhile can come twice.
func (r *V4Reader) Locations(file int, fn func(k, groupID, num int64) error) (rejects int64, err error) {
	err = r.walk(file, func(o v4Op) error {
		if o.kind == opReject {
			rejects++
			return nil
		}
		return fn(o.k, int64(o.value), int64(o.num))
	})
	return
}

func (r *V4Reader) walk(file int, fn func(v4Op) error) error {
	t := r.x.tables[file]
	p := make(v4Bucket, r.x.bsize)
	for b := uint64(0); b < t.buckets(); b++ {
		if err := r.x.read(t, b, p); err != nil {
			return err
		}
		for i, n := 1, p.used(); i <= n; i++ {
			kind := opAdd
			s, home := p.word(i), b
			switch v4Code(s) {
			case v4Reject:
				kind = opReject
			case v4Spilled:
				home = (b - 1) & (t.buckets() - 1)
			}
			if err := fn(v4Op{kind: kind, k: t.key(file, home, s>>24), value: v4Value(s), num: p.num(i)}); err != nil {
				return err
			}
		}
	}
	return nil
}

// V4Verify checks every bucket of the index in dir. Writes of other processes wait while a file is read.
func V4Verify(dir string) (V4Stats, error) {
	r, err := OpenV4Reader(dir)
	if err != nil {
		return V4Stats{}, err
	}
	st, err := r.x.verify()
	return st, errors.Join(err, r.Close())
}

// v4OpenForBuild opens the v4 index of dir; the caller holds history.init.lock
func v4OpenForBuild(dir string) (*v4Index, error) {
	ver, err := readV3Version(dir)
	if err != nil {
		return nil, err
	}
	if ver == nil || !ver.IsV4() {
		return nil, fmt.Errorf("%s holds no v4 index", dir)
	}
	return openV4Index(dir, ver, func() {})
}
