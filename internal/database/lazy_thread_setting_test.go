package database

import (
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
)

// TestLazyThreadSetting: applyLazyThreadSetting turns the admin setting LazyThreading into
// DBConfig.LazyThreadChunk: missing or "false" = 0 (off, the default), "true" =
// LazyThreadDefaultChunk, and a chunk the caller already set stays. It reads the shared main
// database directly (a bare Database without a config cache), so the shared test database's own
// DBConfig is never touched.
func TestLazyThreadSetting(t *testing.T) {
	mainDB := w0DB(t).mainDB
	t.Cleanup(func() {
		if _, err := RetryableExec(mainDB, `DELETE FROM config WHERE key = ?`, config.CFG_KEY_LAZY_THREADING); err != nil {
			t.Errorf("remove %s: %v", config.CFG_KEY_LAZY_THREADING, err)
		}
	})
	chunkFor := func(stored string, preset int) int {
		t.Helper()
		if stored == "" {
			if _, err := RetryableExec(mainDB, `DELETE FROM config WHERE key = ?`, config.CFG_KEY_LAZY_THREADING); err != nil {
				t.Fatalf("remove %s: %v", config.CFG_KEY_LAZY_THREADING, err)
			}
		}
		db := &Database{mainDB: mainDB, dbconfig: &DBConfig{LazyThreadChunk: preset}}
		if stored != "" {
			if err := db.SetConfigValue(config.CFG_KEY_LAZY_THREADING, stored); err != nil {
				t.Fatalf("set %s=%s: %v", config.CFG_KEY_LAZY_THREADING, stored, err)
			}
		}
		if err := db.applyLazyThreadSetting(); err != nil {
			t.Fatalf("applyLazyThreadSetting (%q): %v", stored, err)
		}
		return db.dbconfig.LazyThreadChunk
	}
	for _, tc := range []struct {
		name   string
		stored string // "" = key missing
		preset int
		want   int
	}{
		{"missing key is off", "", 0, 0},
		{"false is off", "false", 0, 0},
		{"junk is off", "yes", 0, 0},
		{"true is on", "true", 0, LazyThreadDefaultChunk},
		{"caller chunk wins over off", "false", 7, 7},
		{"caller chunk wins over on", "true", 7, 7},
	} {
		if got := chunkFor(tc.stored, tc.preset); got != tc.want {
			t.Errorf("%s: LazyThreadChunk = %d, want %d", tc.name, got, tc.want)
		}
	}
}
