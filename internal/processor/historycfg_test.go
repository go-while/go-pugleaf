package processor

import (
	"path/filepath"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history"
)

// hcTestChecker is a GroupDBChecker of the config tests (pointer receiver: the config stays
// comparable with ==)
type hcTestChecker struct{ has bool }

func (c *hcTestChecker) GroupDBsHaveArticles() (bool, error) { return c.has, nil }

// TestHistoryConfigForCacheKnobs: the history configuration NewProcessorE opens the index
// with carries HistoryPageCacheMB / HistoryMmapMB (plan history-cache-knobs), HistoryAllowInit
// and the group database check (plan history-v3), and keeps the hardcoded values.
func TestHistoryConfigForCacheKnobs(t *testing.T) {
	oldCache, oldMmap, oldInit := HistoryPageCacheMB, HistoryMmapMB, HistoryAllowInit
	t.Cleanup(func() { HistoryPageCacheMB, HistoryMmapMB, HistoryAllowInit = oldCache, oldMmap, oldInit })

	chk := &hcTestChecker{}
	for _, tc := range []struct {
		cache, mmap int
		allowInit   bool
		groupDBs    history.GroupDBChecker
	}{
		{0, 0, false, nil},
		{64, 256, false, chk},
		{1, 2047, true, chk},
	} {
		HistoryPageCacheMB, HistoryMmapMB, HistoryAllowInit = tc.cache, tc.mmap, tc.allowInit
		cfg := HistoryConfigFor("/srv/pugleaf-data", 5, tc.groupDBs)
		if cfg.PageCacheMB != tc.cache || cfg.MmapMB != tc.mmap {
			t.Errorf("globals %d/%d: config PageCacheMB=%d MmapMB=%d", tc.cache, tc.mmap, cfg.PageCacheMB, cfg.MmapMB)
		}
		want := history.HistoryConfig{
			HistoryDir:      filepath.Join("/srv/pugleaf-data", "history"),
			CacheExpires:    60,
			CachePurge:      15,
			ShardMode:       history.SHARD_16_256,
			MaxConnections:  8,
			UseShortHashLen: 5,
			PageCacheMB:     tc.cache,
			MmapMB:          tc.mmap,
			AllowInit:       tc.allowInit,
			GroupDBs:        tc.groupDBs,
		}
		if *cfg != want {
			t.Errorf("globals %d/%d/%v: config %+v, want %+v", tc.cache, tc.mmap, tc.allowInit, *cfg, want)
		}
	}
}
