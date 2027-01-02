package main

import (
	"context"
	"flag"
	"fmt"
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

// rr4Article stores one complete article row (bytes and lines are set: the reorder scans them).
func rr4Article(t *testing.T, db *database.Database, group string, num int64, dateSent string) {
	t.Helper()
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", group, err)
	}
	defer gdb.Return()
	if _, err := gdb.DB.Exec(`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, path, headers_json, body_text, downloaded)
		VALUES (?, ?, 'rr4', 'rr4@rr4.invalid', ?, ?, '', 10, 1, 'not-for-mail', 'Subject: rr4', 'body', 1)`,
		num, fmt.Sprintf("<rr4-%d@%s>", num, group), dateSent, dateSent); err != nil {
		t.Fatalf("insert article %d into %s: %v", num, group, err)
	}
}

// The modes that open every group leave a catalog group without a database file as it is, and
// still work on the group that has one.
func TestRRModesCreateNoGroupFiles(t *testing.T) {
	modes := map[string]func(db *database.Database, groups []*models.Newsgroup) error{
		"-parsedates": func(db *database.Database, groups []*models.Newsgroup) error {
			_, err := checkAndFixDates(db, groups, false, false)
			return err
		},
		"-scan-out-of-order-overview": func(db *database.Database, groups []*models.Newsgroup) error {
			return scanOutOfOrderOverview(db, groups, false)
		},
		"-rebuild-threads": func(db *database.Database, groups []*models.Newsgroup) error {
			if failed := rebuildThreadsOf(db, groups, 1, false); failed > 0 {
				return fmt.Errorf("%d newsgroups failed", failed)
			}
			return nil
		},
		"-reorder-by-datesent": func(db *database.Database, groups []*models.Newsgroup) error {
			return reorderArticlesByDateSent(db, groups, false, 1)
		},
	}
	for name, run := range modes {
		t.Run(name, func(t *testing.T) {
			db := adfOptOpenDB(t)
			cmGroups(t, db, map[string]bool{"rr4.unused": true, "rr4.off": false, "rr4.used": true})
			rr4Article(t, db, "rr4.used", 1, "2024-01-01 10:00:00")
			groups, err := db.MainDBGetAllNewsgroups()
			if err != nil {
				t.Fatalf("MainDBGetAllNewsgroups: %v", err)
			}
			if err := run(db, groups); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			for _, group := range []string{"rr4.unused", "rr4.off"} {
				if _, err := os.Stat(database.GroupDBFile(db.GetDataDir(), group)); !os.IsNotExist(err) {
					t.Errorf("%s created the database file of %s (stat: %v)", name, group, err)
				}
			}
		})
	}
}

// The out-of-order scan reads the stored dates of a group, and a group it cannot read fails
// the scan.
func TestRROutOfOrderScanReadsDates(t *testing.T) {
	db := adfOptOpenDB(t)
	cmGroups(t, db, map[string]bool{"rr4.order": true})
	rr4Article(t, db, "rr4.order", 1, "2024-01-02 10:00:00")
	rr4Article(t, db, "rr4.order", 2, "2024-01-01 10:00:00")
	ng, err := db.MainDBGetNewsgroup("rr4.order")
	if err != nil {
		t.Fatalf("MainDBGetNewsgroup: %v", err)
	}
	if err := scanOutOfOrderOverview(db, []*models.Newsgroup{ng}, false); err != nil {
		t.Fatalf("scan of a group with two dated articles: %v", err)
	}
	if err := scanOutOfOrderOverview(db, exitGroups(t, db)[1:], false); err == nil {
		t.Fatal("the scan returned no error for a group whose articles it cannot read")
	}
}

// The reordered copy goes on with the group's article numbers, and a group with the author_key
// column or with pending history trims gets no copy.
func TestRRReorderCopyKeepsSequence(t *testing.T) {
	db := adfOptOpenDB(t)
	ids := cmGroups(t, db, map[string]bool{"rr4.seq": true, "rr4.key": true, "rr4.trim": true})
	setup := map[string]func(gdb *database.GroupDB) error{
		"rr4.seq": func(gdb *database.GroupDB) error {
			_, err := gdb.DB.Exec(`UPDATE article_num_seq SET last_num = 50 WHERE id = 1; UPDATE articles SET body_text = NULL WHERE article_num = 41`)
			return err
		},
		"rr4.key": func(gdb *database.GroupDB) error {
			return database.AddAuthorKey(context.Background(), gdb.DB)
		},
		"rr4.trim": func(gdb *database.GroupDB) error {
			_, err := gdb.DB.Exec(`CREATE TABLE expire_history_pending (group_id INTEGER NOT NULL, article_num INTEGER NOT NULL,
				message_id TEXT NOT NULL, trim_at INTEGER NOT NULL, PRIMARY KEY (message_id, group_id));
				INSERT INTO expire_history_pending VALUES (?, 39, '<rr4-gone@rs>', 1)`, ids["rr4.trim"])
			return err
		},
	}
	for group, prepare := range setup {
		rr4Article(t, db, group, 40, "2024-01-02 10:00:00")
		rr4Article(t, db, group, 41, "2024-01-01 10:00:00")
		gdb, err := db.GetGroupDB(group)
		if err != nil {
			t.Fatalf("GetGroupDB %s: %v", group, err)
		}
		err = prepare(gdb)
		gdb.Return()
		if err != nil {
			t.Fatalf("prepare %s: %v", group, err)
		}
	}

	for _, group := range []string{"rr4.key", "rr4.trim"} {
		if n, err := reorderSingleNewsgroup(db, group, false); err == nil {
			t.Errorf("%s: %d articles reordered, want a refusal", group, n)
		}
	}
	if _, err := os.Stat(filepath.Join(db.GetDataDir(), "db.new")); !os.IsNotExist(err) {
		t.Errorf("a refused reorder wrote db.new (stat: %v)", err)
	}

	if n, err := reorderSingleNewsgroup(db, "rr4.seq", false); err != nil || n != 2 {
		t.Fatalf("rr4.seq: %d articles reordered, %v; want 2", n, err)
	}
	dest, destPath, err := db.GetGroupDBWithSuffix("rr4.seq", "new")
	if err != nil {
		t.Fatalf("open the copy: %v", err)
	}
	defer func() {
		if err := database.CloseGroupDBDirectly(dest); err != nil {
			t.Errorf("close %s: %v", destPath, err)
		}
	}()
	var last int64
	if err := dest.QueryRow(`SELECT last_num FROM article_num_seq WHERE id = 1`).Scan(&last); err != nil || last != 50 {
		t.Fatalf("article_num_seq of the copy = %d (%v), want 50 as in the group", last, err)
	}
	var noBody string
	if err := dest.QueryRow(`SELECT group_concat(message_id) FROM articles WHERE body_text IS NULL`).Scan(&noBody); err != nil || noBody != "<rr4-41@rr4.seq>" {
		t.Errorf("articles without a body in the copy: %q (%v), want <rr4-41@rr4.seq> as in the group", noBody, err)
	}
}

// -parsedates -rewritedates leaves a stored date alone when the Date header names a year the
// import does not take: it stored another date on purpose. A plain mismatch is still fixed.
func TestRRDateRewriteKeepsReplacedDates(t *testing.T) {
	db := adfOptOpenDB(t)
	const group = "date.era.group"
	gdb := flOpsGroupDB(t, db, group)
	flOpsInsertArticle(t, gdb, 1, "2024-01-01 12:00:00", "Thu, 01 Jan 2099 12:00:00 +0000")
	flOpsInsertArticle(t, gdb, 2, "2024-01-01 12:00:00", "Wed, 31 Dec 1969 23:59:59 +0000")
	flOpsInsertArticle(t, gdb, 3, "2024-01-01 12:00:00", "Tue, 02 Jan 2024 12:00:00 +0000")
	ng, err := db.MainDBGetNewsgroup(group)
	if err != nil {
		t.Fatalf("MainDBGetNewsgroup: %v", err)
	}
	totals, err := checkAndFixDates(db, []*models.Newsgroup{ng}, true, false)
	if err != nil || totals.Mismatches != 1 || totals.Fixed != 1 {
		t.Errorf("mismatches=%d fixed=%d (%v), want 1 and 1", totals.Mismatches, totals.Fixed, err)
	}
	for num, want := range map[int64]string{1: "2024-01-01", 2: "2024-01-01", 3: "2024-01-02"} {
		var stored string
		if err := gdb.DB.QueryRow(`SELECT date(date_sent) FROM articles WHERE article_num = ?`, num).Scan(&stored); err != nil || stored != want {
			t.Errorf("article %d: stored date %q (%v), want %s", num, stored, err, want)
		}
	}
}

// Two modes in one call are refused before anything is opened; -rewritedates is no mode of
// its own. main ends with os.Exit, so each call is a child of the test binary.
func TestRRSeveralModesAreRefused(t *testing.T) {
	const childArgs = "RR4_RECOVER_DB_TEST_ARGS"
	if args := os.Getenv(childArgs); args != "" {
		appVersion = "0.0.0-test" // main does not open a database without a version
		flag.CommandLine = flag.NewFlagSet("recover-db", flag.ExitOnError)
		os.Args = append([]string{"recover-db"}, strings.Fields(args)...)
		main()
		return
	}
	if runtime.GOOS != "windows" && os.Geteuid() < 1000 {
		t.Skip("OpenDatabase refuses to run with euid < 1000")
	}
	wait, err := time.ParseDuration(os.Getenv("PUGLEAF_TEST_DEADLINE"))
	if err != nil || wait <= 0 {
		wait = 60 * time.Second
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	run := func(modes string) int {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), wait) // only stops a hung child
		defer cancel()
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestRRSeveralModesAreRefused$")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), childArgs+"=-data "+dir+" -force "+modes)
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil {
			t.Fatalf("recover-db %s did not start: %v", modes, err)
		}
		t.Logf("recover-db %s: exit %d\n%s", modes, cmd.ProcessState.ExitCode(), out)
		return cmd.ProcessState.ExitCode()
	}
	for _, modes := range []string{"-repair -rebuild-threads", "-parsedates -reorder-by-datesent", "-thread-pending -scan-out-of-order-overview"} {
		if code := run(modes); code != 2 {
			t.Errorf("recover-db %s: exit code %d, want 2", modes, code)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the refused calls left %d entries in the data directory (%v)", len(entries), err)
	}
	if code := run("-parsedates -rewritedates"); code != 0 {
		t.Errorf("recover-db -parsedates -rewritedates: exit code %d, want 0", code)
	}
}

func TestReorderPreservesSparseRows(t *testing.T) {
	db := adfOptOpenDB(t)
	const group = "copy.sparse"
	cmGroups(t, db, map[string]bool{group: true})
	rr4Article(t, db, group, 1, "2024-01-01 10:00:00")
	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	_, err = g.DB.Exec(`INSERT INTO articles (message_id, imported_at) VALUES ('<undated@test>', NULL)`)
	g.Return()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(database.GroupDBFile(db.GetDataDir(), group), 0640); err != nil {
		t.Fatal(err)
	}
	if n, err := reorderSingleNewsgroup(db, group, false); err != nil || n != 2 {
		t.Fatalf("reorder = %d, %v, want both rows", n, err)
	}
	dest, path, err := db.GetGroupDBWithSuffix(group, "new")
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Close()
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err != nil {
			t.Fatal(err)
		} else if info.Mode().Perm() != 0640 {
			t.Errorf("reordered mode = %o, want 640", info.Mode().Perm())
		}
	}
	var n int
	if err := dest.QueryRow(`SELECT count(*) FROM articles WHERE
		(article_num=1 AND downloaded=1 AND body_text='body') OR
		(article_num=2 AND downloaded=0 AND body_text IS NULL AND imported_at IS NULL AND date_sent IS NULL)`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("matching articles = %d, %v, want 2", n, err)
	}
}

func TestReorderRefusesOldOutput(t *testing.T) {
	db := adfOptOpenDB(t)
	const group = "copy.twice"
	cmGroups(t, db, map[string]bool{group: true})
	rr4Article(t, db, group, 1, "2024-01-01 10:00:00")
	dest, _, err := db.GetGroupDBWithSuffix(group, "new")
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Close()
	if _, err := dest.Exec(`INSERT INTO articles (message_id) VALUES ('<previous@test>')`); err != nil {
		t.Fatal(err)
	}
	if _, err := reorderSingleNewsgroup(db, group, false); err == nil {
		t.Error("reused a previous run's output")
	}
	var id string
	if err := dest.QueryRow("SELECT group_concat(message_id) FROM articles").Scan(&id); err != nil || id != "<previous@test>" {
		t.Errorf("previous copy changed: %q, %v", id, err)
	}
	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	_, err = g.DB.Exec("DELETE FROM articles")
	g.Return()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reorderSingleNewsgroup(db, group, false); err == nil {
		t.Error("reported success with an empty source and a stale copy")
	}
}
