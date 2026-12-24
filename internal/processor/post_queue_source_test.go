package processor

import (
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// TestPostQueueSourceIsAGroupThatTookThePost: a web crosspost whose first newsgroup is not
// active (skipped) is queued for posting from the newsgroup that took it, not from the first
// one: the post manager reads the article from that newsgroup.
func TestPostQueueSourceIsAGroupThatTookThePost(t *testing.T) {
	proc := postCommitSetup(t)
	if _, err := database.RetryableExec(proc.DB.GetMainDB(), `UPDATE newsgroups SET active = 0 WHERE name = ?`, postCommitGroupA); err != nil {
		t.Fatalf("deactivate %s: %v", postCommitGroupA, err)
	}
	msgid := postCommitMsgID("queue-source")
	date := common.FormatNewsDate(time.Now())
	groups := postCommitGroupA + "," + postCommitGroupB
	headers := []string{
		"Path: .POSTED!not-for-mail",
		"From: Tester <tester@test.invalid>",
		"Newsgroups: " + groups,
		"Subject: post queue source",
		"Date: " + date,
		"Message-ID: " + msgid,
	}
	article := &models.Article{
		MessageID:   msgid,
		Subject:     "post queue source",
		FromHeader:  "Tester <tester@test.invalid>",
		DateString:  date,
		HeadersJSON: strings.Join(headers, "\n"),
		BodyText:    "post queue source body",
		IsThrRoot:   true,
		Lines:       1,
		Bytes:       200,
		Path:        ".POSTED!not-for-mail",
		ArticleNums: make(map[*string]int64),
		Headers:     map[string][]string{"newsgroups": {groups}},
	}
	if err := proc.NewPostQueueWorker().pre_processArticle(article); err != nil {
		t.Fatalf("pre_processArticle: %v", err)
	}
	var source string
	if err := database.RetryableQueryRowScan(proc.DB.GetMainDB(),
		`SELECT n.name FROM post_queue p JOIN newsgroups n ON n.id = p.newsgroup_id WHERE p.message_id = ?`,
		[]any{msgid}, &source); err != nil {
		t.Fatalf("read post_queue row: %v", err)
	}
	if source != postCommitGroupB {
		t.Fatalf("post queued from %q, want %q (the inactive %q never took it)", source, postCommitGroupB, postCommitGroupA)
	}
}
