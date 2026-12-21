package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// Importing the active file adds catalog rows long before a group's first article.
func TestUnusedGroupDoesNotCreateDatabase(t *testing.T) {
	db := adfOptExpireDB(t)
	for _, tc := range []struct {
		name             string
		dry, peer, prune bool
	}{
		{name: "age.dry", dry: true},
		{name: "age.live"},
		{name: "peer.live", peer: true},
		{name: "prune.dry", prune: true, dry: true},
		{name: "prune.live", prune: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "test.unused." + tc.name
			if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: true, MaxArticles: 10}); err != nil {
				t.Fatal(err)
			}
			path := database.GroupDBFile(db.GetDataDir(), name)
			if tc.peer {
				if err := trimGroupHistory(db, name, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			var deleted, scanned int
			var err error
			if tc.prune {
				deleted, scanned, err = pruneArticlesInGroup(db, name, 10, 20, tc.dry, 0, 0)
			} else {
				deleted, scanned, err = expireArticlesInGroup(db, name, time.Unix(1, 0), 20, tc.dry, tc.peer, 0)
			}
			if err != nil || deleted != 0 || scanned != 0 {
				t.Fatalf("unused group: deleted=%d scanned=%d err=%v", deleted, scanned, err)
			}
			if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
				t.Fatalf("expected no group directory for %s, stat error: %v", name, err)
			}
		})
	}
}

func TestUnusedGroupMissingFileInExistingDirectory(t *testing.T) {
	db := adfOptExpireDB(t)
	const name = "test.unused.directory"
	path := database.GroupDBFile(db.GetDataDir(), name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := expireArticlesInGroup(db, name, time.Unix(1, 0), 20, false, true, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expiry created %s or could not check it: %v", path, err)
	}
}

func TestGroupDatabasePathErrorIsReported(t *testing.T) {
	db := adfOptExpireDB(t)
	const name = "test.invalid.path"
	if err := os.MkdirAll(database.GroupDBFile(db.GetDataDir(), name), 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pruneArticlesInGroup(db, name, 10, 20, true, 0, 0); err == nil {
		t.Fatal("directory in place of a group database was silently skipped")
	}
}

// Intake can commit articles before publishing the new count in the catalog.
func TestPruneExistingDatabaseWithZeroCatalogCount(t *testing.T) {
	db := adfOptExpireDB(t)
	const name = "test.prune.unpublished"
	toolsTestCountersGroup(t, db, name, 0)
	g, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Return()
	if _, err := g.DB.Exec("INSERT INTO articles (article_num, message_id) VALUES (1, '<one@test>'), (2, '<two@test>')"); err != nil {
		t.Fatal(err)
	}
	deleted, scanned, err := pruneArticlesInGroup(db, name, 1, 20, false, 0, 0)
	if err != nil || deleted != 1 || scanned != 2 {
		t.Fatalf("prune: deleted=%d scanned=%d err=%v", deleted, scanned, err)
	}
	got, err := db.NNTPArticleNumbers(g, 1, 2, 2)
	if err != nil || len(got) != 1 || got[0] != 2 {
		t.Fatalf("survivors=%v err=%v, want [2]", got, err)
	}
}
