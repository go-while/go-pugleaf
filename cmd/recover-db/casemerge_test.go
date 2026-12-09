package main

import (
	"os"
	"reflect"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// Two spellings merge into net.general (overlapping articles); digitalmars.D has no twin; a
// second run changes nothing. All data lives below t.TempDir() (adfOptOpenDB).
func TestCaseMergeVariantsIntoLowercase(t *testing.T) {
	db := adfOptOpenDB(t)
	dir := db.GetDataDir()
	ids := map[string]int64{}
	for _, name := range []string{"net.general", "NET.general", "Net.General", "digitalmars.D"} {
		if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: true}); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", name, err)
		}
		ng, err := db.MainDBGetNewsgroup(name)
		if err != nil {
			t.Fatalf("MainDBGetNewsgroup %s: %v", name, err)
		}
		ids[name] = ng.ID
	}
	insert := func(group string, num int64, mid, refs, body string) {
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
	insert("net.general", 1, "<a@cm>", "", "a")
	insert("net.general", 2, "<b@cm>", "", "b of the target")
	insert("NET.general", 1, "<b@cm>", "", "b of the variant")
	insert("NET.general", 2, "<c@cm>", "<a@cm>", "c")
	insert("Net.General", 1, "<c@cm>", "<a@cm>", "c")
	insert("Net.General", 5, "<d@cm>", "", "d")
	insert("digitalmars.D", 1, "<dm@cm>", "", "dm")
	if _, err := db.GetMainDB().Exec(`INSERT INTO sections (name, display_name) VALUES ('cms', 'cms')`); err != nil {
		t.Fatalf("insert section: %v", err)
	}
	if _, err := db.GetMainDB().Exec(`INSERT INTO section_groups (section_id, newsgroup_name) SELECT id, 'NET.general' FROM sections WHERE name = 'cms'`); err != nil {
		t.Fatalf("insert section_groups: %v", err)
	}

	state := func() (map[string]string, map[string]int64, string) {
		t.Helper()
		gdb, err := db.GetGroupDB("net.general")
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
		arts := map[string]string{}
		nums := map[int64]bool{}
		for rows.Next() {
			var mid, headers, body, root string
			var num int64
			if err := rows.Scan(&mid, &num, &headers, &body, &root); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if nums[num] {
				t.Fatalf("article number %d used twice", num)
			}
			nums[num] = true
			arts[mid] = headers + "|" + body + "|root " + root
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		groups, err := db.MainDBGetAllNewsgroups()
		if err != nil {
			t.Fatalf("MainDBGetAllNewsgroups: %v", err)
		}
		names := map[string]int64{}
		for _, g := range groups {
			names[g.Name] = g.ID
			if g.Name == "net.general" && g.MessageCount != 4 {
				t.Fatalf("net.general message_count = %d, want 4", g.MessageCount)
			}
		}
		var section string
		if err := db.GetMainDB().QueryRow(`SELECT newsgroup_name FROM section_groups`).Scan(&section); err != nil {
			t.Fatalf("section_groups: %v", err)
		}
		return arts, names, section
	}

	for run := 1; run <= 2; run++ {
		if code := runCaseMergeMode(db, dir, "$all", true, false); code != 0 {
			t.Fatalf("run %d: exit code %d", run, code)
		}
		arts, names, section := state()
		want := map[string]string{
			"<a@cm>": "Message-ID: <a@cm>\nNewsgroups: net.general|a|root ",
			"<b@cm>": "Message-ID: <b@cm>\nNewsgroups: net.general|b of the target|root ",
			"<c@cm>": "Message-ID: <c@cm>\nNewsgroups: NET.general|c|root <a@cm>",
			"<d@cm>": "Message-ID: <d@cm>\nNewsgroups: Net.General|d|root ",
		}
		if !reflect.DeepEqual(arts, want) {
			t.Fatalf("run %d: net.general articles\n%v\nwant\n%v", run, arts, want)
		}
		if want := map[string]int64{"net.general": ids["net.general"], "digitalmars.D": ids["digitalmars.D"]}; !reflect.DeepEqual(names, want) {
			t.Fatalf("run %d: newsgroups %v, want %v", run, names, want)
		}
		if section != "net.general" {
			t.Fatalf("run %d: section lists %q, want net.general", run, section)
		}
		for _, v := range []string{"NET.general", "Net.General"} {
			if _, err := os.Stat(database.GroupDBFile(dir, v)); !os.IsNotExist(err) {
				t.Fatalf("run %d: database file of %s still there: %v", run, v, err)
			}
		}
	}
}
