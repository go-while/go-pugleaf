package main

// Tests of the review-1215-fixes slice activefile (issues.md #15, #16, #17). They use the
// shared scratch database adfWebCmdDB of adf_web_test.go with their own rv1215.* groups.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // the child processes of the #17 test load their TZ from it

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/preloader"
)

// TestRv1215ActiveAliasRoundTrip (#15): an alias status "=group" survives the import
// into the newsgroups table and -write-active-file; the exported line is the line imported.
func TestRv1215ActiveAliasRoundTrip(t *testing.T) {
	adfOptWebSkipDB(t)
	const line = "rv1215.alias.old 0 1 =rv1215.alias.new"
	in := adfWebCmdWriteFile(t, line+"\nrv1215.alias.new 0 1 y\n")
	if err := preloader.LoadNewsgroupsFromActive(context.Background(), adfWebCmdDB, in); err != nil {
		t.Fatalf("LoadNewsgroupsFromActive: %v", err)
	}
	ng, err := adfWebCmdDB.MainDBGetNewsgroup("rv1215.alias.old")
	if err != nil {
		t.Fatalf("MainDBGetNewsgroup: %v", err)
	}
	if ng.Status != "=rv1215.alias.new" {
		t.Fatalf("imported status = %q, want =rv1215.alias.new", ng.Status)
	}
	out := filepath.Join(t.TempDir(), "active.out")
	if err := writeActiveFileFromDB(adfWebCmdDB, out, true); err != nil {
		t.Fatalf("writeActiveFileFromDB: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), line+"\n") {
		t.Fatalf("exported active file lacks %q:\n%s", line, data)
	}
}

// TestRv1215ImportActiveUnreadable (#16): an -import-active file that cannot be read fails
// the run before the descriptions file creates any group.
func TestRv1215ImportActiveUnreadable(t *testing.T) {
	adfOptWebSkipDB(t)
	adfOptWebResetFlags(t)
	const group = "rv1215.desc.only"
	importActiveFile = filepath.Join(t.TempDir(), "missing-active")
	importDescFile = filepath.Join(t.TempDir(), "newsgroups")
	if err := os.WriteFile(importDescFile, []byte(group+"\tcreated from descriptions\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	importCreateMissing = true
	if code := runMaintenance(adfWebCmdDB); code == 0 {
		t.Fatalf("runMaintenance(-import-active <missing>) = 0, want nonzero")
	}
	if _, err := adfWebCmdDB.MainDBGetNewsgroup(group); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("group %s after a failed import: err=%v, want no such group", group, err)
	}
}

// TestRv1215HideFuturePostsUTC (#17): -update-newsgroups-hide-future hides a post dated
// 52 h ahead and keeps one dated 44 h ahead, at UTC-8 and UTC+8. time.Local can not be
// changed race-free next to the database goroutines, so the test runs itself again in a
// child process per zone with TZ set.
func TestRv1215HideFuturePostsUTC(t *testing.T) {
	adfOptWebSkipDB(t)
	if os.Getenv("PUGLEAF_RV1215_TZ_CHILD") == "" {
		for _, tz := range []string{"Etc/GMT+8", "Etc/GMT-8"} { // UTC-8, UTC+8
			ctx, cancel := context.WithTimeout(context.Background(), testWait)
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRv1215HideFuturePostsUTC$")
			cmd.Env = append(os.Environ(), "TZ="+tz, "PUGLEAF_RV1215_TZ_CHILD=1")
			out, err := cmd.CombinedOutput()
			cancel()
			if err != nil || !strings.Contains(string(out), "PASS") {
				t.Errorf("TZ=%s: %v\n%s", tz, err, out)
			}
		}
		return
	}
	if _, off := time.Now().Zone(); off != 8*3600 && off != -8*3600 {
		t.Fatalf("TZ=%s not applied: offset %d", os.Getenv("TZ"), off)
	}
	const group = "rv1215.future"
	adfOptWebGroup(t, group, true)
	if _, err := database.RetryableExec(adfWebCmdDB.GetMainDB(), "UPDATE newsgroups SET message_count = 2 WHERE name = ?", group); err != nil {
		t.Fatal(err)
	}
	g, err := adfWebCmdDB.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	arts := []struct {
		num        int
		hoursAhead time.Duration
		hide       int
	}{{1, 44, 0}, {2, 52, 1}}
	now := time.Now().UTC()
	for _, a := range arts {
		date := now.Add(a.hoursAhead * time.Hour).Format("2006-01-02 15:04:05") // UTC, as db_batch.go stores it
		if _, err := database.RetryableExec(g.DB, "INSERT INTO articles (article_num, message_id, date_sent) VALUES (?, ?, ?)",
			a.num, fmt.Sprintf("<rv1215-%d@test>", a.num), date); err != nil {
			t.Fatal(err)
		}
	}
	if err := adfWebCmdDB.ForceCloseGroupDB(g); err != nil {
		t.Fatal(err)
	}
	if err := hideFuturePosts(adfWebCmdDB); err != nil {
		t.Fatalf("hideFuturePosts: %v", err)
	}
	if g, err = adfWebCmdDB.GetGroupDB(group); err != nil {
		t.Fatal(err)
	}
	defer g.Return()
	for _, a := range arts {
		var hide int
		if err := database.RetryableQueryRowScan(g.DB, "SELECT hide FROM articles WHERE article_num = ?", []interface{}{a.num}, &hide); err != nil {
			t.Fatal(err)
		}
		if hide != a.hide {
			t.Errorf("article %d hours ahead: hide=%d, want %d", a.hoursAhead, hide, a.hide)
		}
	}
}
