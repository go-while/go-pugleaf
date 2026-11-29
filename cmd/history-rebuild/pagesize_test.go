package main

// Tests of plan sqlite-pagesize-64k: -convert-pagesize rewrites the 16 history files with the
// new page size and keeps every entry; a file still open elsewhere is skipped. The history
// lives below t.TempDir(); ./data is never used.

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
)

// psOpenHistory opens a real history index in dir whose new files get pageSize
func psOpenHistory(t *testing.T, dir string, pageSize int) *history.History {
	t.Helper()
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.HistoryDir = dir
	cfg.BatchTimeout = 50
	cfg.PageSize = pageSize
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func psLookupAll(t *testing.T, h *history.History, ids []string) map[string][]history.Location {
	t.Helper()
	got := make(map[string][]history.Location, len(ids))
	for _, id := range ids {
		locs, err := h.LookupLocations(id)
		if err != nil {
			t.Fatalf("LookupLocations(%s): %v", id, err)
		}
		got[id] = locs
	}
	return got
}

func psFilePageSizes(t *testing.T, dir string) []int {
	t.Helper()
	sizes := make([]int, 16)
	for i := range sizes {
		ps, ok, err := database.ReadSQLitePageSize(historyFilePath(dir, i))
		if err != nil || !ok {
			t.Fatalf("page size of file %d: %v %v", i, ok, err)
		}
		sizes[i] = ps
	}
	return sizes
}

func TestConvertHistoryPageSize(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	h := psOpenHistory(t, dir, 4096)
	var ids []string
	for i := 0; i < 500; i++ {
		id := fmt.Sprintf("<ps.%d@history.invalid>", i)
		ids = append(ids, id)
		h.AddArticleAt(id, int64(1+i%3), int64(i+1))
		if i%5 == 0 { // a crosspost
			h.AddArticleAt(id, 7, int64(i+100))
		}
	}
	xrefWaitPending(t, h)
	before := psLookupAll(t, h, ids)
	for _, id := range ids[:3] {
		if len(before[id]) == 0 {
			t.Fatalf("%s not in the history before the conversion", id)
		}
	}

	// still open: every file is busy, nothing changes
	if n := convertHistoryPageSize(context.Background(), dir, database.DefaultSQLitePageSize); n != 16 {
		t.Fatalf("history open: %d files not converted, want 16", n)
	}
	for i, ps := range psFilePageSizes(t, dir) {
		if ps != 4096 {
			t.Fatalf("history open: file %d page size %d, want 4096", i, ps)
		}
	}

	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := convertHistoryPageSize(context.Background(), dir, database.DefaultSQLitePageSize); n != 0 {
		t.Fatalf("history closed: %d files not converted, want 0", n)
	}
	for i, ps := range psFilePageSizes(t, dir) {
		if ps != database.DefaultSQLitePageSize {
			t.Fatalf("file %d page size %d after the conversion, want %d", i, ps, database.DefaultSQLitePageSize)
		}
	}
	// a second run finds nothing to do
	if n := convertHistoryPageSize(context.Background(), dir, database.DefaultSQLitePageSize); n != 0 {
		t.Fatalf("second run: %d files not converted", n)
	}

	h2 := psOpenHistory(t, dir, 0)
	after := psLookupAll(t, h2, ids)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("history lookups differ after the conversion")
	}
}
