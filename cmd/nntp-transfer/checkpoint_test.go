package main

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

func TestTransferCheckpointRequiresSourceAndBatchCompletion(t *testing.T) {
	for _, tc := range []struct {
		name       string
		badSource  bool
		batchError error
		wantError  string
	}{
		{name: "ok"},
		{name: "scan-fails", badSource: true, wantError: "scan message-ID"},
		{name: "batch-fails", batchError: errors.New("fixture delivery failed"), wantError: "unsuccessful batch response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := txIHaveOpenDB(t)
			group := "test.checkpoint." + tc.name
			count := 1
			if tc.badSource {
				count = 2
			}
			ids := txIHaveSeed(t, db, group, count)
			// Leave the catalog count at zero for the populated group. The count is
			// advisory, and the real scan must still send the article it finds.
			if _, err := db.GetMainDB().Exec("UPDATE newsgroups SET message_count=0 WHERE name=?", group); err != nil {
				t.Fatal(err)
			}
			if tc.badSource {
				gdb, err := db.GetGroupDB(group)
				if err != nil {
					t.Fatal(err)
				}
				defer gdb.Return()
				if _, err := gdb.DB.Exec(`ALTER TABLE articles RENAME TO fixture_articles;
					CREATE VIEW articles AS SELECT date_sent,
					CASE WHEN article_num=2 THEN NULL ELSE message_id END AS message_id
					FROM fixture_articles`); err != nil {
					t.Fatal(err)
				}
			}
			progress, err := nntp.OpenTransferProgressDB(t.TempDir(), "fixture.invalid")
			if err != nil {
				t.Fatal(err)
			}
			defer progress.Close()
			txIHaveQueues(t, 1)
			queue := CheckQueues[0]
			transferred := make(chan []string, 1)
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				select {
				case job := <-queue:
					var sent []string
					for _, id := range job.MessageIDs {
						sent = append(sent, *id)
					}
					transferred <- sent
					job.OffsetQ.OffsetBatchDone()
					job.Response(true, tc.batchError)
				case <-stop:
				}
			}()
			done := make(chan error, 1)
			go func() {
				done <- transferNewsgroup(db, &models.Newsgroup{Name: group}, 1, false, nil, nil, false, nil, progress)
			}()
			select {
			case err := <-done:
				if tc.wantError == "" && err != nil {
					t.Fatal(err)
				}
				if tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
					t.Fatalf("transfer error = %v, want %q", err, tc.wantError)
				}
			case <-time.After(txIHaveWait):
				t.Fatal("transfer did not finish")
			}
			select {
			case sent := <-transferred:
				if len(sent) != 1 || sent[0] != *ids[0] {
					t.Fatalf("offered IDs = %v, want first ID %s", sent, *ids[0])
				}
			default:
				t.Fatal("no work reached the transfer worker")
			}
			exists, err := progress.NewsgroupExists(group, nil, nil)
			if err != nil || exists != (tc.wantError == "") {
				t.Fatalf("checkpoint present = %t, err = %v, want %t", exists, err, tc.wantError == "")
			}
		})
	}
}

func TestEmptyTransferDryRunDoesNotCheckpoint(t *testing.T) {
	const group = "test.checkpoint.empty"
	db := txIHaveOpenDB(t)
	txIHaveSeed(t, db, group, 0)
	progress, err := nntp.OpenTransferProgressDB(t.TempDir(), "fixture.invalid")
	if err != nil {
		t.Fatal(err)
	}
	defer progress.Close()
	if err := transferNewsgroup(db, &models.Newsgroup{Name: group}, 1, true, nil, nil, false, nil, progress); err != nil {
		t.Fatal(err)
	}
	if exists, err := progress.NewsgroupExists(group, nil, nil); exists || err != nil {
		t.Fatalf("dry run checkpoint present = %t, err = %v", exists, err)
	}
}

// TestRunTransferFailsOnGroupError: a group whose transfer returns an error (its articles
// table cannot be read) makes runTransfer, and so the exit status, fail.
func TestRunTransferFailsOnGroupError(t *testing.T) {
	const group = "test.checkpoint.groupfail"
	db := txIHaveOpenDB(t)
	txIHaveSeed(t, db, group, 0)
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gdb.DB.Exec(`ALTER TABLE articles RENAME TO fixture_articles`); err != nil {
		gdb.Return()
		t.Fatal(err)
	}
	gdb.Return()
	var wg sync.WaitGroup
	wg.Add(1)
	err = runTransfer(db, []*models.Newsgroup{{Name: group}}, 1, 1, false, nil, nil, false, &wg, nil, nil)
	if err == nil {
		t.Fatal("runTransfer returned nil after a group failed")
	}
}
