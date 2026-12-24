package database

// The transfer end date covers its whole second, also a date_sent stored with an offset
// (recover-db -reorder-by-datesent writes "... 23:59:59+00:00"); before, "<= '... 23:59:59'"
// left that row out and the next month's ">= '... 00:00:00'" did not take it either.

import (
	"testing"
	"time"
)

func TestTransferEndDateWholeSecond(t *testing.T) {
	db := w0DB(t)
	gdb, err := db.GetGroupDB(w0Name("transferend"))
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	t.Cleanup(gdb.Return)
	for i, d := range []string{"1990-01-31 23:59:59+00:00", "1990-02-01 00:00:00"} {
		if _, err := RetryableExec(gdb.DB,
			`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent, date_string, "references",
			                       bytes, lines, path, headers_json, body_text)
			 VALUES (?, ?, 's', 'tester@test.invalid', ?, '', '', 10, 1, 'not-for-mail', '', 'body')`,
			i+1, "<transfer-end-"+string(rune('a'+i))+"@test.invalid>", d); err != nil {
			t.Fatalf("seed %s: %v", d, err)
		}
	}
	end := time.Date(1990, 1, 31, 23, 59, 59, 0, time.UTC)
	n, err := db.GetArticleCountWithDateFilter(gdb, nil, &end)
	if err != nil || n != 1 {
		t.Fatalf("count to %s = %d, %v; want 1, nil", end, n, err)
	}
}
