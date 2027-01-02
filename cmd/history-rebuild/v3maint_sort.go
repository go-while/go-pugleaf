package main

// -trim/-validate-only in v3 mode: (group, key, number) records, their spill files and an
// external sort (sorted runs of at most -mem in RAM, merged with a heap).

import (
	"bufio"
	"cmp"
	"container/heap"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
)

// v3TrimRecSize is the size of one record on disk: group id, key and article number, 8 bytes each
const v3TrimRecSize = 24

// v3TrimRec is one location: from the index (number = what the index holds) or from a group DB
// (number = article_num there)
type v3TrimRec struct {
	gid int64
	k   int64
	num int64
}

func (r v3TrimRec) put(b []byte) {
	binary.LittleEndian.PutUint64(b[0:], uint64(r.gid))
	binary.LittleEndian.PutUint64(b[8:], uint64(r.k))
	binary.LittleEndian.PutUint64(b[16:], uint64(r.num))
}

func v3GetTrimRec(b []byte) v3TrimRec {
	return v3TrimRec{
		gid: int64(binary.LittleEndian.Uint64(b[0:])),
		k:   int64(binary.LittleEndian.Uint64(b[8:])),
		num: int64(binary.LittleEndian.Uint64(b[16:])),
	}
}

func v3CmpTrimRec(a, b v3TrimRec) int {
	if c := cmp.Compare(a.gid, b.gid); c != 0 {
		return c
	}
	if c := cmp.Compare(a.k, b.k); c != 0 {
		return c
	}
	return cmp.Compare(a.num, b.num)
}

// v3RecWriter appends records to a file through a buffer
type v3RecWriter struct {
	f *os.File
	w *bufio.Writer
	b [v3TrimRecSize]byte
	n int64
}

func newV3RecWriter(path string) (*v3RecWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	return &v3RecWriter{f: f, w: bufio.NewWriterSize(f, 64<<10)}, nil
}

func (w *v3RecWriter) add(r v3TrimRec) error {
	r.put(w.b[:])
	_, err := w.w.Write(w.b[:])
	w.n++
	return err
}

func (w *v3RecWriter) close() error {
	err := w.w.Flush()
	if cerr := w.f.Close(); err == nil {
		err = cerr
	}
	return err
}

// v3RecIter yields records in order; ok=false at the end
type v3RecIter interface {
	next() (r v3TrimRec, ok bool, err error)
	close() error
}

// v3FileIter reads a record file in file order
type v3FileIter struct {
	path string
	f    *os.File
	r    *bufio.Reader
	b    [v3TrimRecSize]byte
}

func openV3FileIter(path string) (*v3FileIter, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return &v3FileIter{path: path, f: f, r: bufio.NewReaderSize(f, 64<<10)}, nil
}

func (it *v3FileIter) next() (v3TrimRec, bool, error) {
	n, err := io.ReadFull(it.r, it.b[:])
	switch {
	case err == nil:
		return v3GetTrimRec(it.b[:]), true, nil
	case errors.Is(err, io.EOF) && n == 0:
		return v3TrimRec{}, false, nil
	case errors.Is(err, io.ErrUnexpectedEOF):
		return v3TrimRec{}, false, fmt.Errorf("%s: truncated record", it.path)
	}
	return v3TrimRec{}, false, err
}

func (it *v3FileIter) close() error { return it.f.Close() }

// v3MemIter yields a sorted slice
type v3MemIter struct {
	recs []v3TrimRec
	i    int
}

func (it *v3MemIter) next() (v3TrimRec, bool, error) {
	if it.i >= len(it.recs) {
		return v3TrimRec{}, false, nil
	}
	it.i++
	return it.recs[it.i-1], true, nil
}

func (it *v3MemIter) close() error { return nil }

// v3Sorter sorts records in runs of at most maxRecs in RAM; full runs go to files in dir. The
// result is an iterator in (group, key, number) order; its close removes the run files.
type v3Sorter struct {
	dir     string
	seq     *int
	maxRecs int
	buf     []v3TrimRec
	runs    []string
}

func newV3Sorter(dir string, seq *int, maxRecs int) *v3Sorter {
	return &v3Sorter{dir: dir, seq: seq, maxRecs: max(maxRecs, 1)}
}

func (s *v3Sorter) add(r v3TrimRec) error {
	if s.buf == nil {
		s.buf = make([]v3TrimRec, 0, min(s.maxRecs, 1<<16))
	}
	s.buf = append(s.buf, r)
	if len(s.buf) >= s.maxRecs {
		return s.flushRun()
	}
	return nil
}

func (s *v3Sorter) flushRun() error {
	slices.SortFunc(s.buf, v3CmpTrimRec)
	*s.seq++
	path := filepath.Join(s.dir, fmt.Sprintf("run%06d", *s.seq))
	w, err := newV3RecWriter(path)
	if err != nil {
		return err
	}
	s.runs = append(s.runs, path)
	for _, r := range s.buf {
		if err := w.add(r); err != nil {
			_ = w.close()
			return err
		}
	}
	if err := w.close(); err != nil {
		return err
	}
	s.buf = s.buf[:0]
	return nil
}

// abort removes the run files of an unfinished sort
func (s *v3Sorter) abort() {
	for _, p := range s.runs {
		_ = os.Remove(p)
	}
	s.runs, s.buf = nil, nil
}

// v3SortMaxFanIn caps the run files one merge reads at once (tests lower it)
var v3SortMaxFanIn = 64

// v3SortFanIn is the number of run files one merge opens: at most v3SortMaxFanIn, and within
// the open file limit (two sorts can merge at once, beside the SQLite files of the tool)
func v3SortFanIn() int {
	fanIn := v3SortMaxFanIn
	if lim := v3NoFileLimit(); lim > 0 {
		avail := 2
		if lim > 260 {
			avail = int(min((lim-256)/2, 1<<20))
		}
		fanIn = min(fanIn, avail)
	}
	return max(fanIn, 2)
}

// finish returns the sorted records: from RAM when everything fitted, else merged from the runs.
// More runs than the fan-in are first merged in passes into fewer, longer runs, so the open
// files and the read buffers stay bounded whatever -mem and the input size are.
func (s *v3Sorter) finish() (v3RecIter, error) {
	if len(s.runs) == 0 {
		slices.SortFunc(s.buf, v3CmpTrimRec)
		it := &v3MemIter{recs: s.buf}
		s.buf = nil
		return it, nil
	}
	if len(s.buf) > 0 {
		if err := s.flushRun(); err != nil {
			s.abort()
			return nil, err
		}
	}
	s.buf = nil
	fanIn := v3SortFanIn()
	for len(s.runs) > fanIn {
		var next []string
		for i := 0; i < len(s.runs); i += fanIn {
			group := s.runs[i:min(i+fanIn, len(s.runs))]
			if len(group) == 1 {
				next = append(next, group[0])
				continue
			}
			p, err := s.mergeToRun(group)
			if err != nil {
				s.runs = append(next, s.runs[i+len(group):]...)
				s.abort()
				return nil, err
			}
			next = append(next, p)
		}
		s.runs = next
	}
	runs := s.runs
	s.runs = nil
	return openV3MergeIter(runs)
}

// mergeToRun merges run files into one new run file and removes them
func (s *v3Sorter) mergeToRun(runs []string) (string, error) {
	m, err := openV3MergeIter(runs) // its close removes the inputs
	if err != nil {
		return "", err
	}
	*s.seq++
	path := filepath.Join(s.dir, fmt.Sprintf("run%06d", *s.seq))
	w, err := newV3RecWriter(path)
	if err != nil {
		_ = m.close()
		return "", err
	}
	for {
		r, ok, err := m.next()
		if err == nil && ok {
			err = w.add(r)
		}
		if err != nil {
			_ = w.close()
			_ = os.Remove(path)
			_ = m.close()
			return "", err
		}
		if !ok {
			break
		}
	}
	err = w.close()
	if cerr := m.close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// openV3MergeIter opens a merge over run files (its close removes them, also on an error here)
func openV3MergeIter(runs []string) (*v3MergeIter, error) {
	m := &v3MergeIter{runs: runs}
	for _, p := range m.runs {
		it, err := openV3FileIter(p)
		if err != nil {
			_ = m.close()
			return nil, err
		}
		m.its = append(m.its, it)
		r, ok, err := it.next()
		if err != nil {
			_ = m.close()
			return nil, err
		}
		if ok {
			m.h = append(m.h, v3HeapItem{r: r, src: len(m.its) - 1})
		}
	}
	heap.Init(&m.h)
	return m, nil
}

type v3HeapItem struct {
	r   v3TrimRec
	src int
}

type v3RecHeap []v3HeapItem

func (h v3RecHeap) Len() int           { return len(h) }
func (h v3RecHeap) Less(i, j int) bool { return v3CmpTrimRec(h[i].r, h[j].r) < 0 }
func (h v3RecHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *v3RecHeap) Push(x any)        { *h = append(*h, x.(v3HeapItem)) }
func (h *v3RecHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// v3MergeIter merges sorted run files
type v3MergeIter struct {
	runs []string
	its  []*v3FileIter
	h    v3RecHeap
}

func (m *v3MergeIter) next() (v3TrimRec, bool, error) {
	if len(m.h) == 0 {
		return v3TrimRec{}, false, nil
	}
	top := m.h[0]
	r, ok, err := m.its[top.src].next()
	if err != nil {
		return v3TrimRec{}, false, err
	}
	if ok {
		m.h[0].r = r
		heap.Fix(&m.h, 0)
	} else {
		heap.Pop(&m.h)
	}
	return top.r, true, nil
}

func (m *v3MergeIter) close() error {
	var first error
	for _, it := range m.its {
		if err := it.close(); err != nil && first == nil {
			first = err
		}
	}
	for _, p := range m.runs {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) && first == nil {
			first = err
		}
	}
	m.its, m.runs, m.h = nil, nil, nil
	return first
}

// v3PeekIter is an iterator with one record of lookahead
type v3PeekIter struct {
	it  v3RecIter
	cur v3TrimRec
	ok  bool
	err error
}

func newV3PeekIter(it v3RecIter) *v3PeekIter {
	p := &v3PeekIter{it: it}
	p.advance()
	return p
}

func (p *v3PeekIter) advance() {
	if p.err != nil {
		p.ok = false
		return
	}
	p.cur, p.ok, p.err = p.it.next()
	if p.err != nil {
		p.ok = false
	}
}
