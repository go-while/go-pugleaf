// Package historytest runs a tiny private numbered history index in integration tests.
package historytest

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/history"
)

func Server(t *testing.T, wrap func(http.Handler) http.Handler) (string, history.RemoteConfig) {
	t.Helper()
	dir := t.TempDir()
	v := history.V3Version{Format: history.V4FormatVersion, Files: history.V3NumFiles, Created: time.Now(), BucketSize: history.V4MinBucketSize}
	rand.Read(v.Salt[:])
	for f := range history.V3NumFiles {
		b, err := history.NewV4Builder(filepath.Join(dir, history.V4FileName(f)+".new"), f, v.BucketSize, 3, v.Salt)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.Finish(); err != nil {
			t.Fatal(err)
		}
	}
	if err := history.V4Publish(dir, v); err != nil {
		t.Fatal(err)
	}
	cfg := history.RemoteConfig{Password: "history-test", RejectDays: 30}
	s, err := history.OpenHistoryServer(dir, cfg.Password, "test")
	if err != nil {
		t.Fatal(err)
	}
	var handler http.Handler = s
	if wrap != nil {
		handler = wrap(s)
	}
	ts := httptest.NewServer(handler)
	t.Cleanup(func() {
		ts.Close()
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	cfg.Address = ts.URL
	return dir, cfg
}

func Client(t *testing.T, remote history.RemoteConfig) *history.History {
	t.Helper()
	prev := history.ENABLE_HISTORY
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.Remote = remote
	cfg.BatchTimeout = 20
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close(); history.ENABLE_HISTORY = prev })
	return h
}
