package database

import (
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

// rr11Null stores a row with nothing but a number, a message-id and a date (may be nil).
const rr11Null = `INSERT INTO articles (article_num, message_id, date_sent, path, imported_at) VALUES (?, ?, ?, NULL, NULL)`

// rr11Batch reads the first ten articles of a group and checks that the read gave its hold on
// the group database back.
func rr11Batch(t *testing.T, db *Database, name string) ([]*models.Article, error) {
	t.Helper()
	g, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Return()
	articles, err := db.GetArticlesBatchWithDateFilter(&models.Newsgroup{Name: name}, 0, nil, nil, 10)
	g.mux.RLock()
	defer g.mux.RUnlock()
	if g.Workers != 1 {
		t.Errorf("%d holders of the group database after the read, want 1 (this test)", g.Workers)
	}
	return articles, err
}

// TestRRBatchReadsNullColumns: one row with NULL columns does not fail the batch.
func TestRRBatchReadsNullColumns(t *testing.T) {
	db := w0DB(t)
	name := fuQueriesGroup(t, false)
	adfBatchExec(t, db, name, rr11Null, 1, adfBatchMsgID(), "2024-01-01 10:00:00")
	adfBatchExec(t, db, name, rr11Article, 2, adfBatchMsgID(), "2024-01-02 10:00:00", "body")
	got, err := rr11Batch(t, db, name)
	if err != nil || len(got) != 2 {
		t.Fatalf("batch = %d articles, %v; want 2, nil", len(got), err)
	}
	if !got[0].BodyMissing || got[1].BodyMissing || got[1].BodyText != "body" {
		t.Errorf("BodyMissing = %v, %v, body %q; want true, false, \"body\"", got[0].BodyMissing, got[1].BodyMissing, got[1].BodyText)
	}
}

// TestRRBatchReportsReadError: a read that breaks off is an error, not the end of the data. A
// view in place of the table raises the error at article 2 (malformed JSON).
func TestRRBatchReportsReadError(t *testing.T) {
	db := w0DB(t)
	name := fuQueriesGroup(t, false)
	t.Cleanup(func() { _, _ = db.DeleteNewsgroup(name) }) // no other test may meet the view
	for i, date := range []string{"2024-01-01 10:00:00", "2024-01-02 10:00:00", "2024-01-03 10:00:00"} {
		adfBatchExec(t, db, name, rr11Article, i+1, adfBatchMsgID(), date, "not json")
	}
	adfBatchExec(t, db, name, `ALTER TABLE articles RENAME TO rr11_articles`)
	adfBatchExec(t, db, name, `CREATE VIEW articles AS SELECT article_num, message_id, subject, from_header, date_sent,
		date_string, "references", bytes, lines, headers_json,
		CASE WHEN article_num = 2 THEN json_extract(body_text, '$') ELSE body_text END AS body_text,
		path, imported_at, spam, hide FROM rr11_articles`)
	if got, err := rr11Batch(t, db, name); err == nil {
		t.Errorf("batch with a read error = %d articles and no error", len(got))
	}
}

// TestRRReadNullArticle: a listed row with NULL columns can be opened by its number; by its
// message-id only when there is a body, because that read is used to copy articles.
func TestRRReadNullArticle(t *testing.T) {
	db := w0DB(t)
	name, mid := fuQueriesGroup(t, true), adfBatchMsgID()
	adfBatchExec(t, db, name, rr11Null, 1, mid, nil)
	g, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Return()
	if a, err := db.GetArticleByNum(g, 1); err != nil || a.MessageID != mid || !a.DateSent.IsZero() {
		t.Errorf("GetArticleByNum = %+v, %v; want the article with an empty date", a, err)
	}
	if o, err := db.GetOverviewByArticleNum(g, 1); err != nil || o.MessageID != mid || !o.DateSent.IsZero() {
		t.Errorf("GetOverviewByArticleNum = %+v, %v; want the overview with an empty date", o, err)
	}
	if _, err := db.GetArticleByMessageID(g, mid); err == nil {
		t.Error("GetArticleByMessageID returned a row without a body")
	}
	adfBatchExec(t, db, name, `UPDATE articles SET body_text = 'body' WHERE article_num = 1`)
	if a, err := db.GetArticleByMessageID(g, mid); err != nil || a.BodyText != "body" {
		t.Errorf("GetArticleByMessageID = %+v, %v; want the article with its body", a, err)
	}
}

func TestOverviewPagesWithNullColumns(t *testing.T) {
	db := w0DB(t)
	name := fuQueriesGroup(t, true)
	for i := 1; i <= 2; i++ {
		adfBatchExec(t, db, name, rr11Null, i, adfBatchMsgID(), nil)
	}
	g, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Return()
	for _, tc := range []struct {
		cursor, want int64
		more         bool
	}{{0, 2, true}, {2, 1, false}} {
		got, _, more, err := db.GetOverviewsPaginated(g, tc.cursor, 1)
		if err != nil || len(got) != 1 || got[0].ArticleNum != tc.want || !got[0].DateSent.IsZero() || more != tc.more {
			t.Errorf("cursor %d: got %v, more %v, error %v", tc.cursor, got, more, err)
		}
	}
}

func TestOverviewPageReportsIterationError(t *testing.T) {
	db := w0DB(t)
	name := fuQueriesGroup(t, false)
	t.Cleanup(func() { _, _ = db.DeleteNewsgroup(name) })
	for i := 1; i <= 2; i++ {
		adfBatchExec(t, db, name, rr11Article, i, adfBatchMsgID(), "2024-01-01 10:00:00", "bad json")
	}
	adfBatchExec(t, db, name, `ALTER TABLE articles RENAME TO originals`)
	adfBatchExec(t, db, name, `CREATE VIEW articles AS SELECT article_num, message_id,
		CASE WHEN article_num=1 THEN json_extract(body_text, '$') ELSE subject END AS subject,
		from_header, date_sent, date_string, "references", bytes, lines, reply_count, downloaded, spam, hide FROM originals`)
	g, err := db.GetGroupDB(name)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Return()
	if page, _, _, err := db.GetOverviewsPaginated(g, 0, 10); err == nil {
		t.Errorf("got %d rows and no error after the read failed", len(page))
	}
}

func TestThreadReplyWithNullColumns(t *testing.T) {
	db, g := fuThreadcountArticles(t, 1)
	fuBatchFaultsHealthyRow(t, g, 1, "2")
	if _, err := RetryableExec(g.DB, "UPDATE articles SET subject=NULL, date_sent=NULL WHERE article_num=2"); err != nil {
		t.Fatal(err)
	}
	replies, total, err := db.GetCachedThreadReplies(g, 1, 1, 10)
	if err != nil || len(replies) != 1 || replies[0].ArticleNum != 2 || total != 1 {
		t.Fatalf("got %v replies, total %d, err %v, want reply 2", replies, total, err)
	}
}
