package processor

// Copy/xref mode (docs/copy-xref-mode.md): with Processor.CopyXrefMode the received Xref,
// continuation included, stays in the stored header block on the bulk (fetcher/importer)
// path and on peer intake; without it both strip it as before. Waits are hang guards only
// (testWait): no wall-clock assertion.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

// copyXrefLines is the received Xref of these tests, folded once.
var copyXrefLines = []string{"Xref: srchost a.b:12", " c.d:34"}

// copyXrefCheck fails unless stored holds the received Xref exactly (keep) or no Xref (!keep).
func copyXrefCheck(t *testing.T, stored string, keep bool) {
	t.Helper()
	has := strings.Contains(stored, strings.Join(copyXrefLines, "\n"))
	if keep && !has {
		t.Errorf("CopyXrefMode on: stored headers lost the received Xref:\n%s", stored)
	}
	if !keep && (has || strings.Contains(strings.ToLower(stored), "xref:") || strings.Contains(stored, "c.d:34")) {
		t.Errorf("CopyXrefMode off: stored headers kept the received Xref:\n%s", stored)
	}
}

// TestCopyXrefIntakeBulk: the bulk path (fetcher, importer) keeps or strips the Xref.
func TestCopyXrefIntakeBulk(t *testing.T) {
	history.NewMsgIdItemCache()
	db := flNntpdbOpenDB(t)
	h := wiringTestHistory(t)
	proc := &Processor{DB: db, History: h, MsgIdCache: history.MsgIdCache}
	db.Batch.SetProcessor(proc)
	group := fmt.Sprintf("cx.bulk.%d", time.Now().UnixNano())
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: group, Description: "copy xref", Active: true, Status: "y", LowWater: 1}); err != nil {
		t.Fatalf("InsertNewsgroup: %v", err)
	}
	for _, keep := range []bool{false, true} {
		proc.CopyXrefMode = keep
		msgid := fmt.Sprintf("<cx-bulk-%v-%d@test.invalid>", keep, time.Now().UnixNano())
		lines := bcLines(msgid, group, nil, copyXrefLines, "copy xref body")
		mark := db.Batch.CommitMark(group)
		if code, err := proc.ProcessArticle(bcArticle(t, msgid, lines), group, true); code != history.CasePass || err != nil {
			t.Fatalf("keep=%v: ProcessArticle = %d, %v; want CasePass, nil", keep, code, err)
		}
		if err := db.Batch.WaitCommitted(mark, nil, testWait); err != nil {
			t.Fatalf("keep=%v: WaitCommitted: %v", keep, err)
		}
		g, err := db.GetGroupDB(group)
		if err != nil {
			t.Fatalf("GetGroupDB: %v", err)
		}
		art, err := db.GetArticleByMessageID(g, msgid)
		g.Return()
		if err != nil || art == nil {
			t.Fatalf("keep=%v: stored article: %v, %v", keep, art, err)
		}
		copyXrefCheck(t, art.HeadersJSON, keep)
	}
}

// TestCopyXrefIntakeFeed: peer intake (IHAVE/TAKETHIS) keeps or strips the Xref.
func TestCopyXrefIntakeFeed(t *testing.T) {
	for _, keep := range []bool{false, true} {
		// one scratch DB per subtest: the next one opens after this one's cleanup
		t.Run(fmt.Sprintf("keep=%v", keep), func(t *testing.T) {
			proc := ipolSetup(t, 0)
			proc.CopyXrefMode = keep
			msgid := ipolMsgID(fmt.Sprintf("copyxref-%v", keep))
			code, err := ipolFeed(t, proc, msgid, ipolHead(msgid, copyXrefLines...), []string{"body"}, "", 0)
			ipolWantAccepted(t, "feed", code, err)
			copyXrefCheck(t, ipolStoredHeaders(t, proc, msgid), keep)
		})
	}
}
