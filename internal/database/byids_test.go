package database

import (
	"fmt"
	"testing"
)

// TestGetArticlesByIDsOverParamLimit: more ids than SQLite takes host parameters in one
// statement (nntp-transfer's -batch-check accepts up to 100000) are read in several
// queries, and the articles still come in date order across them.
func TestGetArticlesByIDsOverParamLimit(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	name := w0Name("idb.byids")
	groupDB, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatalf("GetGroupDB(%s): %v", name, err)
	}
	defer groupDB.Return()
	n := sqliteMaxVariables + 10
	ids := make([]*string, n)
	for i := range ids {
		id := fmt.Sprintf("<byids-%d@test.invalid>", i)
		ids[i] = &id
	}
	// stored at both ends and behind the chunk boundary, dated against that order
	stored := map[int]string{0: "2024-03-01 00:00:00", sqliteMaxVariables: "2024-01-01 00:00:00", n - 1: "2024-02-01 00:00:00"}
	for i, date := range stored {
		if _, err := groupDB.DB.Exec(`INSERT INTO articles (message_id, subject, from_header, date_sent, date_string,
			"references", bytes, lines, path, headers_json, body_text) VALUES (?, 's', 'f', ?, '', '', 1, 1, 'p', '', 'b')`,
			*ids[i], date); err != nil {
			t.Fatalf("insert %s: %v", *ids[i], err)
		}
	}
	articles, err := db.GetArticlesByIDs(&name, ids)
	if err != nil {
		t.Fatalf("GetArticlesByIDs(%d ids): %v", n, err)
	}
	want := []string{*ids[sqliteMaxVariables], *ids[n-1], *ids[0]}
	if len(articles) != len(want) {
		t.Fatalf("got %d articles, want %d", len(articles), len(want))
	}
	for i, a := range articles {
		if a.MessageID != want[i] {
			t.Fatalf("article %d is %s, want %s (date order)", i, a.MessageID, want[i])
		}
	}
}
