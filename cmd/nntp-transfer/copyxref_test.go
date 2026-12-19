package main

// Copy/xref mode (docs/copy-xref-mode.md) in the transfer: with common.CopyXrefMode an
// article with hide > 0 is not offered (booked as skipped), without it every article is.
// Databases live below t.TempDir(); txIHaveWait is only a hang guard.

import (
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/nntp-testkit/fakeserver"
)

func TestCopyXrefTransferSkipsHidden(t *testing.T) {
	old := common.CopyXrefMode
	t.Cleanup(func() { common.CopyXrefMode = old })
	txIHaveMode(t, "always")
	txIHaveQueues(t, 1)
	db := txIHaveOpenDB(t)
	group := "tx.copyxref.hidden"
	ids := txIHaveSeed(t, db, group, 3)
	gdb, err := db.GetGroupDB(group)
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	_, err = gdb.DB.Exec(`UPDATE articles SET hide = 1 WHERE message_id = ?`, *ids[1])
	gdb.Return()
	if err != nil {
		t.Fatalf("hide article: %v", err)
	}
	s := txIHavePeer(t, &fakeserver.PeerOptions{NoStream: true})
	pool := txIHavePool(t, s)
	conn, _, err := transferGetConn(pool, s.Host())
	if err != nil {
		t.Fatalf("transferGetConn: %v", err)
	}
	var mux sync.Mutex
	var offered []string
	send := func(article *models.Article, newsgroup string) (int, int, error) {
		mux.Lock()
		defer mux.Unlock()
		offered = append(offered, article.MessageID)
		return 235, 100, nil
	}
	rs := txIHaveStartWorker(t, db, conn, send)
	defer txIHaveStopWorker(t, rs)

	for _, on := range []bool{false, true} {
		common.CopyXrefMode = on
		mux.Lock()
		offered = nil
		mux.Unlock()
		progress, offsetQ := txIHaveProgress(&group)
		resp := txIHaveSendJob(t, txIHaveJob(&group, ids, progress, offsetQ))
		if resp == nil || resp.Err != nil {
			t.Fatalf("copy/xref %v: job response: %+v", on, resp)
		}
		mux.Lock()
		got := append([]string(nil), offered...)
		mux.Unlock()
		hiddenSent := false
		for _, id := range got {
			if id == *ids[1] {
				hiddenSent = true
			}
		}
		progress.Mux.RLock()
		skipped := progress.Skipped
		progress.Mux.RUnlock()
		switch {
		case on && (len(got) != 2 || hiddenSent || skipped != 1):
			t.Errorf("copy/xref on: offered %q, skipped %d; want the 2 visible articles and 1 skipped", got, skipped)
		case !on && (len(got) != 3 || skipped != 0):
			t.Errorf("copy/xref off: offered %q, skipped %d; want all 3 and 0 skipped", got, skipped)
		}
	}
}
