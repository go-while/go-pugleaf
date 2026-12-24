package processor

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// postQueueQueue runs a web crosspost to postCommitGroupA and postCommitGroupB through the
// post queue worker and returns the newsgroup its post_queue row names.
func postQueueQueue(t *testing.T, proc *Processor, tag string) string {
	t.Helper()
	msgid := postCommitMsgID(tag)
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
	return source
}

// TestPostQueueSourceIsAGroupThatTookThePost: a web crosspost whose first newsgroup is not
// active (skipped) is queued for posting from the newsgroup that took it, not from the first
// one: the post manager reads the article from that newsgroup.
func TestPostQueueSourceIsAGroupThatTookThePost(t *testing.T) {
	proc := postCommitSetup(t)
	if _, err := database.RetryableExec(proc.DB.GetMainDB(), `UPDATE newsgroups SET active = 0 WHERE name = ?`, postCommitGroupA); err != nil {
		t.Fatalf("deactivate %s: %v", postCommitGroupA, err)
	}
	if source := postQueueQueue(t, proc, "queue-source"); source != postCommitGroupB {
		t.Fatalf("post queued from %q, want %q (the inactive %q never took it)", source, postCommitGroupB, postCommitGroupA)
	}
}

// TestPostQueueSourceIsAStoredCopy (review r1 finding 6): both newsgroups take the web
// crosspost, but only the second one's write is confirmed (the first one's still waits, for
// example behind a long write of maintenance, or was dropped). The post is queued from the
// second one: the post manager reads the article from that newsgroup only and parks the post
// after its attempts when the row is missing there.
func TestPostQueueSourceIsAStoredCopy(t *testing.T) {
	proc := postCommitSetup(t)
	postCommitInstallFake(t, database.ErrBatchWaitTimeout) // no write confirmed by the barrier
	orig := postArticleStored
	t.Cleanup(func() { postArticleStored = orig })
	postArticleStored = func(_ *Processor, group, _ string) (bool, error) {
		return group == postCommitGroupB, nil
	}
	if source := postQueueQueue(t, proc, "queue-stored"); source != postCommitGroupB {
		t.Fatalf("post queued from %q, want %q (the only stored copy)", source, postCommitGroupB)
	}
}

// TestPostQueueSourceWhileFirstWriteWaits (review r2 finding 1): a long write holds the first
// newsgroup's database (BEGIN IMMEDIATE on a connection of its own) while the post queue
// stores a web crosspost. That group's batch write waits; the second group's write must not
// wait behind it, so the post is queued from the second newsgroup, whose copy is stored.
func TestPostQueueSourceWhileFirstWriteWaits(t *testing.T) {
	proc := postCommitSetup(t)
	orig := postQueueSourceWait
	t.Cleanup(func() { postQueueSourceWait = orig })
	postQueueSourceWait = 2 * time.Second // the first group's write stays held all that time
	gdb, err := proc.DB.GetGroupDB(postCommitGroupA)
	if err != nil {
		t.Fatalf("GetGroupDB %s: %v", postCommitGroupA, err)
	}
	t.Cleanup(gdb.Return)
	ctx := context.Background()
	conn, err := gdb.DB.Conn(ctx)
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("BEGIN IMMEDIATE: %v", err)
	}
	source := postQueueQueue(t, proc, "queue-held")
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatalf("ROLLBACK: %v", err)
	}
	if source != postCommitGroupB {
		t.Fatalf("post queued from %q, want %q (the copy that was not held)", source, postCommitGroupB)
	}
}
