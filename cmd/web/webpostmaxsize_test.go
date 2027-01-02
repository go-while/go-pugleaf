package main

import (
	"strconv"
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
)

// TestStoreWebPostMaxSize: -webpostmaxsize stores up to 16 MiB;
// 0 and refused values keep the stored one.
func TestStoreWebPostMaxSize(t *testing.T) {
	db := adfWebCmdDB
	old, err := db.GetConfigValue(config.CFG_KEY_WEBPOSTSIZE)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.SetConfigValue(config.CFG_KEY_WEBPOSTSIZE, old) })
	for _, tc := range []struct {
		n    int
		ok   bool
		want int64
	}{{16 << 20, true, 16 << 20}, {0, true, 16 << 20}, {16<<20 + 1, false, 16 << 20}, {1023, false, 16 << 20}, {-1, false, 16 << 20}, {1024, true, 1024}} {
		err := storeWebPostMaxSize(db, tc.n)
		if got, _ := db.GetConfigValue(config.CFG_KEY_WEBPOSTSIZE); (err == nil) != tc.ok || got != strconv.FormatInt(tc.want, 10) {
			t.Errorf("-webpostmaxsize %d: %v, stored %q, want ok=%t and %d", tc.n, err, got, tc.ok, tc.want)
		}
	}
}
