package history

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Tests of plan sqlite-pagesize-64k: a history file created now gets the configured page size
// (default NewShardPageSize, 64 KiB); an existing file keeps its own.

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
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryShardPageSize(t *testing.T) {
	if NewShardPageSize != 65536 {
		t.Fatalf("NewShardPageSize = %d, want 65536", NewShardPageSize)
	}
	def := t.TempDir()
	psOpenShards(t, def, 0)
	small := t.TempDir()
	psOpenShards(t, small, 4096)
	for i := 0; i < 16; i++ {
		if ps := psShardPageSize(t, def, i); ps != 65536 {
			t.Errorf("default: file %d page size %d, want 65536", i, ps)
		}
		if ps := psShardPageSize(t, small, i); ps != 4096 {
			t.Errorf("PageSize 4096: file %d page size %d, want 4096", i, ps)
		}
	}
	// existing files keep their page size
	psOpenShards(t, small, 65536)
	for i := 0; i < 16; i++ {
		if ps := psShardPageSize(t, small, i); ps != 4096 {
			t.Errorf("reopened: file %d page size %d, want 4096 (unchanged)", i, ps)
		}
	}
	// an invalid value falls back to NewShardPageSize
	odd := t.TempDir()
	psOpenShards(t, odd, 5000)
	if ps := psShardPageSize(t, odd, 0); ps != 65536 {
		t.Errorf("PageSize 5000: page size %d, want 65536", ps)
	}
}
