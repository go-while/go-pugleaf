package main

import (
	"context"
	"flag"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history/historytest"
)

func TestV5TrimErrorsKeepExpiring(t *testing.T) {
	const child = "V5_EXPIRE_TEST_DATA"
	if data := os.Getenv(child); data != "" {
		flag.CommandLine = flag.NewFlagSet("expire-news", flag.ExitOnError)
		os.Args = []string{"expire-news", "-data", data, "-group", "$all", "-days", "1", "-force", "-trim-history"}
		main()
		return
	}
	db := adfOptExpireDB(t)
	var calls atomic.Int32
	_, cfg := historytest.Server(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/write") {
				calls.Add(1)
				w.WriteHeader(503)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	if err := db.SetHistoryRemote(cfg.Address, cfg.Password); err != nil {
		t.Fatal(err)
	}
	// Groups are visited in name order. A local error must allow the next
	// trim. The server error there must leave the last trim untouched.
	names := []string{"v5.a.local", "v5.b.server", "v5.c.skipped"}
	var groups []*database.GroupDB
	for i, name := range names {
		toolsTestCountersGroup(t, db, name, 1)
		g, err := db.GetGroupDB(name)
		if err != nil {
			t.Fatal(err)
		}
		defer g.Return()
		groups = append(groups, g)
		setup := createPendingHistory + `
			INSERT INTO expire_history_pending VALUES(1, 2, '<gone@v5>', 1);
			UPDATE articles SET date_sent = '2000-01-01 00:00:00';`
		if i != 1 {
			setup += `CREATE TRIGGER fail_trim BEFORE DELETE ON expire_history_pending
				BEGIN SELECT RAISE(ABORT, 'local trim fault'); END;`
		}
		if _, err := g.DB.Exec(setup); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV5TrimErrorsKeepExpiring$")
	cmd.Dir = db.GetDataDir()
	cmd.Env = append(os.Environ(), child+"="+cmd.Dir)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || calls.Load() != 1 ||
		strings.Count(string(out), "local trim fault") != 1 {
		t.Errorf("expected one local and one server error, got %v, calls=%d\n%s", err, calls.Load(), out)
	}
	for i, g := range groups {
		left := adfExpireCount(t, g, "SELECT count(*) FROM articles")
		pending := adfExpireCount(t, g, "SELECT count(*) FROM expire_history_pending")
		if left != 0 || pending != 2 {
			t.Errorf("%s: articles=%d pending=%d", names[i], left, pending)
		}
	}
}

func TestV5ExpiryRetriesNextRun(t *testing.T) {
	g := toolsTestGroupDB(t)
	if _, err := deleteArticles(g, []int64{1, 2}, 7, new(replySpan)); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	_, cfg := historytest.Server(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/write") && calls.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	due := time.Now().Add(historyRetentionAfterExpiry)
	h := historytest.Client(t, cfg)
	if err := trimDueHistory(g, h, due, nil); err == nil || calls.Load() != 1 {
		t.Fatal("expected one failed attempt", err, calls.Load())
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	next := historytest.Client(t, cfg)
	if err := trimDueHistory(g, next, due, nil); err != nil || calls.Load() != 2 || next.GetStats().TotalCommitted != 2 {
		t.Fatal(err, calls.Load(), next.GetStats())
	}
	if err := trimDueHistory(g, next, due, nil); err != nil || calls.Load() != 2 {
		t.Fatal(err, calls.Load())
	}
}
