package main

// review-1215 #3: an overview-only row (NULL headers and body, as an XOVER import stores it)
// must not be sent and must not let the group's progress row count as done.

import (
	"sort"
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestTransferOverviewOnlyRowRetried: the stored articles of a batch are offered, the
// overview-only row of the same batch is not, and the progress row books it as retry, so the
// next run with the same range offers the group again.
func TestTransferOverviewOnlyRowRetried(t *testing.T) {
	txIHaveMode(t, "always")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "tx.ihave.overview-only"
	ids := txIHaveSeed(t, db, group, 2)
	const overviewID = "<tx-ihave.overview@tx-ihave.invalid>"
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	// the columns query_InsertOverview writes: headers_json and body_text stay NULL
	_, err = gdb.DB.Exec(`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, reply_count, downloaded)
		VALUES (3, ?, 'tx-ihave', 'tester@tx-ihave.invalid', '2024-01-01 00:00:05', 'Mon, 01 Jan 2024 00:00:05 +0000', '', 10, 1, 0, 0)`, overviewID)
	gdb.Return()
	if err != nil {
		t.Fatalf("insert overview row: %v", err)
	}
	progressDB, err := nntp.OpenTransferProgressDB(t.TempDir(), "fixture.invalid")
	if err != nil {
		t.Fatal(err)
	}
	defer progressDB.Close()

	s := txIHavePeer(t, &fakeserver.PeerOptions{NoStream: true})
	pool := txIHavePool(t, s)
	conn, _, err := transferGetConn(pool, s.Host())
	if err != nil {
		t.Fatalf("transferGetConn: %v", err)
	}
	var mux sync.Mutex
	offered := []string{}
	send := func(article *models.Article, newsgroup string) (int, int, error) {
		mux.Lock()
		defer mux.Unlock()
		offered = append(offered, article.MessageID)
		return 235, 100, nil
	}
	rs := txIHaveStartWorker(t, db, conn, send)
	terr := transferNewsgroup(db, &models.Newsgroup{Name: group}, 10, false, nil, nil, false, nil, progressDB)
	txIHaveStopWorker(t, rs)
	if terr != nil {
		t.Fatalf("transferNewsgroup: %v", terr)
	}

	mux.Lock()
	got := append([]string(nil), offered...)
	mux.Unlock()
	sort.Strings(got)
	want := []string{*ids[0], *ids[1]}
	sort.Strings(want)
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("offered %q, want the stored articles %q only", got, want)
	}
	exists, err := progressDB.NewsgroupExists(group, nil, nil)
	if err != nil || !exists {
		t.Fatalf("progress row present = %t, err = %v, want a row", exists, err)
	}
	done, err := progressDB.GetAllProgressNewsgroups(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if done[group] {
		t.Fatalf("group %s counted as done with an overview-only row not sent", group)
	}
}
