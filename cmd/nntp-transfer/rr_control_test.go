package main

import (
	"strings"
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/nntp-testkit/fakeserver"
)

// TestRRStoredControlMessageNotSent: a group holds a cancel as nntp-fetcher -accept-control
// stores it (the header block with its Control field) and an ordinary article. Only the
// ordinary one goes to the peer (the cancel went out as it was, for the peer to carry out);
// the group says how many it kept back and still counts as done.
func TestRRStoredControlMessageNotSent(t *testing.T) {
	txIHaveMode(t, "never")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "rr.transfer.control"
	t.Cleanup(func() { txSettleForget(group) })
	ids := txIHaveSeed(t, db, group, 1)
	const cancelID = "<rr.cancel@tx-ihave.invalid>"
	block := strings.Join([]string{
		"Path: tx-ihave.invalid!not-for-mail",
		"From: tester@tx-ihave.invalid",
		"Newsgroups: " + group,
		"Subject: cmsg cancel <rr.victim@tx-ihave.invalid>",
		"Date: Mon, 01 Jan 2024 00:00:09 +0000",
		"Message-ID: " + cancelID,
		"Control: ", // a second field counts too
		"Control: cancel <rr.victim@tx-ihave.invalid>",
	}, "\n")
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	_, err = gdb.DB.Exec(`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references", bytes, lines, path, headers_json, body_text)
		VALUES (2, ?, 'cmsg cancel', 'tester@tx-ihave.invalid', '2024-01-01 00:00:09', 'Mon, 01 Jan 2024 00:00:09 +0000', '', 10, 1, 'not-for-mail', ?, 'body')`, cancelID, block)
	gdb.Return()
	if err != nil {
		t.Fatalf("insert the cancel: %v", err)
	}
	progressDB, err := nntp.OpenTransferProgressDB(t.TempDir(), "fixture.invalid")
	if err != nil {
		t.Fatal(err)
	}
	defer progressDB.Close()
	var mux sync.Mutex
	var got []string
	s := txIHavePeer(t, &fakeserver.PeerOptions{
		OnArticle: func(msgID string, wire []string) {
			mux.Lock()
			got = append(got, msgID)
			mux.Unlock()
		},
	})
	rr3Worker(t, db, s)
	logs := txIHaveCaptureLog(t)

	if err := transferNewsgroup(db, &models.Newsgroup{Name: group}, 100, false, nil, nil, false, nil, progressDB); err != nil {
		t.Fatalf("transferNewsgroup: %v", err)
	}
	mux.Lock()
	arrived := strings.Join(got, " ")
	mux.Unlock()
	if arrived != *ids[0] {
		t.Fatalf("the peer got %q, want only the ordinary article %s", arrived, *ids[0])
	}
	if !strings.Contains(logs.String(), "1 stored control message(s) not sent") {
		t.Fatal("the group did not log the control message it kept back")
	}
	done, err := progressDB.GetAllProgressNewsgroups(nil, nil)
	if err != nil || !done[group] {
		t.Fatalf("group counted as done = %t, err = %v; want done", done[group], err)
	}
}
