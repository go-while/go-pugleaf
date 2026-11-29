package history

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Tests of plan sqlite-pagesize-64k: a history file created now gets the configured page size
// (default NewShardPageSize = DefaultShardPageSize); an existing file keeps its own.

// psShardPageSize reads the page size from the SQLite header of history file dbIndex in dir.
func psShardPageSize(t *testing.T, dir string, dbIndex int) int {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, fmt.Sprintf("hashdb_%x.sqlite3", dbIndex)))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var hdr [100]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		t.Fatalf("read header of file %d: %v", dbIndex, err)
	}
	if string(hdr[:16]) != "SQLite format 3\x00" {
		t.Fatalf("file %d has no SQLite header", dbIndex)
	}
	ps := int(binary.BigEndian.Uint16(hdr[16:18]))
	if ps == 1 {
		ps = 65536
	}
	return ps
}

func psOpenShards(t *testing.T, dir string, pageSize int) {
	t.Helper()
	s, err := NewSQLite3ShardedDB(&ShardConfig{BaseDir: dir, MaxOpenPerDB: 2, PageSize: pageSize}, false)
	if err != nil {
		t.Fatalf("NewSQLite3ShardedDB(page size %d): %v", pageSize, err)
	}
	var mode string
	if err := s.DBPools[0].DB.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode %q, want wal", mode)
	}
	// the checkpoint follows the page size of the opened file
	var ps, walPages int64
	if err := s.DBPools[0].DB.QueryRow("PRAGMA page_size").Scan(&ps); err != nil {
		t.Fatal(err)
	}
	if err := s.DBPools[0].DB.QueryRow("PRAGMA wal_autocheckpoint").Scan(&walPages); err != nil {
		t.Fatal(err)
	}
	if want := WALCheckpointPages(WALAutoCheckpointBytes, int(ps)); walPages != want {
		t.Errorf("wal_autocheckpoint %d with page size %d, want %d", walPages, ps, want)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryShardPageSize(t *testing.T) {
	if NewShardPageSize != DefaultShardPageSize {
		t.Fatalf("NewShardPageSize = %d, want DefaultShardPageSize %d", NewShardPageSize, DefaultShardPageSize)
	}
	other := 4096
	if DefaultShardPageSize == 4096 {
		other = 65536
	}
	def := t.TempDir()
	psOpenShards(t, def, 0)
	small := t.TempDir()
	psOpenShards(t, small, other)
	for i := 0; i < 16; i++ {
		if ps := psShardPageSize(t, def, i); ps != DefaultShardPageSize {
			t.Errorf("default: file %d page size %d, want %d", i, ps, DefaultShardPageSize)
		}
		if ps := psShardPageSize(t, small, i); ps != other {
			t.Errorf("PageSize %d: file %d page size %d", other, i, ps)
		}
	}
	// existing files keep their page size
	psOpenShards(t, small, DefaultShardPageSize)
	for i := 0; i < 16; i++ {
		if ps := psShardPageSize(t, small, i); ps != other {
			t.Errorf("reopened: file %d page size %d, want %d (unchanged)", i, ps, other)
		}
	}
	// an invalid value falls back to NewShardPageSize
	odd := t.TempDir()
	psOpenShards(t, odd, 5000)
	if ps := psShardPageSize(t, odd, 0); ps != NewShardPageSize {
		t.Errorf("PageSize 5000: page size %d, want %d", ps, NewShardPageSize)
	}
}
