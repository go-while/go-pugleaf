package database

import (
	"database/sql"
	"fmt"
	"testing"
)

// lmInsert stores an article row with each of ids in groupDB, in one transaction.
func lmInsert(t *testing.T, groupDB *GroupDB, ids ...string) {
	t.Helper()
	err := RetryableTransactionExec(groupDB.DB, func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.Exec(`INSERT INTO articles (message_id) VALUES (?)`, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("insert articles: %v", err)
	}
}

// lmCheck compares the set LookupMsgIdsInArticlesDB returned with want.
func lmCheck(t *testing.T, what string, got map[string]bool, err error, want ...string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if len(got) != len(want) {
		t.Errorf("%s: %d ids present, want %d (%v)", what, len(got), len(want), got)
	}
	for _, id := range want {
		if !got[id] {
			t.Errorf("%s: %s missing from the present set", what, id)
		}
	}
}

// TestIntakeDBLookupMsgIds: the batched lookup returns exactly the stored ids among those
// asked, a message-id asked twice once, nothing for an empty list, the same set when the ids
// are split into chunks, and an error (no set) for a closed group database.
func TestIntakeDBLookupMsgIds(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	name := w0Name("idb.lookupmany")
	groupDB, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatalf("GetGroupDB(%s): %v", name, err)
	}
	a, b, c := idbMsgID("many-a"), idbMsgID("many-b"), idbMsgID("many-c")
	lmInsert(t, groupDB, a, b, c)
	none1, none2 := idbMsgID("many-none1"), idbMsgID("many-none2")

	got, err := groupDB.LookupMsgIdsInArticlesDB([]string{a, none1, b, a, none1, c, none2, b})
	lmCheck(t, "mixed with duplicates", got, err, a, b, c)
	if got[none1] || got[none2] {
		t.Errorf("an id that is not stored is in the present set: %v", got)
	}

	got, err = groupDB.LookupMsgIdsInArticlesDB(nil)
	lmCheck(t, "empty list", got, err)

	got, err = groupDB.LookupMsgIdsInArticlesDB([]string{none1, none2})
	lmCheck(t, "none stored", got, err)

	// chunks of 2: the same answer from several queries, a duplicate across chunks included
	old := lookupMsgIdsChunk
	lookupMsgIdsChunk = 2
	got, err = groupDB.LookupMsgIdsInArticlesDB([]string{none1, a, b, none2, c, a, none1})
	lookupMsgIdsChunk = old
	lmCheck(t, "chunks of 2", got, err, a, b, c)

	if err := db.ForceCloseGroupDB(groupDB); err != nil {
		t.Fatalf("ForceCloseGroupDB: %v", err)
	}
	if got, err := groupDB.LookupMsgIdsInArticlesDB([]string{a}); got != nil || err == nil {
		t.Errorf("closed group DB: (%v, %v), want (nil, error)", got, err)
	}
}

// TestIntakeDBLookupMsgIdsOverParamLimit: more distinct ids than SQLite takes host parameters
// in one statement are looked up in several queries (no "too many SQL variables"); the ids
// stored at both sides of the chunk boundary and at the end are all found.
func TestIntakeDBLookupMsgIdsOverParamLimit(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	name := w0Name("idb.lookuplimit")
	groupDB, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatalf("GetGroupDB(%s): %v", name, err)
	}
	defer groupDB.Return()
	n := sqliteMaxVariables + 1000
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("<lm-limit-%d@test.invalid>", i)
	}
	stored := []string{ids[0], ids[sqliteMaxVariables-1], ids[sqliteMaxVariables], ids[n-1]}
	lmInsert(t, groupDB, stored...)
	// each id twice: the duplicates must not count against the bound either
	got, err := groupDB.LookupMsgIdsInArticlesDB(append(append([]string(nil), ids...), ids...))
	lmCheck(t, fmt.Sprintf("%d ids", n), got, err, stored...)
}
