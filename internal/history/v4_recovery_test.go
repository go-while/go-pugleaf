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
