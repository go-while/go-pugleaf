//go:build unix

package history

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A broken completion marker must not turn a later synced update into an
// apparent unfinished tail, even when both table writes are fully durable.
func TestV4JournalInteriorDamage(t *testing.T) {
	for _, reboot := range []bool{false, true} {
		t.Run(fmt.Sprintf("reboot=%v", reboot), func(t *testing.T) {
			dir := v4TestDir(t, 1)
			x := v4TestIndex(t, dir)
			k := v4TestKey(1, 0, 9)
			v4TestWrite(t, x, v4Op{kind: opAdd, k: k, value: 7, num: 41})
			marker := x.jEnd - v4RecordHeaderLen
			v4TestWrite(t, x, v4Op{kind: opAdd, k: k, value: 7, num: 42})
			if err := errors.Join(x.tables[0].f.Sync(), x.jnl.Sync()); err != nil {
				t.Fatal(err)
			}
			x.closeFiles()
			if reboot {
				v4TestReboot(t, dir)
			}
			read := func(name string) []byte {
				t.Helper()
				p, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			original := read(V4FileName(0))
			journal := read(V4JournalFile)
			journal[marker] ^= 1
			if err := os.WriteFile(filepath.Join(dir, V4JournalFile), journal, 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := V4Verify(dir); err == nil || !strings.Contains(err.Error(), "damaged journal") {
				t.Errorf("verify accepted interior damage: %v", err)
			}
			if !bytes.Equal(read(V4FileName(0)), original) || !bytes.Equal(read(V4JournalFile), journal) {
				t.Error("recovery modified a synced table or the damaged journal")
			}
		})
	}
}

// A damaged data record whose length is also corrupted must still be refused
// when a valid final batch follows it, even without a completion marker.
func TestV4JournalInteriorDamageCorruptLength(t *testing.T) {
	dir := v4TestDir(t, 1)
	x := v4TestIndex(t, dir)
	k1 := v4TestKey(1, 0, 9)
	k2 := v4TestKey(1, 1, 11)
	v4TestWrite(t, x, v4Op{kind: opAdd, k: k1, value: 7, num: 41})
	afterFirst := x.jEnd
	x.testStop = func(step string) error {
		if step == "journal synced" {
			return errors.New("stop before table write and marker")
		}
		return nil
	}
	if _, err := x.write([]v4Op{{kind: opAdd, k: k2, value: 8, num: 42}}); err == nil {
		t.Fatal("expected injected stop")
	}
	x.closeFiles()

	jpath := filepath.Join(dir, V4JournalFile)
	journal, err := os.ReadFile(jpath)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(journal)) <= afterFirst {
		t.Fatalf("journal did not keep second batch: len=%d afterFirst=%d", len(journal), afterFirst)
	}
	// Corrupt both the CRC and payload length of the first record.
	journal[v4JournalHeaderLen] ^= 0xff
	journal[v4JournalHeaderLen+4] ^= 0x10
	if err := os.WriteFile(jpath, journal, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := V4Verify(dir); err == nil || !strings.Contains(err.Error(), "damaged journal") {
		t.Fatalf("verify accepted damaged record with corrupted length before valid final batch: %v", err)
	}
}

// An unfinished >16 MiB tail containing file=1 entries (whose upper pos bytes
// match a 16 MiB payload length) must be truncated cleanly in linear time.
func TestV4JournalLargeTornTail(t *testing.T) {
	dir := v4TestDir(t, 1)
	x := v4TestIndex(t, dir)
	seq := x.jSeq
	const nEntries = (17 << 20) / v4EntryLen
	entries := make([]v4Entry, nEntries)
	for i := range entries {
		entries[i] = v4Entry{
			pos:   v4Pos(1, uint64(i%2), i%100),
			value: uint64(i + 1),
		}
	}
	rec := v4EncodeRecord(seq, 1, entries)
	torn := rec[:len(rec)-v4EntryLen]
	if _, err := x.jnl.WriteAt(torn, x.jEnd); err != nil {
		t.Fatal(err)
	}
	x.closeFiles()

	x2 := v4TestIndex(t, dir)
	defer x2.closeFiles()
	st, err := os.Stat(filepath.Join(dir, V4JournalFile))
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != v4JournalHeaderLen {
		t.Fatalf("journal size after truncating torn tail = %d, want %d", st.Size(), v4JournalHeaderLen)
	}
	if _, _, n := v4DecodeRecord(seq, v4EncodeRecord(seq, 0, nil)); n != 0 {
		t.Fatalf("v4DecodeRecord accepted batch 0 (n=%d)", n)
	}
}

// TestV4LostMarkerPowerLoss: markWritten does not sync, so a completion marker
// reaches the disk together with the next batch. Power lost during that sync
// can leave one or more 16-byte marker slots all zero while the unacknowledged
// final batch behind them is complete: recovery must cut off that tail and keep
// the committed first batch.
func TestV4LostMarkerPowerLoss(t *testing.T) {
	for _, lostMarkers := range []int{1, 2} {
		t.Run(fmt.Sprintf("markers=%d", lostMarkers), func(t *testing.T) {
			dir := v4TestDir(t, 1)
			x := v4TestIndex(t, dir)
			k1, k2 := v4TestKey(1, 0, 9), v4TestKey(1, 1, 11)
			v4TestWrite(t, x, v4Op{kind: opAdd, k: k1, value: 7, num: 41})
			marker := x.jEnd - v4RecordHeaderLen
			if lostMarkers > 1 {
				// Simulate recover() writing a second un-synced completion marker in a row.
				if err := x.markWritten(x.jSeq, x.batch, &x.jEnd); err != nil {
					t.Fatal(err)
				}
			}
			x.testStop = func(step string) error {
				if step == "journal written" { // before the sync
					return errors.New("power lost")
				}
				return nil
			}
			if _, err := x.write([]v4Op{{kind: opAdd, k: k2, value: 8, num: 42}}); err == nil {
				t.Fatal("expected injected stop")
			}
			if _, err := x.jnl.WriteAt(make([]byte, lostMarkers*v4RecordHeaderLen), marker); err != nil {
				t.Fatal(err)
			}
			x.closeFiles()
			v4TestReboot(t, dir)
			rep, err := V4Verify(dir)
			if err != nil {
				t.Fatalf("the index does not open after a power loss: %v", err)
			}
			if rep.Damaged() {
				t.Fatalf("damaged index after power loss: %+v", rep)
			}
			x2 := v4TestIndex(t, dir)
			defer x2.closeFiles()
			locs1, found1, err := x2.lookupLocs(k1)
			if err != nil || !found1 || len(locs1) != 1 || locs1[0] != (Location{GroupID: 7, ArticleNum: 41}) {
				t.Fatalf("first entry lost or wrong: locs=%v found=%v err=%v", locs1, found1, err)
			}
			if locs2, found2, err := x2.lookupLocs(k2); err != nil || found2 || len(locs2) != 0 {
				t.Fatalf("unacknowledged second entry survived: locs=%v found=%v err=%v", locs2, found2, err)
			}
		})
	}
}
