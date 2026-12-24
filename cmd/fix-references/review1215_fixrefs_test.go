package main

// Tests of plan review-1215-fixes, slice fixrefs (issues.md #3, #14). main ends with os.Exit,
// so each run is a child of the test binary. The data root lives below t.TempDir().

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

func TestMain(m *testing.M) {
	if os.Getenv("FIXREFS_TEST_MAIN") == "1" {
		main()
	}
	os.Exit(m.Run())
}

// fixRefsSetup makes a data root with the groups (name -> recorded count) and runs the SQL
// statements in their group databases, which only the groups in stmts get.
func fixRefsSetup(t *testing.T, counts map[string]int64, stmts map[string][]string) string {
	if runtime.GOOS != "windows" && os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
	dir := t.TempDir()
	database.NO_CACHE_BOOT = true
	cfg := database.DefaultDBConfig()
	cfg.DataDir, cfg.BackupDir = dir, filepath.Join(dir, "backups")
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	for name, count := range counts {
		if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: true, MessageCount: count}); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", name, err)
		}
	}
	for name, list := range stmts {
		groupDB, err := db.GetGroupDB(name)
		if err != nil {
			t.Fatalf("GetGroupDB %s: %v", name, err)
		}
		for _, s := range list {
			if _, err := groupDB.DB.Exec(s); err != nil {
				t.Fatalf("%s: %s: %v", name, s, err)
			}
		}
		groupDB.Return()
	}
	close(db.StopChan)
	db.WG.Wait()
	if err := db.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	return dir
}

// fixRefsArticle inserts article 1 with the stored references and a raw References header.
func fixRefsArticle(refs, header string) string {
	return `INSERT INTO articles (article_num, message_id, "references", headers_json) VALUES (1, '<1@test>', ` +
		refs + `, 'Subject: s'||char(10)||'References: ` + header + `')`
}

// fixRefsRun runs the tool with -group $all on dir; PUGLEAF_TEST_DEADLINE only stops a hung child.
func fixRefsRun(dir string, args ...string) (string, int) {
	wait, err := time.ParseDuration(os.Getenv("PUGLEAF_TEST_DEADLINE"))
	if err != nil || wait <= 0 {
		wait = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-data", dir, "-group", "$all"}, args...)...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), "FIXREFS_TEST_MAIN=1")
	out, _ := cmd.CombinedOutput() // a child that did not start or was killed has exit code -1
	return string(out), cmd.ProcessState.ExitCode()
}

// issues.md #3: groups without a file stay fileless (a recorded count is reported); a file
// with a stale zero count is still scanned.
func TestFixRefsMissingGroupFiles(t *testing.T) {
	dir := fixRefsSetup(t, map[string]int64{"fixrefs.unused": 0, "fixrefs.lost": 7, "fixrefs.stale": 0},
		map[string][]string{"fixrefs.stale": {fixRefsArticle("''", "<r@test>")}})
	out, code := fixRefsRun(dir)
	if code != 0 {
		t.Errorf("exit %d, want 0", code)
	}
	for _, g := range []string{"fixrefs.unused", "fixrefs.lost"} {
		if _, err := os.Stat(database.GroupDBFile(dir, g)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: group database file exists or stat failed (%v)", g, err)
		}
	}
	if !strings.Contains(out, "fixrefs.lost: no group database file, but 7 articles recorded") ||
		!strings.Contains(out, "Total references fixed: 1\n") { // the stale group was scanned
		t.Errorf("missing report or stale group not scanned\n%s", out)
	}
}

// issues.md #14: a NULL references field with a raw References header is fixed; a failed
// update makes the exit nonzero and its fix is not counted.
func TestFixRefsNullAndFailedUpdate(t *testing.T) {
	dir := fixRefsSetup(t, map[string]int64{"fixrefs.null": 1, "fixrefs.fail": 1}, map[string][]string{
		"fixrefs.null": {fixRefsArticle("NULL", "<a@test>")},
		"fixrefs.fail": {fixRefsArticle("'old'", "<b@test>"),
			`CREATE TRIGGER fixrefs_fail BEFORE UPDATE ON articles BEGIN SELECT RAISE(ABORT, 'forced'); END`},
	})
	out, code := fixRefsRun(dir, "-dry-run=false")
	if code != 1 || !strings.Contains(out, "Total references fixed: 1\n") {
		t.Errorf("exit %d, want 1 and exactly the committed fix counted\n%s", code, out)
	}
	// a dry rerun scans both articles and finds only the failed group's one still to fix
	if out, _ := fixRefsRun(dir); !strings.Contains(out, "processed: 2\nTotal references fixed: 1\n") {
		t.Errorf("NULL references not fixed\n%s", out)
	}
}
