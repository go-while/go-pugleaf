package processor

// A failed dupe check of a DownloadArticles run (plan fetcher-batched-dupcheck, wave 1): the
// message-id lookup of the listing fails with a local database error. The run fails like a
// failed XHDR: it returns an error, fetches nothing, writes no progress and no fetch_retries
// rows (a backlog of up to -max-batch retries would stall the group's forward fetch behind
// them, though no article failed). The next run lists the range again and fetches it.
//
// The lookup fails for real: the group database's articles.message_id column is renamed, so
// every message-id query of the group fails ("no such column"). This test uses only what the
// base had, so it also runs there: the per-id lookup turned every item into a fetch_retries
// row and moved the progress past the range.
//
// No wall-clock assertion: testWait (PUGLEAF_TEST_DEADLINE) is only a hang guard.

import (
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
)

// dupBatchRenameMsgIdColumn renames the message_id column of the group's articles table.
func dupBatchRenameMsgIdColumn(t *testing.T, e *dlFakeEnv, from, to string) {
	t.Helper()
	groupDB, err := e.proc.DB.GetGroupDB(e.group)
	if err != nil {
		t.Fatalf("GetGroupDB(%s): %v", e.group, err)
	}
	defer groupDB.Return()
	if _, err := database.RetryableExec(groupDB.DB, "ALTER TABLE articles RENAME COLUMN "+from+" TO "+to); err != nil {
		t.Fatalf("rename articles.%s to %s: %v", from, to, err)
	}
}

func TestDLArtDupBatchLookupFailsRange(t *testing.T) {
	const high = 200
	group := dlFakeNewGroup()
	e := dlFakeSetup(t, group, &dlFake{high: high}, nil)

	dupBatchRenameMsgIdColumn(t, e, "message_id", "message_id_gone")
	err := e.run(1, high)
	switch {
	case err == nil:
		t.Errorf("DownloadArticles with a failing message-id lookup returned nil, want an error for the range")
	case !strings.Contains(err.Error(), "dupe check") || !strings.Contains(err.Error(), "LookupMsgIdsInArticlesDB"):
		t.Errorf("DownloadArticles returned %q, want the error of the failed dupe check (LookupMsgIdsInArticlesDB)", err)
	default:
		t.Logf("DownloadArticles: %v", err)
	}
	if n := e.srv.Count("ARTICLE"); n != 0 {
		t.Errorf("ARTICLE commands = %d, want 0 (nothing queued after a failed dupe check)", n)
	}
	retries, rerr := e.pdb.DueFetchRetries(dlFakeProvider, group, time.Now().Add(1000*time.Hour), 1<<20)
	if rerr != nil {
		t.Fatalf("DueFetchRetries: %v", rerr)
	}
	if len(retries) != 0 {
		t.Errorf("%d fetch_retries rows after a failed dupe check, want 0 (first: %+v)", len(retries), retries[0])
	}
	e.wantProgress(0)

	// the database works again: the next run lists the range again and fetches all of it
	dupBatchRenameMsgIdColumn(t, e, "message_id_gone", "message_id")
	if err := e.run(1, high); err != nil {
		t.Fatalf("DownloadArticles after the lookup works again: %v", err)
	}
	e.wantStoredRange(1, high)
	e.wantProgress(high)
}
