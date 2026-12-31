package database

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/go-cleanfeed-ng"
	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/models"
)

func TestCleanfeedRefreshPolicy(t *testing.T) {
	main, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	main.SetMaxOpenConns(1)
	if _, err := main.Exec("CREATE TABLE config (key TEXT PRIMARY KEY, value TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	db := &Database{mainDB: main, dbconfig: &DBConfig{DataDir: t.TempDir()}}
	dir := filepath.Join(db.GetDataDir(), "cfg", "cleanfeed")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad_subject"), []byte("# disk list\n^disk rule$\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run := &cleanfeedRuntime{key: config.CleanfeedNNTP}
	db.cleanfeed.Store(run)
	db.refreshCleanfeed(run)
	if db.CleanfeedEnabled(run.key) {
		t.Fatal("initial Cleanfeed is enabled")
	}
	if err := db.SetConfigBool(run.key, true); err != nil {
		t.Fatal(err)
	}
	db.refreshCleanfeed(run)
	check := func(subject string, reject bool) {
		t.Helper()
		a := &models.Article{Subject: subject}
		err := db.CheckCleanfeed(run.key, a, nil)
		if errors.Is(err, common.ErrCleanfeed) != reject {
			t.Fatalf("subject %q: got %v, reject=%t", subject, err, reject)
		}
	}
	check("disk rule", true)
	read := func() CleanfeedSettings {
		t.Helper()
		s, err := db.CleanfeedSettings()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	save := func(s CleanfeedSettings) {
		t.Helper()
		if err := db.SaveCleanfeedSettings(s); err != nil {
			t.Fatal(err)
		}
		db.refreshCleanfeed(run)
	}
	settings := read()
	if !settings.Enabled[run.key] || settings.Lists["bad_subject"] != "# disk list\n^disk rule$\n" {
		t.Fatalf("legacy configuration was not imported: %+v", settings)
	}
	settings.Lists["bad_subject"] = "^web rule$"
	save(settings)
	check("disk rule", false)
	check("web rule", true)
	settings = read()
	settings.Lists["bad_agents"] = "^spamposter/"
	save(settings)
	for _, name := range []string{"User-Agent", "X-Newsreader", "X-Newsposter", "X-Mailer"} {
		a := &models.Article{HeadersJSON: "Newsgroups: comp.test\n" + name + ": SpamPoster/1.0"}
		if err := db.CheckCleanfeed(run.key, a, nil); err == nil || !strings.Contains(err.Error(), string(cleanfeed.BadAgent)) {
			t.Fatalf("%s: got %v, want %s", name, err, cleanfeed.BadAgent)
		}
	}
	current := run.current.Load().filter
	settings = read()
	settings.Enabled[config.CleanfeedImporter] = true
	save(settings)
	if run.current.Load().filter != current {
		t.Fatal("an unrelated intake switch reset the running filter")
	}
	bulk := &cleanfeedRuntime{key: config.CleanfeedImporter}
	db.cleanfeed.Store(bulk)
	db.refreshCleanfeed(bulk)
	a := &models.Article{HeadersJSON: "Newsgroups: alt.binaries.example;comp.test\nContent-Type: application/octet-stream"}
	if err := db.CheckCleanfeed(bulk.key, a, nil); !errors.Is(err, common.ErrCleanfeed) {
		t.Fatalf("legacy crosspost into a text group bypassed binary policy: %v", err)
	}
	a.HeadersJSON += "\nControl: cancel <gone@example.test>" // fetcher -accept-control
	if err := db.CheckCleanfeed(bulk.key, a, nil); err != nil {
		t.Fatalf("control message judged as an ordinary article: %v", err)
	}
	if _, err := main.Exec("CREATE TABLE newsgroups (name TEXT PRIMARY KEY, status TEXT, active BOOLEAN)"); err != nil {
		t.Fatal(err)
	}
	if _, err := main.Exec("INSERT INTO newsgroups (name, status, active) VALUES ('comp.test', 'm', 1)"); err != nil {
		t.Fatal(err)
	}
	settings = read()
	settings.Policy.Legacy = &cleanfeed.LegacyPolicy{SkipModeratedPHN: true}
	settings.Policy.Thresholds.RepeatPoster = 1
	settings.Policy.RejectRepeats = true
	if err := db.SaveCleanfeedSettings(settings); err != nil {
		t.Fatal(err)
	}
	db.refreshCleanfeed(bulk)
	policy := bulk.current.Load().filter
	repeated := func(id string, wantRefusal bool) {
		t.Helper()
		article := &models.Article{MessageID: id,
			HeadersJSON: "Newsgroups: comp.test\nInjection-Info: relay.example; posting-account=fixture"}
		err := db.CheckCleanfeed(bulk.key, article, nil)
		if got := err != nil && strings.Contains(err.Error(), string(cleanfeed.RepeatPHN)); got != wantRefusal {
			t.Fatalf("want PHN refusal=%t, got %v", wantRefusal, err)
		}
	}
	repeated("<one@example.test>", false)
	repeated("<two@example.test>", false)
	if _, err := main.Exec("UPDATE newsgroups SET status = 'y'"); err != nil {
		t.Fatal(err)
	}
	db.refreshCleanfeed(bulk)
	if bulk.current.Load().filter != policy {
		t.Fatal("refreshing group moderation reset the filter")
	}
	repeated("<three@example.test>", false)
	repeated("<four@example.test>", true)

	db.cleanfeed.Store(run)
	settings = read()
	settings.Enabled[run.key] = false
	save(settings)
	check("web rule", false)
}
