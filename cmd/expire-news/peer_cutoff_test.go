package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/processor"
)

func TestPeerArticleAgeDate(t *testing.T) {
	date := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	earlier := date.Add(-time.Hour)
	future := date.Add(7 * 24 * time.Hour)
	for _, tt := range []struct {
		name, injection string
		want            time.Time
	}{
		{"valid", earlier.Format(time.RFC1123Z), earlier},
		{"invalid", "invalid date", date},
		{"empty", "", date},
		{"future", future.Format(time.RFC1123Z), future},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := processor.PeerArticleAgeDate(date, tt.injection)
			if !got.Equal(tt.want) {
				t.Fatalf("effective date = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestPeerCutoffDefaultNote(t *testing.T) {
	db := adfOptExpireDB(t)
	for _, tt := range []struct {
		value, note string
	}{
		{"", " (default, PeerArticleMaxAgeHours unset)"},
		{"invalid", " (default, PeerArticleMaxAgeHours invalid)"},
		{fmt.Sprint(config.PeerDateHoursLimit + 1), " (default, PeerArticleMaxAgeHours invalid)"},
		{" 240 ", ""},
		{"168", ""},
		{"0", ""},
	} {
		if err := db.SetConfigValue(config.CFG_KEY_PEERDATEMAXAGE, tt.value); err != nil {
			t.Fatal(err)
		}
		if got := peerCutoffDefaultNote(db, db.PeerDateMaxAge()); got != tt.note {
			t.Errorf("value %q: note = %q, want %q", tt.value, got, tt.note)
		}
	}
}

func TestPeerCutoffUsesInjectionDateWithoutDateSent(t *testing.T) {
	db := adfOptExpireDB(t)
	const group = "tools.test.peer.cutoff.missing.date"
	toolsTestCountersGroup(t, db, group, 5)
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	defer groupDB.Return()

	cutoff := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	oldHeader := "Injection-Date: " + cutoff.Add(-time.Hour).Format(time.RFC1123Z)
	recentHeader := "Injection-Date: " + cutoff.Add(time.Hour).Format(time.RFC1123Z)
	if _, err := groupDB.DB.Exec(`UPDATE articles SET
		date_sent = CASE WHEN article_num IN (2, 4) THEN 'invalid date' END,
		headers_json = CASE
			WHEN article_num IN (1, 2) THEN ?
			WHEN article_num = 3 THEN 'Injection-Date: invalid'
			WHEN article_num = 5 THEN ?
		END`, oldHeader, recentHeader); err != nil {
		t.Fatal(err)
	}

	if deleted, _, err := expireArticlesInGroup(db, group, cutoff, 2, true, false, 0); err != nil || deleted != 0 {
		t.Fatalf("legacy dry run: deleted=%d err=%v, want 0", deleted, err)
	}
	if deleted, _, err := expireArticlesInGroup(db, group, cutoff, 2, false, true, 0); err != nil || deleted != 2 {
		t.Fatalf("peer cutoff: deleted=%d err=%v, want 2", deleted, err)
	}
	got, err := db.NNTPArticleNumbers(groupDB, 1, 5, 5)
	if err != nil || len(got) != 3 || got[0] != 3 || got[1] != 4 || got[2] != 5 {
		t.Fatalf("survivors=%v err=%v, want [3 4 5]", got, err)
	}
}

func TestPeerCutoffDisabledStillTrims(t *testing.T) {
	const childData = "PUGLEAF_EXPIRE_NEWS_TEST_DATA"
	const group = "tools.test.peer.cutoff.disabled"
	if data := os.Getenv(childData); data != "" {
		// Isolate the CLI's flag definitions, shutdownOnce, and global DB state
		// in a fresh process. Call the real command entry point with scratch data.
		savedFlags, savedArgs := flag.CommandLine, os.Args
		defer func() { flag.CommandLine, os.Args = savedFlags, savedArgs }()
		flag.CommandLine = flag.NewFlagSet("expire-news", flag.ExitOnError)
		os.Args = []string{"expire-news", "-data", data, "-group", group, "-peer-cutoff", "-force", "-trim-history"}
		main()
		return
	}

	db := adfOptExpireDB(t)
	toolsTestCountersGroup(t, db, group, 2)
	if err := db.SetConfigValue(config.CFG_KEY_PEERDATEMAXAGE, "0"); err != nil {
		t.Fatal(err)
	}
	ng, err := db.MainDBGetNewsgroup(group)
	if err != nil {
		t.Fatal(err)
	}
	groupDB, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	defer groupDB.Return()
	if _, err := groupDB.DB.Exec("UPDATE articles SET date_sent = '2000-01-01 00:00:00'"); err != nil {
		t.Fatal(err)
	}
	if _, err := expireBatch(db, groupDB, group, []int64{1}, ng.ID, new(replySpan)); err != nil {
		t.Fatal(err)
	}
	if _, err := groupDB.DB.Exec("UPDATE expire_history_pending SET trim_at = 1"); err != nil {
		t.Fatal(err)
	}

	oldHistory := history.ENABLE_HISTORY
	history.ENABLE_HISTORY = true
	defer func() { history.ENABLE_HISTORY = oldHistory }()
	cfg := history.DefaultConfig()
	cfg.HistoryDir = filepath.Join(db.GetDataDir(), "history")
	cfg.BatchTimeout = 50
	cfg.AllowInit = true // a new v3 index, as with -history-init (RequireV3ForFreshInit)
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	dueID, retainedID := "<1@"+group+">", "<2@"+group+">"
	h.AddArticleAt(dueID, ng.ID, 1)
	h.AddArticleAt(retainedID, ng.ID, 2)
	toolsTestWaitPending(t, h)

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestPeerCutoffDisabledStillTrims$")
	cmd.Dir = db.GetDataDir()
	cmd.Env = append(os.Environ(), childData+"="+db.GetDataDir())
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "age expiry disabled by PeerArticleMaxAgeHours=0") {
		t.Fatalf("expire-news with a zero cutoff: %v\n%s", err, output)
	}

	got, err := db.NNTPArticleNumbers(groupDB, 1, 2, 2)
	if err != nil || len(got) != 1 || got[0] != 2 {
		t.Fatalf("age survivors = %v, err=%v, want [2]", got, err)
	}
	if exists, err := h.Exists(dueID); err != nil || exists {
		t.Fatalf("due history exists=%v, err=%v, want false", exists, err)
	}
	if exists, err := h.Exists(retainedID); err != nil || !exists {
		t.Fatalf("surviving history exists=%v, err=%v, want true", exists, err)
	}
}
