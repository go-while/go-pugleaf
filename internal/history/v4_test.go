//go:build unix

package history

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var v4TestSalt = [V3SaltSize]byte{1, 2, 3, 4, 5}

// v4TestDir creates an empty v4 index with 2^b buckets of 4 KiB (340 slots) per file
func v4TestDir(t *testing.T, b uint) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "history")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range V3NumFiles {
		w, err := NewV4Builder(filepath.Join(dir, V4FileName(i)+".new"), i, V4MinBucketSize, b, v4TestSalt)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.Finish(); err != nil {
			t.Fatal(err)
		}
	}
	v4TestPublish(t, dir)
	return dir
}

func v4TestPublish(t *testing.T, dir string) {
	t.Helper()
	if err := V4Publish(dir, V3Version{Format: V4FormatVersion, Files: V3NumFiles, Salt: v4TestSalt,
		BucketSize: V4MinBucketSize, Created: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// v4TestIndex opens the index of dir without a History, as another process would. Closing it is up to the test: a
// "killed" process only closes its files.
func v4TestIndex(t *testing.T, dir string) *v4Index {
	t.Helper()
	ver, err := readV3Version(dir)
	if err != nil {
		t.Fatal(err)
	}
	x, err := openV4Index(dir, ver, func() {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(x.closeFiles)
	return x
}

func v4TestOpen(t *testing.T, dir string) *History {
	t.Helper()
	histTestEnable(t, true)
	h, err := NewHistory(histTestConfig(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	if h.v4 == nil {
		t.Fatal("not a v4 index")
	}
	return h
}

func v4TestVerify(t *testing.T, x *v4Index) V4Stats {
	t.Helper()
	st, err := x.verify()
	if err != nil {
		t.Fatal(err)
	}
	if st.Damaged() {
		t.Fatalf("damaged: %+v", st)
	}
	return st
}

// v4TestKey is a key of file 0 with the given home bucket (2^b buckets) and fingerprint
func v4TestKey(b uint, home, fp uint64) int64 { return int64(home<<(60-b) | fp<<(20-b)) }

func v4TestOps(kind uint8, value uint32, keys ...int64) []v4Op {
	ops := make([]v4Op, 0, len(keys))
	for _, k := range keys {
		ops = append(ops, v4Op{kind: kind, k: k, value: value})
	}
	return ops
}

func v4TestWrite(t *testing.T, x *v4Index, ops ...v4Op) {
	t.Helper()
	if failed, err := x.write(ops); failed != 0 || err != nil {
		t.Fatalf("write: %d failed: %v", failed, err)
	}
}

func v4TestGroups(t *testing.T, x *v4Index, k int64) []int64 {
	t.Helper()
	groups, _, err := x.lookup(k)
	if err != nil {
		t.Fatal(err)
	}
	return groups
}

func TestV4Rules(t *testing.T) {
	dir := v4TestDir(t, 2)
	checkHistoryRules(t, func() *History { return v4TestOpen(t, dir) })
}
func checkHistoryRules(t *testing.T, open func() *History) {
	h := open()
	h.AddArticleAt("<a@x>", 11, 5)
	h.AddArticleAt("<a@x>", 12, 6)
	h.AddArticleAt("<a@x>", 11, 5)
	h.AddReject("<r@x>")
	h.AddReject("<a@x>") // has locations: nothing changes
	h.AddReject("<s@x>")
	h.AddArticle("<s@x>", 13) // replaces the reject
	h.AddArticle("<gone@x>", 14)
	h.RemoveArticleAt("<gone@x>", 14, 99)
	h.RemoveArticle("<never@x>", 15)
	k, ok := h.KeyOf("<key@x>")
	if !ok {
		t.Fatal("no key")
	}
	if err := errors.Join(h.AddLocationByKey(k, 16, 1), h.AddLocationByKey(k, 17, 1), h.RemoveLocationByKey(k, 16, 1)); err != nil {
		t.Fatal(err)
	}
	histTestWaitIdle(t, h)
	check := func(h *History) {
		t.Helper()
		for id, want := range map[string][]int64{"<a@x>": {11, 12}, "<r@x>": {}, "<s@x>": {13}, "<key@x>": {17},
			"<gone@x>": nil, "<never@x>": nil} {
			if got := histTestGroups(t, h, id); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: groups %#v, want %#v", id, got, want)
			}
			if ok, err := h.Exists(id); ok != (want != nil) || err != nil {
				t.Errorf("%s: exists %v, %v", id, ok, err)
			}
		}
		locs, err := h.LookupLocationsBatch([]string{"<a@x>", "<r@x>", "<never@x>", "<a@x>", ""})
		if none, err := h.LookupLocationsBatch([]string{"", ""}); none != nil || err != nil {
			t.Errorf("batch of empty ids: %v, %v", none, err)
		}
		if want := (map[string][]Location{"<a@x>": {{GroupID: 11, ArticleNum: 5}, {GroupID: 12, ArticleNum: 6}}, "<r@x>": {}}); err != nil || !reflect.DeepEqual(locs, want) {
			t.Errorf("batch: %v, %v", locs, err)
		}
	}
	check(h)
	if st := h.GetStats(); st.TotalCommitted != 13 || st.Errors != 0 {
		t.Errorf("stats: %+v", st)
	}
	h.AddArticle("<big@x>", V4MaxGroupID+1)
	histTestWaitIdle(t, h)
	if st := h.GetStats(); st.TotalCommitted != 13 || st.Errors != 1 {
		t.Errorf("a group id over the limit must fail: %+v", st)
	}
	if err := h.Close(); (err != nil) != h.IsRemote() {
		t.Fatalf("close after refused group: %v", err)
	}
	check(open())
}

// TestV4AgainstModel runs random writes on two tiny buckets, so that locations spill and buckets fill up
func TestV4AgainstModel(t *testing.T) {
	x := v4TestIndex(t, v4TestDir(t, 1))
	type entry struct {
		groups []int64
		nums   map[int64]int64
		reject bool
	}
	model := make(map[int64]*entry)
	r := rand.New(rand.NewPCG(4, 4))
	full := 0
	for range 80 {
		var ops []v4Op
		for range 50 {
			ops = append(ops, v4Op{kind: []uint8{opAdd, opAdd, opAdd, opReject, opRemove}[r.IntN(5)],
				k: v4TestKey(1, r.Uint64N(8)/7, 1+r.Uint64N(500)), value: 1 + r.Uint32N(6), num: r.Uint32N(5) * 0x10203040})
		}
		for _, op := range ops { // one by one: apply random removes without a number
			if op.kind == opRemove {
				op.num = 0
			}
			//  a full bucket refuses the op, and the model skips it
			failed, err := x.write([]v4Op{op})
			if failed != 0 {
				if !errors.Is(err, ErrV4Full) {
					t.Fatal(err)
				}
				full++
				continue
			}
			e := model[op.k]
			if e == nil {
				e = &entry{nums: map[int64]int64{}}
				model[op.k] = e
			}
			g := int64(op.value)
			switch op.kind {
			case opAdd:
				e.reject = false
				if !slices.Contains(e.groups, g) {
					e.groups = append(e.groups, g)
					e.nums[g] = int64(op.num)
				} else if op.num != 0 {
					e.nums[g] = int64(op.num)
				}
			case opRemove:
				e.groups = slices.DeleteFunc(e.groups, func(v int64) bool { return v == g })
			case opReject:
				if _, found, _ := x.lookup(op.k); found { // not remembered when the home bucket is full
					e.reject = len(e.groups) == 0
				}
			}
		}
	}
	for k, e := range model {
		groups, found, err := x.lookup(k)
		slices.Sort(groups)
		slices.Sort(e.groups)
		if err != nil || !slices.Equal(groups, e.groups) || found != (e.reject || len(e.groups) > 0) {
			t.Fatalf("key %x: %v %v %v, want %+v", k, groups, found, err, e)
		}
		locs, _, _ := x.lookupLocs(k)
		for _, l := range locs {
			if l.ArticleNum != e.nums[l.GroupID] {
				t.Fatalf("key %x: number %d in group %d, want %d", k, l.ArticleNum, l.GroupID, e.nums[l.GroupID])
			}
		}
	}
	if st := v4TestVerify(t, x); st.Spilled == 0 || full == 0 {
		t.Fatalf("the test did not reach spills (%d) and full buckets (%d)", st.Spilled, full)
	}
}

var errV4TestKilled = errors.New("killed here")

// v4TestStopAt makes x fail at the nth pass of a step
func v4TestStopAt(x *v4Index, step string, nth int) {
	x.testStop = func(s string) error {
		if s == step {
			if nth--; nth == 0 {
				return errV4TestKilled
			}
		}
		return nil
	}
}

// TestV4StoppedWrite stops a write at every step. Whoever goes on (a new process, one that was already open, or the
// same one after an error) must find the old entries, and the new ones, too, once the journal has them.
func TestV4StoppedWrite(t *testing.T) {
	var old, added []int64
	for i := uint64(1); i <= 300; i++ {
		old = append(old, v4TestKey(2, i%4, i))
		added = append(added, v4TestKey(2, i%4, 1000+i))
	}
	for _, step := range []struct {
		name string
		nth  int
	}{{"journal written", 1}, {"journal synced", 1}, {"bucket written", 1}, {"bucket written", 3}, {"tables synced", 1}, {"journal emptied", 1}} {
		for _, next := range []string{"new process", "other process", "same process"} {
			t.Run(fmt.Sprintf("%s %d/%s", step.name, step.nth, next), func(t *testing.T) {
				dir := v4TestDir(t, 2)
				x := v4TestIndex(t, dir)
				other := v4TestIndex(t, dir)
				numbered := func(value uint32, keys []int64) []v4Op {
					ops := v4TestOps(opAdd, value, keys...)
					for i := range ops {
						ops[i].num = value<<20 + uint32(i)
					}
					return ops
				}
				v4TestWrite(t, x, numbered(1, old)...)
				x.lastCkpt = time.Time{} // the write ends with a checkpoint
				v4TestStopAt(x, step.name, step.nth)
				_, _ = x.write(append(numbered(2, added), v4TestOps(opRemove, 1, old[:50]...)...))
				x.testStop = nil
				switch next {
				case "new process":
					x.closeFiles()
					x = v4TestIndex(t, dir)
				case "other process":
					x.closeFiles()
					x = other
				}
				last := v4TestKey(2, 0, 5000)
				v4TestWrite(t, x, v4TestOps(opAdd, 3, last)...)
				for i, k := range old {
					if got := len(v4TestGroups(t, x, k)) > 0; got != (i >= 50) {
						t.Fatalf("old entry %d: found %v", i, got)
					}
					if locs, _, _ := x.lookupLocs(k); i >= 50 && locs[0].ArticleNum != int64(1<<20+i) {
						t.Fatalf("old entry %d: %v", i, locs)
					}
				}
				for i, k := range added {
					if got := v4TestGroups(t, x, k); !slices.Equal(got, []int64{2}) {
						t.Fatalf("new entry %d: %v", i, got)
					}
					if locs, _, _ := x.lookupLocs(k); locs[0].ArticleNum != int64(2<<20+i) {
						t.Fatalf("new entry %d: %v", i, locs)
					}
				}
				if st := v4TestVerify(t, x); st.Slots != 300+250+1 {
					t.Fatalf("%d slots", st.Slots)
				}
				if err := x.close(); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// v4TestReboot gives the journal the boot id of another boot
func v4TestReboot(t *testing.T, dir string) {
	t.Helper()
	p := filepath.Join(dir, V4JournalFile)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	h, ok := v4DecodeJournalHeader(data)
	if !ok {
		t.Fatal("journal header")
	}
	h.bootID = [16]byte{42}
	copy(data, h.encode())
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestV4PowerLoss loses or tears the table writes since the last checkpoint: the journal repairs them
func TestV4PowerLoss(t *testing.T) {
	dir := v4TestDir(t, 1)
	x := v4TestIndex(t, dir)
	var keys []int64
	for i := uint64(1); i <= 300; i++ {
		keys = append(keys, v4TestKey(1, i%2, i))
	}
	v4TestWrite(t, x, v4TestOps(opAdd, 1, keys[:100]...)...)
	if err := x.locked(x.checkpoint); err != nil {
		t.Fatal(err)
	}
	table := filepath.Join(dir, V4FileName(0))
	before, err := os.ReadFile(table)
	if err != nil {
		t.Fatal(err)
	}
	v4TestWrite(t, x, v4TestOps(opAdd, 1, keys[100:200]...)...)
	v4TestWrite(t, x, v4TestOps(opRemove, 1, keys[50:60]...)...)
	v4TestWrite(t, x, v4TestOps(opAdd, 1, keys[200:]...)...)
	x.closeFiles()
	after, err := os.ReadFile(table)
	if err != nil {
		t.Fatal(err)
	}
	for sector := V4MinBucketSize; sector < len(after); sector += 512 { // every other sector stayed old
		if sector/512%2 == 0 {
			copy(after[sector:sector+512], before[sector:])
		}
	}
	if err := os.WriteFile(table, after, 0o644); err != nil {
		t.Fatal(err)
	}
	v4TestReboot(t, dir)
	y := v4TestIndex(t, dir)
	for i, k := range keys {
		if got := len(v4TestGroups(t, y, k)) > 0; got != (i < 50 || i >= 60) {
			t.Fatalf("entry %d: found %v", i, got)
		}
	}
	if st := v4TestVerify(t, y); st.Slots != 290 {
		t.Fatalf("%d slots", st.Slots)
	}
	if y.jEnd != v4JournalHeaderLen {
		t.Fatal("no checkpoint after the replay")
	}
}

// TestV4DamageStaysVisible: a sector that nobody wrote went bad. Replay must not hide it behind a new checksum.
func TestV4DamageStaysVisible(t *testing.T) {
	dir := v4TestDir(t, 1)
	x := v4TestIndex(t, dir)
	k := v4TestKey(1, 0, 7)
	v4TestWrite(t, x, v4TestOps(opAdd, 1, k)...)
	if _, err := x.tables[0].f.WriteAt([]byte{1}, x.offset(0)+3000); err != nil {
		t.Fatal(err)
	}
	x.closeFiles()
	v4TestReboot(t, dir)
	y := v4TestIndex(t, dir)
	if _, _, err := y.lookup(k); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("lookup in the damaged bucket: %v", err)
	}
	if got := v4TestGroups(t, y, v4TestKey(1, 1, 7)); got != nil {
		t.Fatalf("other bucket: %v", got)
	}
	if st, err := y.verify(); err != nil || st.BadChecksum != 1 {
		t.Fatalf("verify: %+v, %v", st, err)
	}
	failed, err := y.write(v4TestOps(opAdd, 1, v4TestKey(1, 0, 8), v4TestKey(1, 1, 8)))
	if failed != 1 || err == nil || v4TestGroups(t, y, v4TestKey(1, 1, 8)) == nil {
		t.Fatalf("only the write to the damaged bucket fails: %d, %v", failed, err)
	}
}

func TestV4UnfinishedJournal(t *testing.T) {
	dir := v4TestDir(t, 1)
	x := v4TestIndex(t, dir)
	k := v4TestKey(1, 0, 7)
	v4TestWrite(t, x, v4TestOps(opAdd, 1, k)...)
	end := x.jEnd
	rec := v4EncodeRecord(x.jSeq, 99, []v4Entry{{v4Pos(0, 0, 1), 0}, {v4Pos(0, 0, 0), 0}})
	if _, err := x.jnl.WriteAt(rec[:len(rec)-1], end); err != nil {
		t.Fatal(err)
	}
	x.closeFiles()
	y := v4TestIndex(t, dir)
	if v4TestGroups(t, y, k) == nil || y.jEnd != end {
		t.Fatalf("journal ends at %d, want %d", y.jEnd, end)
	}
	// a header that got lost right after the journal was emptied
	if err := errors.Join(y.locked(y.checkpoint), y.jnl.Truncate(0), y.jnl.Truncate(v4JournalHeaderLen)); err != nil {
		t.Fatal(err)
	}
	v4TestWrite(t, y, v4TestOps(opAdd, 2, k)...)
	if got := v4TestGroups(t, y, k); len(got) != 2 {
		t.Fatalf("after a lost header: %v", got)
	}
}

// TestV4ReaderRepairs: a killed writer left half a bucket; a process that only reads repairs it
func TestV4ReaderRepairs(t *testing.T) {
	dir := v4TestDir(t, 1)
	reader := v4TestIndex(t, dir)
	x := v4TestIndex(t, dir)
	k := v4TestKey(1, 0, 7)
	v4TestStopAt(x, "journal synced", 1)
	_, _ = x.write(v4TestOps(opAdd, 1, k))
	half := make([]byte, 8)
	half[0] = 1 // checksum without its bucket
	if _, err := x.tables[0].f.WriteAt(half, x.offset(0)); err != nil {
		t.Fatal(err)
	}
	x.closeFiles()
	if got := v4TestGroups(t, reader, k); !slices.Equal(got, []int64{1}) {
		t.Fatalf("groups %v", got)
	}
}

// TestV4FailedCheckpoint: after a failed fsync of a table every batch is replayed before the next checkpoint
func TestV4FailedCheckpoint(t *testing.T) {
	for _, same := range []bool{true, false} {
		dir := v4TestDir(t, 1)
		x := v4TestIndex(t, dir)
		k := v4TestKey(1, 0, 7)
		v4TestWrite(t, x, v4TestOps(opAdd, 1, k)...)
		table := x.tables[0].f
		r, w, err := os.Pipe() // fsync of a pipe fails
		if err != nil {
			t.Fatal(err)
		}
		x.tables[0].f = w
		if err := x.locked(x.checkpoint); err == nil {
			t.Fatal("checkpoint worked")
		}
		x.tables[0].f = table
		r.Close()
		w.Close()
		if _, err := table.WriteAt(make([]byte, V4MinBucketSize), x.offset(0)); err != nil { // the write the disk lost
			t.Fatal(err)
		}
		if !same {
			x.closeFiles()
			x = v4TestIndex(t, dir)
		}
		v4TestWrite(t, x, v4TestOps(opAdd, 1, v4TestKey(1, 1, 7))...)
		if v4TestGroups(t, x, k) == nil {
			t.Fatalf("same process %v: entry lost", same)
		}
	}
}

// TestV4FailedCheckpointPeer: the process whose checkpoint failed is gone; one that was open all the time and knows the
// whole journal must replay it, too, before it empties it
func TestV4FailedCheckpointPeer(t *testing.T) {
	dir := v4TestDir(t, 1)
	x, peer := v4TestIndex(t, dir), v4TestIndex(t, dir)
	k := v4TestKey(1, 0, 7)
	v4TestWrite(t, x, v4TestOps(opAdd, 1, k)...)
	if err := peer.locked(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := x.jnl.WriteAt(v4JournalHeader{seq: x.jSeq, bootID: v4BootUnsure}.encode(), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := x.tables[0].f.WriteAt(make([]byte, V4MinBucketSize), x.offset(0)); err != nil { // the write the disk lost
		t.Fatal(err)
	}
	x.closeFiles()
	if err := peer.close(); err != nil {
		t.Fatal(err)
	}
	if v4TestGroups(t, v4TestIndex(t, dir), k) == nil {
		t.Fatal("entry lost")
	}
}

// TestV4FailedCatchUp: a catch-up fails after another process emptied the journal; the next one starts from its beginning
func TestV4FailedCatchUp(t *testing.T) {
	dir := v4TestDir(t, 1)
	x, other := v4TestIndex(t, dir), v4TestIndex(t, dir)
	keys := []int64{v4TestKey(1, 0, 7), v4TestKey(1, 0, 8), v4TestKey(1, 0, 9), v4TestKey(1, 0, 10)}
	v4TestWrite(t, x, v4TestOps(opAdd, 1, keys[0])...)
	v4TestWrite(t, x, v4TestOps(opAdd, 1, keys[1])...)
	if err := other.locked(other.checkpoint); err != nil {
		t.Fatal(err)
	}
	v4TestStopAt(other, "journal synced", 1)
	_, _ = other.write(v4TestOps(opAdd, 1, keys[2]))
	other.closeFiles()
	journal := x.jnl
	readOnly, err := os.Open(journal.Name())
	if err != nil {
		t.Fatal(err)
	}
	x.jnl = readOnly
	if err := x.locked(func() error { return nil }); err == nil {
		t.Fatal("wrote a read-only journal")
	}
	readOnly.Close()
	x.jnl = journal
	v4TestWrite(t, x, v4TestOps(opAdd, 1, keys[3])...)
	x.closeFiles()
	st, err := os.Stat(journal.Name())
	if err != nil {
		t.Fatal(err)
	}
	v4TestReboot(t, dir)
	y := v4TestIndex(t, dir)
	if want := int64(v4JournalHeaderLen + 2*(v4RecordHeaderLen+2*v4EntryLen) + 2*v4RecordHeaderLen); st.Size() != want {
		t.Fatalf("the journal has %d bytes, want %d without a gap", st.Size(), want)
	}
	for i, k := range keys {
		if v4TestGroups(t, y, k) == nil {
			t.Fatalf("entry %d lost", i)
		}
	}
}

// TestV4SpillMoves: a key moves between its home bucket and the next one while others look it up. It is always known.
func TestV4SpillMoves(t *testing.T) {
	dir := v4TestDir(t, 1)
	x, reader := v4TestIndex(t, dir), v4TestIndex(t, dir)
	k := v4TestKey(1, 0, 600)
	var fill []int64
	for i := uint64(1); i <= uint64(V4Slots(V4MinBucketSize)); i++ {
		fill = append(fill, v4TestKey(1, 0, i))
	}
	v4TestWrite(t, x, v4TestOps(opAdd, 1, fill...)...)
	v4TestWrite(t, x, v4TestOps(opAdd, 1, k)...) // spills
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 300 {
			from, to := uint32(1+i%2), uint32(2-i%2)
			// free a home slot, move there, fill the slot again: the next round spills
			var ops []v4Op
			if i%2 == 0 {
				ops = v4TestOps(opRemove, 1, fill[0])
			}
			ops = append(ops, v4Op{kind: opAdd, k: k, value: to}, v4Op{kind: opRemove, k: k, value: from})
			if failed, err := x.write(ops); failed != 0 || err != nil {
				t.Errorf("write: %d %v", failed, err)
			}
			if i%2 == 1 {
				if failed, err := x.write(v4TestOps(opAdd, 1, fill[0])); failed != 0 || err != nil {
					t.Errorf("write: %d %v", failed, err)
				}
			}
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		if groups, _, err := reader.lookup(k); err != nil || len(groups) == 0 {
			t.Errorf("lookup: %v %v", groups, err)
			<-done
			running = false
		}
	}
	v4TestVerify(t, x)
}

// TestV4Processes writes, reads and prunes through three open indexes at once
func TestV4Processes(t *testing.T) {
	dir := v4TestDir(t, 2)
	const n = 3000
	key := func(i int) int64 { return V3Key(v4TestSalt[:], fmt.Sprintf("<%d@x>", i)) }
	var wg sync.WaitGroup
	done := make(chan struct{})
	for p := range 2 {
		x := v4TestIndex(t, dir)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := p; i < n; i += 100 {
				var ops []v4Op
				for j := i; j < min(i+100, n); j += 2 {
					ops = append(ops, v4Op{kind: opAdd, k: key(j), value: 1}, v4Op{kind: opReject, k: key(n + j), value: 5})
				}
				if failed, err := x.write(ops); failed != 0 || err != nil {
					t.Errorf("write: %d %v", failed, err)
				}
				if i%700 == p {
					if err := x.locked(x.checkpoint); err != nil {
						t.Error(err)
					}
				}
				for j := p; j < i; j += 2 { // an entry never disappears once it was written
					if groups, _, err := x.lookup(key(j)); err != nil || len(groups) != 1 {
						t.Errorf("entry %d: %v %v", j, groups, err)
						return
					}
				}
			}
		}()
	}
	pruner := v4TestIndex(t, dir)
	pruned := make(chan struct{})
	go func() {
		defer close(pruned)
		for {
			select {
			case <-done:
				return
			default:
				if _, err := pruner.prune(int(rand.Uint32N(V3NumFiles)), 0, 6); err != nil {
					t.Error(err)
				}
			}
		}
	}()
	wg.Wait()
	close(done)
	<-pruned
	for f := range V3NumFiles {
		if _, err := pruner.prune(f, 0, 6); err != nil {
			t.Fatal(err)
		}
	}
	if st := v4TestVerify(t, pruner); st.Locations != n || st.Rejects != 0 {
		t.Fatalf("%+v", st)
	}
}

func TestV4PruneRejects(t *testing.T) {
	h := v4TestOpen(t, v4TestDir(t, 9)) // two portions per file
	day := int64(20000)
	h.setClock(func() time.Time { return time.Unix(day*secondsPerDay, 0) })
	for i := range 200 {
		h.AddReject(fmt.Sprintf("<old-%d@x>", i))
		h.AddArticle(fmt.Sprintf("<keep-%d@x>", i), 3)
	}
	histTestWaitIdle(t, h)
	h.setClock(func() time.Time { return time.Unix((day+10)*secondsPerDay, 0) })
	for i := range 10 {
		h.AddReject(fmt.Sprintf("<new-%d@x>", i))
	}
	histTestWaitIdle(t, h)
	if n, err := h.PruneRejects(5, nil); n != 200 || err != nil {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if st := v4TestVerify(t, h.v4); st.Rejects != 10 || st.Locations != 200 {
		t.Fatalf("%+v", st)
	}
}

// TestV4Builder builds a file whose buckets overflow, the last one into the first
func TestV4Builder(t *testing.T) {
	dir := v4TestDir(t, 1)
	path := filepath.Join(dir, V4FileName(0)+".new")
	w, err := NewV4Builder(path, 0, V4MinBucketSize, 1, v4TestSalt)
	if err != nil {
		t.Fatal(err)
	}
	add := func(home uint64, n uint64) {
		for i := uint64(1); i <= n; i++ {
			if err := w.AddLocation(v4TestKey(1, home, i), 5); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(0, 200)
	for i := uint64(300); i < 310; i++ {
		if err := w.AddReject(v4TestKey(1, 0, i), 100); err != nil {
			t.Fatal(err)
		}
	}
	add(1, 430)
	if err := w.AddReject(v4TestKey(1, 1, 700), 100); err != nil { // the bucket is full: a location makes room
		t.Fatal(err)
	}
	if err := w.AddLocation(v4TestKey(1, 0, 900), 5); err == nil {
		t.Fatal("bucket 0 after bucket 1 accepted")
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	if w.Slots != 641 {
		t.Fatalf("%d slots", w.Slots)
	}
	if err := os.Rename(path, strings.TrimSuffix(path, ".new")); err != nil {
		t.Fatal(err)
	}
	x := v4TestIndex(t, dir)
	for home, n := range []uint64{200, 430} {
		for i := uint64(1); i <= n; i++ {
			if v4TestGroups(t, x, v4TestKey(1, uint64(home), i)) == nil {
				t.Fatalf("home %d entry %d missing", home, i)
			}
		}
	}
	if st := v4TestVerify(t, x); st.Spilled != 91 || st.Rejects != 11 {
		t.Fatalf("%+v", st)
	}

	w, err = NewV4Builder(path, 0, V4MinBucketSize, 1, v4TestSalt)
	if err != nil {
		t.Fatal(err)
	}
	add(0, 330)
	add(1, 400)
	if err := w.Finish(); !errors.Is(err, ErrV4Full) {
		t.Fatalf("too many entries: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the unfinished file stayed: %v", err)
	}
}

// TestV4BuilderMerges: keys that differ only in the bits v4 does not keep are one key
func TestV4BuilderMerges(t *testing.T) {
	dir := v4TestDir(t, 1)
	path := filepath.Join(dir, V4FileName(0))
	w, err := NewV4Builder(path+".new", 0, V4MinBucketSize, 1, v4TestSalt)
	if err != nil {
		t.Fatal(err)
	}
	a, b, c := v4TestKey(1, 0, 5), v4TestKey(1, 0, 6), v4TestKey(1, 0, 7)
	if err := errors.Join(w.AddLocation(a, 7), w.AddLocation(a, 8), w.AddLocation(a+1, 7), w.AddLocation(a+1, 9), w.AddReject(a+2, 50),
		w.AddReject(b, 50), w.AddReject(b+1, 60), w.AddReject(c, 50), w.AddLocation(c+1, 3), w.Finish()); err != nil {
		t.Fatal(err)
	}
	if w.Slots != 5 || w.Merged != 4 {
		t.Fatalf("%d slots, %d merged", w.Slots, w.Merged)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	x := v4TestIndex(t, dir)
	for k, want := range map[int64][]int64{a: {7, 8, 9}, b: nil, c: {3}} {
		if got, found, err := x.lookup(k); err != nil || !found || !slices.Equal(got, want) {
			t.Errorf("key %x: %v %v %v, want %v", k, got, found, err, want)
		}
	}
	if st := v4TestVerify(t, x); st.Rejects != 1 {
		t.Errorf("%+v", st)
	}
}

// TestV4Grow doubles an index with spilled locations and rejects, once stopped half-way, and compares every answer
func TestV4Grow(t *testing.T) {
	dir := v4TestDir(t, 1)
	x := v4TestIndex(t, dir)
	r := rand.New(rand.NewPCG(5, 5))
	want := make(map[int64][]int64)
	var ops []v4Op
	for i := range 16 * 400 {
		k := int64(r.Uint64())
		if i%10 == 0 && V3File(k) != 0 { // file 0 gets full buckets, which drop rejects
			want[k] = nil
			ops = append(ops, v4Op{kind: opReject, k: k, value: 9})
			continue
		}
		want[k] = []int64{int64(1 + i%50)}
		ops = append(ops, v4Op{kind: opAdd, k: k, value: uint32(1 + i%50)})
	}
	for i := range 200 { // file 0 bucket 1 overflows into bucket 0
		k := v4TestKey(1, 1, uint64(1+i)<<20|uint64(i))
		want[k] = []int64{7}
		ops = append(ops, v4Op{kind: opAdd, k: k, value: 7})
	}
	v4TestWrite(t, x, ops...)
	if st := v4TestVerify(t, x); st.Spilled == 0 {
		t.Fatal("nothing spilled")
	}
	x.closeFiles() // the journal still holds the batches, as after a kill
	check := func(b, fpBits uint, buckets uint64) {
		t.Helper()
		y := v4TestIndex(t, dir)
		for k, groups := range want {
			got, found, err := y.lookup(k)
			if err != nil || !found || !slices.Equal(got, groups) {
				t.Fatalf("2^%d buckets, key %x: %v %v %v, want %v", b, uint64(k), got, found, err, groups)
			}
		}
		st := v4TestVerify(t, y)
		if st.MaxLog2Buckets != b || st.MinFPBits != fpBits || st.Buckets != buckets || st.Slots != uint64(len(want)) {
			t.Fatalf("2^%d buckets, %d bits: %+v", b, fpBits, st)
		}
		// writes find the grown entries
		for k, groups := range want {
			if groups != nil {
				v4TestWrite(t, y, v4Op{kind: opAdd, k: k, value: uint32(groups[0])}, v4Op{kind: opReject, k: k, value: 9})
				break
			}
		}
		if after := v4TestVerify(t, y); after.Slots != st.Slots {
			t.Fatalf("an old entry was stored again: %d slots, before %d", after.Slots, st.Slots)
		}
		y.closeFiles()
		v4TestReboot(t, dir) // everything in the journal is replayed
	}
	check(1, 40, 32)
	// a run that is killed after some files: file c can not be written
	block := filepath.Join(dir, V4FileName(12)+".new")
	if err := os.MkdirAll(filepath.Join(block, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	x = v4TestIndex(t, dir)
	v4TestWrite(t, x, v4Op{kind: opAdd, k: v4TestKey(1, 1, 1<<20), value: 7}) // stored already
	v4TestWrite(t, x, v4Op{kind: opAdd, k: v4TestKey(1, 1, 3), value: 7}, v4Op{kind: opRemove, k: v4TestKey(1, 1, 3), value: 7})
	if err := x.growAll(context.Background(), dir, true); err == nil {
		t.Fatal("grew over a directory")
	}
	x.closeFiles()
	v4TestReboot(t, dir)
	check(2, 39, 12*4+4*2)
	if err := os.RemoveAll(block); err != nil {
		t.Fatal(err)
	}
	// finished although the index is less than half full now
	if err := V4Grow(context.Background(), dir, false); err != nil {
		t.Fatal(err)
	}
	check(2, 39, 64)
	if err := V4Grow(context.Background(), dir, false); err != nil { // about a third full
		t.Fatal(err)
	}
	check(2, 39, 64)
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if err := V4Grow(stopped, dir, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("not stopped: %v", err)
	}
	check(2, 39, 64)
	for b := uint(3); b <= 9; b++ {
		if err := V4Grow(context.Background(), dir, true); err != nil {
			t.Fatal(err)
		}
		check(b, 41-b, 16<<b)
	}
	if err := V4Grow(context.Background(), dir, true); err == nil || !strings.Contains(err.Error(), "can not grow") {
		t.Fatalf("no fingerprint bits left: %v", err)
	}
	check(9, 32, 16<<9)
}

// TestV4Open: who may open what
func TestV4Open(t *testing.T) {
	dir := v4TestDir(t, 1)
	histTestEnable(t, true)
	for _, format := range []int{HistoryFormatV2, HistoryFormatV3} {
		cfg := histTestConfig(dir)
		cfg.Format = format
		if _, err := NewHistory(cfg, nil); err == nil {
			t.Fatalf("opened as v%d", format)
		}
	}
	text, err := os.ReadFile(filepath.Join(dir, V3VersionFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := V3ParseVersionFile(string(text)); err == nil {
		t.Fatal("a v3 tool accepts the VERSION file")
	}
	h := v4TestOpen(t, dir)
	lock := filepath.Join(dir, V3InitLockFile)
	if v3TestFlock(t, lock, syscall.LOCK_EX) {
		t.Fatal("a build can start while the index is open")
	}
	h.Close()
	if !v3TestFlock(t, lock, syscall.LOCK_EX) {
		t.Fatal("the lock is still held after Close")
	}
	// a table of another index
	w, err := NewV4Builder(filepath.Join(dir, V4FileName(3)+".new"), 3, V4MinBucketSize, 1, [V3SaltSize]byte{9})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(w.Finish(), os.Rename(filepath.Join(dir, V4FileName(3)+".new"), filepath.Join(dir, V4FileName(3)))); err != nil {
		t.Fatal(err)
	}
	if _, err := NewHistory(histTestConfig(dir), nil); err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("a table with another salt: %v", err)
	}
}

func TestV4Format(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 1000 {
		k := int64(r.Uint64())
		g := v4Geom{b: 1 + r.UintN(V4MaxLog2Buckets), fpBits: v4FPBits}
		home, fp := g.locate(k)
		if got := uint64(V3File(k))<<60 | home<<(60-g.b) | fp<<(20-g.b); got != uint64(k)&^(1<<(20-g.b)-1) {
			t.Fatalf("key %x, b %d: parts give %x", uint64(k), g.b, got)
		}
		g.fpBits = 37
		if _, short := g.locate(k); short != fp&^7 {
			t.Fatalf("fingerprint %x with 37 bits: %x", fp, short)
		}
		v, code := r.Uint32N(V4MaxGroupID+1), uint8(1+r.UintN(3))
		if s := v4Slot(fp, v, code); s>>24 != fp || v4Value(s) != v || v4Code(s) != code {
			t.Fatalf("slot %x", s)
		}
	}
	for slots, want := range map[int64]uint{0: 1, 441: 1, 442: 2, 883: 2, 884: 3} { // 340 slots, build below 65%
		if b, err := V4Log2Buckets(slots, V4MinBucketSize); b != want || err != nil {
			t.Errorf("%d entries: 2^%d buckets, %v", slots, b, err)
		}
	}
	if _, err := V4Log2Buckets(1<<40, V4DefaultBucketSize); err == nil {
		t.Error("too many entries accepted")
	}
	rec := v4EncodeRecord(7, 3, []v4Entry{{v4Pos(15, 1<<20-1, 8191), 9}})
	if batch, entries, n := v4DecodeRecord(7, append(slices.Clone(rec), 1, 2)); batch != 3 || len(entries) != 1 || n != len(rec) {
		t.Errorf("record: %d %v %d", batch, entries, n)
	} else if f, b, w := entries[0].at(); f != 15 || b != 1<<20-1 || w != 8191 {
		t.Errorf("entry at %d %d %d", f, b, w)
	}
	if _, _, n := v4DecodeRecord(8, rec); n != 0 {
		t.Error("record of another sequence accepted")
	}
	for i := range rec {
		rec[i] ^= 1
		if _, _, n := v4DecodeRecord(7, rec); n != 0 {
			t.Errorf("record with a wrong byte %d accepted", i)
		}
		rec[i] ^= 1
	}
}
