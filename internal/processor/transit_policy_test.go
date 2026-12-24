package processor

import (
	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
	"testing"
	"time"
)

type policyCapture struct {
	groups  []*database.IntakeGroup
	headers []string
	err     error
}

func (c *policyCapture) CheckMessageID(string) int { return history.CasePass }
func (c *policyCapture) RememberReject(string)     {}
func (c *policyCapture) Accept(a *models.Article, _ []string, g []*database.IntakeGroup) (int, error) {
	c.groups = g
	c.headers, c.err = common.RelayHeaders(a, "local.invalid")
	return history.CasePass, nil
}
func TestTransitCrosspostPolicy(t *testing.T) {
	proc := ipolSetup(t, 0)
	const tiny = "ipol.test.tiny"
	if err := proc.DB.InsertNewsgroup(&models.Newsgroup{Name: tiny, Active: true, Status: "y", LowWater: 1, MaxArtSize: 1}); err != nil {
		t.Fatal(err)
	}
	c := &policyCapture{}
	proc.Transit = c
	id := ipolMsgID("cross")
	head := ipolHead(id)
	head[2] = "Newsgroups: " + tiny + "," + ipolGroup
	code, err := ipolFeed(t, proc, id, head, []string{"body"}, "", 0)
	ipolWantAccepted(t, "transit crosspost", code, err)
	if len(c.groups) != 2 || c.groups[0].Name != ipolGroup || c.groups[1].Name != tiny || c.groups[1].Status != "y" {
		t.Fatalf("outgoing group status lost, got %d groups", len(c.groups))
	}
}
func TestTransitHistoricalDate(t *testing.T) {
	proc := ipolSetup(t, 0)
	c := &policyCapture{}
	proc.Transit = c
	id := ipolMsgID("iso")
	head := ipolHead(id, "Injection-Date: "+common.FormatNewsDate(time.Now()))
	head[4] = "Date: 1970-01-01T00:00:00Z"
	a, err := ipolBuild(proc, id, head, nil, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	a.DateString = "" // pure intake reads this from NNTPhead
	code, err := proc.ProcessIncomingArticle(a)
	ipolWantAccepted(t, "transit ISO date", code, err)
	if c.err != nil || common.HeaderValue(c.headers, "Date") != "Thu, 01 Jan 1970 00:00:00 +0000" {
		t.Fatalf("accepted date lost: %v %v", c.headers, c.err)
	}
}
