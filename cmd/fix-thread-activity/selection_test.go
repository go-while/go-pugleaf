package main

import (
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

func TestActivitySelection(t *testing.T) {
	db := adfOptOpenDB(t)
	const group = "test.activity.selection"
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: group, Active: true}); err != nil {
		t.Fatal(err)
	}
	g, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Return()

	// Root 1 is within the cutoff despite its T separator. Root 2 is 27 hours
	// ahead in UTC. Root 3 lacks a usable date. Root 4 has no children.
	_, err = g.DB.Exec(`INSERT INTO articles (article_num, message_id, date_sent) VALUES
		(1, '<1@test>', '2020-01-01 00:00:00'),
		(2, '<2@test>', '2020-02-01 00:00:00'),
		(3, '<3@test>', 'invalid'),
		(4, '<4@test>', '2020-04-01 00:00:00');
		INSERT INTO thread_cache (thread_root, child_articles, last_activity) VALUES
		(1, '', strftime('%Y-%m-%dT%H:%M:%SZ','now','+25 hours','start of day')),
		(2, '', datetime('now','+17 hours') || '-10:00'),
		(3, '', '2100-01-01 00:00:00');
		CREATE TABLE changes_seen (root INTEGER, activity TEXT);
		CREATE TRIGGER record_changes AFTER UPDATE ON thread_cache
		BEGIN INSERT INTO changes_seen VALUES (NEW.thread_root, NEW.last_activity); END;`)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		if err := fixGroupThreadActivity(db, group); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := g.DB.QueryRow(`SELECT coalesce(group_concat(root || '=' || activity ORDER BY root), '') FROM changes_seen`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("updates %q, want %q", got, want)
		}
	}
	check("2=2020-02-01 00:00:00")
	if _, err := g.DB.Exec(`INSERT INTO thread_cache (thread_root, child_articles, last_activity)
		VALUES (4, NULL, '2100-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	check("2=2020-02-01 00:00:00,4=2020-04-01 00:00:00")
}
