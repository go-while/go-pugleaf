package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// cmGroups creates the newsgroups (name -> active) and returns name -> id.
func cmGroups(t *testing.T, db *database.Database, groups map[string]bool) map[string]int64 {
	t.Helper()
	ids := map[string]int64{}
	for name, active := range groups {
		if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: active, Status: "y"}); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", name, err)
		}
		ng, err := db.MainDBGetNewsgroup(name)
		if err != nil {
			t.Fatalf("MainDBGetNewsgroup %s: %v", name, err)
		}
		ids[name] = ng.ID
	}
	return ids
}

// cmInsert stores one article (an empty body: an overview-only row) and closes the database.
func cmInsert(t *testing.T, db *database.Database, group string, num int64, mid, refs, body string) {
	t.Helper()
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", group, err)
	}
	if _, err := gdb.DB.Exec(`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", headers_json, body_text)
		VALUES (?, ?, 'cm', 'x@cm.invalid', '2024-01-01 10:00:00', '2024-01-01 10:00:00 +0000', ?, ?, ?)`, num, mid, refs, "Message-ID: "+mid+"\nNewsgroups: "+group, body); err != nil {
		t.Fatalf("insert %s into %s: %v", mid, group, err)
	}
	if err := db.ForceCloseGroupDB(gdb); err != nil {
		t.Fatalf("ForceCloseGroupDB %s: %v", group, err)
	}
}

// cmArticles returns message-id -> number and message-id -> "headers|body|root <thread root>".
func cmArticles(t *testing.T, db *database.Database, group string) (map[string]int64, map[string]string) {
	t.Helper()
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	defer gdb.Return()
	rows, err := gdb.DB.Query(`SELECT a.message_id, a.article_num, a.headers_json, a.body_text, COALESCE((SELECT r.message_id FROM threads th
		JOIN articles r ON r.article_num = th.root_article WHERE th.child_article = a.article_num AND th.root_article != a.article_num LIMIT 1), '') FROM articles a`)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	defer rows.Close()
	nums, arts := map[string]int64{}, map[string]string{}
	for rows.Next() {
		var mid, headers, body, root string
		var num int64
		if err := rows.Scan(&mid, &num, &headers, &body, &root); err != nil {
			t.Fatalf("scan: %v", err)
		}
		nums[mid], arts[mid] = num, headers+"|"+body+"|root "+root
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return nums, arts
}

// Two spellings merge into net.general (overlapping articles, an overview-only target row);
// digitalmars.D has no twin. The copy step runs twice before the merge (a partly done run),
// then the merge runs twice: numbers, rows and the history tokens stay the same.
func TestCaseMergeVariantsIntoLowercase(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	ids := cmGroups(t, db, map[string]bool{"net.general": true, "NET.general": true, "Net.General": true, "digitalmars.D": true})
	cmInsert(t, db, "net.general", 1, "<a@cm>", "", "a")
	cmInsert(t, db, "net.general", 2, "<b@cm>", "", "b of the target")
	cmInsert(t, db, "net.general", 3, "<e@cm>", "", "") // overview only
	cmInsert(t, db, "NET.general", 1, "<b@cm>", "", "b of the variant")
	cmInsert(t, db, "NET.general", 2, "<c@cm>", "<a@cm>", "c")
	cmInsert(t, db, "NET.general", 3, "<e@cm>", "", "e complete")
	cmInsert(t, db, "Net.General", 1, "<c@cm>", "<a@cm>", "c")
	cmInsert(t, db, "Net.General", 5, "<d@cm>", "", "d")
	cmInsert(t, db, "digitalmars.D", 1, "<dm@cm>", "", "dm")
	if _, err := db.GetMainDB().Exec(`INSERT INTO sections (name, display_name) VALUES ('cms', 'cms')`); err != nil {
		t.Fatalf("insert section: %v", err)
	}
	if _, err := db.GetMainDB().Exec(`INSERT INTO section_groups (section_id, newsgroup_name) SELECT id, 'NET.general' FROM sections WHERE name = 'cms'`); err != nil {
		t.Fatalf("insert section_groups: %v", err)
	}
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.HistoryDir = filepath.Join(dir, "history")
	cfg.AllowInit = true // a new v3 index, as with -history-init
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	tid, vid1, vid2 := ids["net.general"], ids["NET.general"], ids["Net.General"]
	for _, tok := range []struct {
		mid      string
		gid, num int64
	}{{"<a@cm>", tid, 1}, {"<b@cm>", tid, 2}, {"<e@cm>", tid, 3}, {"<b@cm>", vid1, 1}, {"<c@cm>", vid1, 2}, {"<e@cm>", vid1, 3}, {"<c@cm>", vid2, 1}, {"<d@cm>", vid2, 5}} {
		h.AddArticleAt(tok.mid, tok.gid, tok.num)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("history close: %v", err)
	}

	groups, err := db.MainDBGetAllNewsgroups()
	if err != nil {
		t.Fatalf("MainDBGetAllNewsgroups: %v", err)
	}
	spellings := findCaseVariants(groups, "$all")["net.general"]
	var partial map[string]int64
	for run := 1; run <= 2; run++ {
		if err := copyCaseVariants(db, dir, "net.general", spellings, nil, false); err != nil {
			t.Fatalf("copy run %d: %v", run, err)
		}
		nums, _ := cmArticles(t, db, "net.general")
		if run == 2 && !reflect.DeepEqual(nums, partial) {
			t.Fatalf("second copy changed the numbers: %v -> %v", partial, nums)
		}
		partial = nums
	}
	if partial["<e@cm>"] != 3 {
		t.Fatalf("<e@cm> numbered %d, want its target number 3 kept", partial["<e@cm>"])
	}

	want := map[string]string{
		"<a@cm>": "Message-ID: <a@cm>\nNewsgroups: net.general|a|root ",
		"<b@cm>": "Message-ID: <b@cm>\nNewsgroups: net.general|b of the target|root ",
		"<c@cm>": "Message-ID: <c@cm>\nNewsgroups: NET.general|c|root <a@cm>",
		"<d@cm>": "Message-ID: <d@cm>\nNewsgroups: Net.General|d|root ",
		"<e@cm>": "Message-ID: <e@cm>\nNewsgroups: NET.general|e complete|root ",
	}
	for run := 1; run <= 2; run++ {
		if code := runCaseMergeMode(db, dir, "$all", true, false); code != 0 {
			t.Fatalf("run %d: exit code %d", run, code)
		}
		nums, arts := cmArticles(t, db, "net.general")
		if !reflect.DeepEqual(arts, want) || !reflect.DeepEqual(nums, partial) {
			t.Fatalf("run %d: net.general\n%v %v\nwant\n%v %v", run, arts, nums, want, partial)
		}
		groups, err := db.MainDBGetAllNewsgroups()
		if err != nil {
			t.Fatalf("MainDBGetAllNewsgroups: %v", err)
		}
		names := map[string]int64{}
		for _, g := range groups {
			names[g.Name] = g.ID
			if g.Name == "net.general" && (g.MessageCount != 5 || int64(g.HighWater) < partial["<d@cm>"]) {
				t.Fatalf("run %d: net.general message_count %d high_water %d", run, g.MessageCount, g.HighWater)
			}
		}
		if want := map[string]int64{"net.general": tid, "digitalmars.D": ids["digitalmars.D"]}; !reflect.DeepEqual(names, want) {
			t.Fatalf("run %d: newsgroups %v, want %v", run, names, want)
		}
		var section string
		if err := db.GetMainDB().QueryRow(`SELECT newsgroup_name FROM section_groups`).Scan(&section); err != nil || section != "net.general" {
			t.Fatalf("run %d: section lists %q (%v), want net.general", run, section, err)
		}
		for _, v := range []string{"NET.general", "Net.General"} {
			if _, err := os.Stat(database.GroupDBFile(dir, v)); !os.IsNotExist(err) {
				t.Fatalf("run %d: database file of %s still there: %v", run, v, err)
			}
		}
	}

	h, err = history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	defer h.Close()
	for mid, num := range partial {
		locs, err := h.LookupLocations(mid)
		if want := []history.Location{{GroupID: tid, ArticleNum: num}}; err != nil || !reflect.DeepEqual(locs, want) {
			t.Fatalf("history of %s = %v (%v), want %v", mid, locs, err, want)
		}
	}
}

// Without a lowercase spelling the target is created, and active although the spelling that
// sorts first is not.
func TestCaseMergeCreatesActiveTarget(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	cmGroups(t, db, map[string]bool{"ALT.foo": false, "Alt.Foo": true})
	cmInsert(t, db, "ALT.foo", 1, "<f1@cm>", "", "f1")
	cmInsert(t, db, "Alt.Foo", 1, "<f2@cm>", "<f1@cm>", "f2")
	if code := runCaseMergeMode(db, dir, "$all", true, false); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	groups, err := db.MainDBGetAllNewsgroups()
	if err != nil {
		t.Fatalf("MainDBGetAllNewsgroups: %v", err)
	}
	if len(groups) != 1 || groups[0].Name != "alt.foo" || !groups[0].Active || groups[0].MessageCount != 2 {
		t.Fatalf("newsgroups after the merge: %+v, want only an active alt.foo with 2 articles", groups)
	}
	if _, arts := cmArticles(t, db, "alt.foo"); len(arts) != 2 || arts["<f2@cm>"] != "Message-ID: <f2@cm>\nNewsgroups: Alt.Foo|f2|root <f1@cm>" {
		t.Fatalf("alt.foo = %v", arts)
	}
}

// cmTree returns path -> contents of every file under dir/db.
func cmTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(filepath.Join(dir, "db"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		files[path] = string(b)
		return err
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	return files
}

// The dry run (no -force) changes no group database file and no newsgroups row, and creates
// no target.
func TestCaseMergeDryRunWritesNothing(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	cmGroups(t, db, map[string]bool{"net.general": true, "NET.general": false, "ALT.foo": false, "Alt.Foo": true})
	cmInsert(t, db, "net.general", 1, "<a@cm>", "", "a")
	cmInsert(t, db, "NET.general", 1, "<b@cm>", "<a@cm>", "b")
	cmInsert(t, db, "ALT.foo", 1, "<f1@cm>", "", "f1")
	cmInsert(t, db, "Alt.Foo", 1, "<f2@cm>", "", "f2")
	files, before := cmTree(t, dir), cmNewsgroups(t, db)
	if code := runCaseMergeMode(db, dir, "$all", false, false); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if after := cmTree(t, dir); !reflect.DeepEqual(after, files) {
		t.Fatalf("the dry run changed the group database files")
	}
	if after := cmNewsgroups(t, db); !reflect.DeepEqual(after, before) {
		t.Fatalf("the dry run changed the newsgroups rows:\n%v\nwant\n%v", after, before)
	}
}

// cmNewsgroups returns name -> "id active message_count" of every newsgroups row.
func cmNewsgroups(t *testing.T, db *database.Database) map[string]string {
	t.Helper()
	groups, err := db.MainDBGetAllNewsgroups()
	if err != nil {
		t.Fatalf("MainDBGetAllNewsgroups: %v", err)
	}
	rows := map[string]string{}
	for _, g := range groups {
		rows[g.Name] = fmt.Sprintf("%d %v %d", g.ID, g.Active, g.MessageCount)
	}
	return rows
}

// A run that stopped after it removed a variant's database files but before it deleted its
// newsgroups row is finished by the next run; the target keeps the copied articles.
func TestCaseMergeRerunAfterFilesRemoved(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	cmGroups(t, db, map[string]bool{"net.general": true, "NET.general": true})
	cmInsert(t, db, "net.general", 1, "<a@cm>", "", "a")
	cmInsert(t, db, "NET.general", 1, "<b@cm>", "<a@cm>", "b")
	groups, err := db.MainDBGetAllNewsgroups()
	if err != nil {
		t.Fatalf("MainDBGetAllNewsgroups: %v", err)
	}
	if err := copyCaseVariants(db, dir, "net.general", findCaseVariants(groups, "$all")["net.general"], nil, false); err != nil {
		t.Fatalf("copy: %v", err)
	}
	path := database.GroupDBFile(dir, "NET.general")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove %s: %v", path+suffix, err)
		}
	}
	if code := runCaseMergeMode(db, dir, "$all", true, false); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if rows := cmNewsgroups(t, db); len(rows) != 1 || rows["net.general"] == "" {
		t.Fatalf("newsgroups after the rerun: %v, want only net.general", rows)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("database file of NET.general is back: %v", err)
	}
	if nums, _ := cmArticles(t, db, "net.general"); len(nums) != 2 || nums["<b@cm>"] != 2 {
		t.Fatalf("net.general = %v, want <a@cm> 1 and <b@cm> 2", nums)
	}
}

// A history directory that cannot be checked (no search permission) refuses the merge before any
// change: skipping it would leave history entries pointing at the removed variants.
func TestCaseMergeRefusesUncheckableHistory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	cmGroups(t, db, map[string]bool{"net.general": true, "NET.general": false})
	cmInsert(t, db, "net.general", 1, "<a@cm>", "", "a")
	cmInsert(t, db, "NET.general", 1, "<b@cm>", "<a@cm>", "b")
	hd := filepath.Join(dir, "history")
	if err := os.MkdirAll(hd, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hd, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hd, 0755) })
	files, before := cmTree(t, dir), cmNewsgroups(t, db)
	if code := runCaseMergeMode(db, dir, "$all", true, false); code != 1 {
		t.Fatalf("exit code %d, want 1 (refused)", code)
	}
	if after := cmTree(t, dir); !reflect.DeepEqual(after, files) {
		t.Fatalf("the refused merge changed the group database files")
	}
	if after := cmNewsgroups(t, db); !reflect.DeepEqual(after, before) {
		t.Fatalf("the refused merge changed the newsgroups rows:\n%v\nwant\n%v", after, before)
	}
}

// A v2 history index without its first file (hashdb_0) is still found: the merge updates the
// locations in the other files instead of skipping the history.
func TestCaseMergeFindsV2HistoryWithoutShard0(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	ids := cmGroups(t, db, map[string]bool{"net.general": true, "NET.general": true})
	mid := ""
	for i := 0; mid == ""; i++ {
		if c := fmt.Sprintf("<v2-%d@cm>", i); history.ComputeMessageIDHash(c)[0] != '0' {
			mid = c
		}
	}
	cmInsert(t, db, "NET.general", 1, mid, "", "v")
	history.ENABLE_HISTORY = true
	cfg := history.DefaultConfig()
	cfg.HistoryDir = filepath.Join(dir, "history")
	cfg.Format = history.HistoryFormatV2
	h, err := history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	h.AddArticleAt(mid, ids["NET.general"], 1)
	if err := h.Close(); err != nil {
		t.Fatalf("history close: %v", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(filepath.Join(cfg.HistoryDir, history.V2FileName(0)+suffix)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if code := runCaseMergeMode(db, dir, "$all", true, false); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	nums, _ := cmArticles(t, db, "net.general")
	h, err = history.NewHistory(cfg, nil)
	if err != nil {
		t.Fatalf("NewHistory: %v", err)
	}
	defer h.Close()
	locs, err := h.LookupLocations(mid)
	if want := []history.Location{{GroupID: ids["net.general"], ArticleNum: nums[mid]}}; err != nil || !reflect.DeepEqual(locs, want) {
		t.Fatalf("history of %s = %v (%v), want %v", mid, locs, err, want)
	}
}
