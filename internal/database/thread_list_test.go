package database

// Tests for thread_list.go (plan web-redesign, slice threadlist-core). Identifiers use the
// tl/TestThreadList prefixes.

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// tlArt is one article row of a tl test group. date "" stores the default tlBaseDate,
// tlNullDate stores NULL.
type tlArt struct {
	num  int64
	date string
	refs string
	hide int
}

const (
	tlBaseDate = "2026-10-01 12:00:00"
	tlNullDate = "NULL" // tlArt.date of a row whose date_sent is NULL
)

// tlGroup opens a fresh group database (returned on cleanup).
func tlGroup(t *testing.T) (*Database, *GroupDB) {
	t.Helper()
	db := w0DB(t)
	gdb, err := db.GetGroupDB(w0Name("tl.grp"))
	if err != nil {
		t.Fatalf("GetGroupDB: %v", err)
	}
	t.Cleanup(gdb.Return)
	return db, gdb
}

func tlMID(num int64) string { return fmt.Sprintf("<tl%d@test>", num) }

// tlInsertArts inserts arts in one transaction; message-id <tlN@test>, subject "tl N".
func tlInsertArts(t *testing.T, gdb *GroupDB, arts []tlArt) {
	t.Helper()
	err := RetryableTransactionExec(gdb.DB, func(tx *sql.Tx) error {
		stmt, err := tx.Prepare(`INSERT INTO articles (article_num, message_id, subject, from_header, date_sent,
			date_string, "references", bytes, lines, reply_count, path, headers_json, body_text, downloaded, spam, hide)
			VALUES (?, ?, ?, ?, ?, '', ?, 100, 3, 0, 'not-for-mail', '', '', 1, 0, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, a := range arts {
			var date interface{} = a.date
			switch a.date {
			case "":
				date = tlBaseDate
			case tlNullDate:
				date = nil
			}
			if _, err := stmt.Exec(a.num, tlMID(a.num), fmt.Sprintf("tl %d", a.num), fmt.Sprintf("Tl %d <tl%d@example.invalid>", a.num, a.num),
				date, a.refs, a.hide); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("insert articles: %v", err)
	}
}

// tlInsertThread writes the threads rows (root row child = root, every child a direct reply)
// and the thread_cache row of one thread. list is child_articles verbatim.
func tlInsertThread(t *testing.T, gdb *GroupDB, root int64, children []int64, list, lastActivity string, messageCount int) {
	t.Helper()
	if _, err := RetryableExec(gdb.DB, `INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (?, NULL, ?, 0, 0)`, root, root); err != nil {
		t.Fatalf("insert thread root %d: %v", root, err)
	}
	for _, c := range children {
		if _, err := RetryableExec(gdb.DB, `INSERT INTO threads (root_article, parent_article, child_article, depth, thread_order) VALUES (?, ?, ?, 1, 0)`, root, root, c); err != nil {
			t.Fatalf("insert thread child %d: %v", c, err)
		}
	}
	if _, err := RetryableExec(gdb.DB, `INSERT INTO thread_cache (thread_root, root_date, message_count, child_articles, last_child_number, last_activity)
		VALUES (?, ?, ?, ?, ?, ?)`, root, tlBaseDate, messageCount, list, root, lastActivity); err != nil {
		t.Fatalf("insert thread_cache %d: %v", root, err)
	}
}

// tlSeedThreads builds four threads; root 4 is hidden.
//
//	root 1: children 5,6     last 10-03  count 3
//	root 2: child 7          last 10-05  count 2
//	root 3: children 8,9,10  last 10-01  count 4
//	root 4 (hidden): none    last 10-09  count 1
func tlSeedThreads(t *testing.T, gdb *GroupDB) {
	t.Helper()
	var arts []tlArt
	for n := int64(1); n <= 10; n++ {
		a := tlArt{num: n}
		switch n {
		case 4:
			a.hide = 1
		case 5, 6:
			a.refs = tlMID(1)
		case 7:
			a.refs = tlMID(2)
		case 8, 9, 10:
			a.refs = tlMID(3)
		}
		arts = append(arts, a)
	}
	tlInsertArts(t, gdb, arts)
	tlInsertThread(t, gdb, 1, []int64{5, 6}, "5,6", "2026-10-03 00:00:00", 3)
	tlInsertThread(t, gdb, 2, []int64{7}, "7", "2026-10-05 00:00:00", 2)
	tlInsertThread(t, gdb, 3, []int64{8, 9, 10}, "8,9,10", "2026-10-01 00:00:00", 4)
	tlInsertThread(t, gdb, 4, nil, "", "2026-10-09 00:00:00", 1)
}

func tlRoots(p *ThreadRootsPage) []int64 {
	out := make([]int64, 0, len(p.Entries))
	for _, e := range p.Entries {
		out = append(out, e.Root.ArticleNum)
	}
	return out
}

func TestThreadListRootsPageSorts(t *testing.T) {
	db, gdb := tlGroup(t)
	tlSeedThreads(t, gdb)

	for _, tc := range []struct {
		sort string
		desc bool
		want []int64
	}{
		{ThreadSortActivity, true, []int64{2, 1, 3}},
		{ThreadSortActivity, false, []int64{3, 1, 2}},
		{ThreadSortReplies, true, []int64{3, 1, 2}},
		{ThreadSortReplies, false, []int64{2, 1, 3}},
	} {
		p, err := db.GetThreadRootsPage(gdb, tc.sort, tc.desc, 0, 10)
		if err != nil {
			t.Fatalf("%s desc=%v: %v", tc.sort, tc.desc, err)
		}
		if got := tlRoots(p); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s desc=%v: roots %v, want %v", tc.sort, tc.desc, got, tc.want)
		}
		if p.Total != 4 || p.Offset != 0 || p.Limit != 10 {
			t.Errorf("%s desc=%v: Total %d Offset %d Limit %d, want 4 0 10", tc.sort, tc.desc, p.Total, p.Offset, p.Limit)
		}
	}

	p, err := db.GetThreadRootsPage(gdb, ThreadSortActivity, true, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	byRoot := map[int64]*ThreadRootEntry{}
	for _, e := range p.Entries {
		byRoot[e.Root.ArticleNum] = e
	}
	if e := byRoot[3]; e == nil {
		t.Errorf("root 3 missing")
	} else if e.Replies != 3 || e.MessageCount != 4 || e.Root.Subject != "tl 3" || e.Root.MessageID != tlMID(3) ||
		e.LastActivity.Format(dbDateFormat) != "2026-10-01 00:00:00" || e.Root.DateSent.Format(dbDateFormat) != tlBaseDate {
		t.Errorf("entry of root 3 = %+v (root %+v)", e, e.Root)
	}

	// Window: offset/limit and their clamps.
	if p, err = db.GetThreadRootsPage(gdb, ThreadSortActivity, true, 1, 1); err != nil || !reflect.DeepEqual(tlRoots(p), []int64{1}) {
		t.Errorf("offset 1 limit 1: %v %v, want [1]", tlRoots(p), err)
	}
	if p, err = db.GetThreadRootsPage(gdb, ThreadSortActivity, true, -5, 0); err != nil || p.Offset != 0 || p.Limit != ThreadRootsDefaultLimit || len(p.Entries) != 3 {
		t.Errorf("offset -5 limit 0: %+v %v", p, err)
	}
	if p, err = db.GetThreadRootsPage(gdb, ThreadSortReplies, true, 1<<40, 1<<20); err != nil || p.Offset != ThreadRootsMaxOffset || p.Limit != ThreadRootsMaxLimit || len(p.Entries) != 0 {
		t.Errorf("huge offset and limit: %+v %v", p, err)
	}
	if _, err = db.GetThreadRootsPage(gdb, "subject", true, 0, 10); !errors.Is(err, ErrUnknownThreadSort) {
		t.Errorf("unknown sort: err %v, want ErrUnknownThreadSort", err)
	}
}

// TestThreadListEmptyThreadTables: a -no-threading group has articles but no thread rows.
func TestThreadListEmptyThreadTables(t *testing.T) {
	db, gdb := tlGroup(t)
	tlInsertArts(t, gdb, []tlArt{{num: 1}, {num: 2}, {num: 3}})

	for _, s := range []string{ThreadSortActivity, ThreadSortReplies} {
		p, err := db.GetThreadRootsPage(gdb, s, true, 0, 50)
		if err != nil || p.Total != 0 || len(p.Entries) != 0 || p.Entries == nil {
			t.Errorf("%s: %+v %v, want an empty page", s, p, err)
		}
	}
	lists, err := db.GetThreadChildLists(gdb, []int64{1, 2, 3}, 0)
	if err != nil || len(lists) != 0 {
		t.Errorf("GetThreadChildLists: %v %v, want empty", lists, err)
	}
	if root, found, err := db.GetThreadRootOf(gdb, 2); err != nil || found || root != 0 {
		t.Errorf("GetThreadRootOf: %d %v %v, want not found", root, found, err)
	}
	ovs, _, more, err := db.GetOverviewsByDatePage(gdb, DateCursor{}, 10, false)
	if err != nil || more || len(ovs) != 3 {
		t.Errorf("GetOverviewsByDatePage: %d rows more=%v %v, want 3 rows", len(ovs), more, err)
	}
}

func TestThreadListChildLists(t *testing.T) {
	db, gdb := tlGroup(t)
	tlSeedThreads(t, gdb)
	tlInsertArts(t, gdb, []tlArt{{num: 11}, {num: 12}, {num: 20}})
	tlInsertThread(t, gdb, 20, nil, "11, 11,abc,,20,12", "2026-10-02 00:00:00", 3)

	lists, err := db.GetThreadChildLists(gdb, []int64{1, 3, 4, 20, 99, 3, 0, -1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64]ThreadChildList{
		1:  {Children: []int64{5, 6}, Count: 2},
		3:  {Children: []int64{8, 9, 10}, Count: 3},
		4:  {Children: []int64{}, Count: 0},
		20: {Children: []int64{11, 12}, Count: 6}, // Count counts the stored entries
	}
	if len(lists) != len(want) {
		t.Fatalf("got roots %v, want %d entries (no 99)", lists, len(want))
	}
	for root, w := range want {
		got := lists[root]
		if got == nil || !reflect.DeepEqual(*got, w) {
			t.Errorf("root %d: %+v, want %+v", root, got, w)
		}
	}

	// The length cut-off: "8,9,10" is 6 bytes.
	if lists, err = db.GetThreadChildLists(gdb, []int64{1, 3}, 5); err != nil {
		t.Fatal(err)
	}
	if got := lists[3]; got == nil || !got.TooLong || got.Children != nil || got.Count != 3 {
		t.Errorf("root 3 over the cut-off: %+v, want TooLong, no children, Count 3", got)
	}
	if got := lists[1]; got == nil || got.TooLong || !reflect.DeepEqual(got.Children, []int64{5, 6}) {
		t.Errorf("root 1 under the cut-off: %+v", got)
	}
	if lists, err = db.GetThreadChildLists(gdb, []int64{3}, 6); err != nil || lists[3] == nil || lists[3].TooLong {
		t.Errorf("root 3 at exactly the cut-off: %+v %v, want loaded", lists[3], err)
	}

	many := make([]int64, ThreadRootsMaxLimit+1)
	for i := range many {
		many[i] = int64(i + 1)
	}
	if _, err := db.GetThreadChildLists(gdb, many, 0); !errors.Is(err, ErrTooManyArticleNums) {
		t.Errorf("%d roots: err %v, want ErrTooManyArticleNums", len(many), err)
	}
}

func TestThreadListOverviewsByNums(t *testing.T) {
	db, gdb := tlGroup(t)
	const n = 3*OverviewsByNumsChunk + 7 // four IN lists
	arts := make([]tlArt, 0, n)
	for i := int64(1); i <= n; i++ {
		a := tlArt{num: i}
		if i == 600 {
			a.hide = 2
		}
		arts = append(arts, a)
	}
	tlInsertArts(t, gdb, arts)

	req := []int64{0, -3, 5, 5}
	for i := int64(1); i <= n+10; i++ {
		req = append(req, i)
	}
	ovs, err := db.GetOverviewsByArticleNums(gdb, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(ovs) != n {
		t.Fatalf("got %d overviews, want %d", len(ovs), n)
	}
	for i := int64(1); i <= n; i++ {
		o := ovs[i]
		if o == nil || o.ArticleNum != i || o.MessageID != tlMID(i) || o.Subject != fmt.Sprintf("tl %d", i) || o.Lines != 3 || o.Bytes != 100 {
			t.Fatalf("overview %d = %+v", i, o)
		}
	}
	if ovs[600].Hide != 2 {
		t.Errorf("hidden article 600: Hide %d, want 2 (hidden rows are returned)", ovs[600].Hide)
	}
	if empty, err := db.GetOverviewsByArticleNums(gdb, nil); err != nil || len(empty) != 0 {
		t.Errorf("no numbers: %v %v", empty, err)
	}
	tooMany := make([]int64, OverviewsByNumsMax+1)
	for i := range tooMany {
		tooMany[i] = int64(i + 1)
	}
	if _, err := db.GetOverviewsByArticleNums(gdb, tooMany); !errors.Is(err, ErrTooManyArticleNums) {
		t.Errorf("%d numbers: err %v, want ErrTooManyArticleNums", len(tooMany), err)
	}
}

// tlDatePageDates are the dates of TestThreadListDatePage: equal dates, a zero date, NULL
// dates and hidden rows (7 dated, 13 NULL).
var tlDatePageDates = map[int64]string{
	1:  "2026-10-01 00:00:00",
	2:  "2026-10-02 00:00:00",
	3:  "2026-10-02 00:00:00",
	4:  "2026-10-02 00:00:00",
	5:  "2026-10-03 00:00:00",
	6:  "2026-09-01 00:00:00",
	7:  "2026-10-04 00:00:00", // hidden
	8:  "2026-10-03 00:00:00",
	9:  "2026-10-02 00:00:00",
	10: "0001-01-01 00:00:00", // the zero date: a dated row, the oldest
	11: tlNullDate,
	12: tlNullDate,
	13: tlNullDate, // hidden
	14: tlNullDate,
}

// tlDatePageSeed inserts tlDatePageDates and returns the visible rows newest first: dated rows
// by date DESC then number, then the NULL rows by number.
func tlDatePageSeed(t *testing.T, gdb *GroupDB) []int64 {
	t.Helper()
	var arts []tlArt
	var visible []int64
	for num, d := range tlDatePageDates {
		a := tlArt{num: num, date: d}
		if num == 7 || num == 13 {
			a.hide = 1
		} else {
			visible = append(visible, num)
		}
		arts = append(arts, a)
	}
	tlInsertArts(t, gdb, arts)
	sort.Slice(visible, func(i, j int) bool {
		a, b := tlDatePageDates[visible[i]], tlDatePageDates[visible[j]]
		if (a == tlNullDate) != (b == tlNullDate) {
			return b == tlNullDate
		}
		if a != b && a != tlNullDate {
			return a > b
		}
		return visible[i] < visible[j]
	})
	return visible
}

// tlDatePageAll pages through the whole list with limit, carrying the cursor as a link does
// (DateKey, then ParseDateCursor), and returns the article numbers in page order.
func tlDatePageAll(t *testing.T, db *Database, gdb *GroupDB, limit int, asc bool, max int) []int64 {
	t.Helper()
	var got []int64
	var cur DateCursor
	for pages := 0; ; pages++ {
		if pages > max+1 {
			t.Fatalf("asc=%v limit %d: no end after %d pages (got %v)", asc, limit, pages, got)
		}
		ovs, next, more, err := db.GetOverviewsByDatePage(gdb, cur, limit, asc)
		if err != nil {
			t.Fatalf("asc=%v limit %d: %v", asc, limit, err)
		}
		if len(ovs) > limit || (more && len(ovs) != limit) {
			t.Fatalf("asc=%v limit %d: page of %d rows, more=%v", asc, limit, len(ovs), more)
		}
		for _, o := range ovs {
			got = append(got, o.ArticleNum)
			want := tlDatePageDates[o.ArticleNum]
			if want == tlNullDate {
				want = "0001-01-01 00:00:00"
			}
			if o.DateSent.Format(dbDateFormat) != want {
				t.Fatalf("article %d: date %v, want %s", o.ArticleNum, o.DateSent, want)
			}
		}
		if !more {
			return got
		}
		var ok bool
		if cur, ok = ParseDateCursor(next.Num, next.DateKey()); !ok || cur.Num != next.Num || cur.Null != next.Null || !cur.Date.Equal(next.Date) {
			t.Fatalf("cursor %+v does not survive its link form %d/%q (%+v, %v)", next, next.Num, next.DateKey(), cur, ok)
		}
	}
}

// TestThreadListDatePage: every visible row is listed exactly once in date order, for every
// page size and both directions: the zero date sorts as the oldest date, NULL-dated rows come
// after all dated rows (before them ascending) and stay reachable across pages.
func TestThreadListDatePage(t *testing.T) {
	db, gdb := tlGroup(t)
	wantDesc := tlDatePageSeed(t, gdb)
	wantAsc := make([]int64, len(wantDesc))
	for i, num := range wantDesc {
		wantAsc[len(wantDesc)-1-i] = num
	}
	for _, asc := range []bool{false, true} {
		want := wantDesc
		if asc {
			want = wantAsc
		}
		for _, limit := range []int{1, 2, 3, 4, 100} {
			if got := tlDatePageAll(t, db, gdb, limit, asc, len(want)); !reflect.DeepEqual(got, want) {
				t.Errorf("asc=%v limit %d: %v, want %v", asc, limit, got, want)
			}
		}
	}
	if ovs, _, _, err := db.GetOverviewsByDatePage(gdb, DateCursor{}, 0, false); err != nil || len(ovs) != len(wantDesc) {
		t.Errorf("limit 0 (default): %d rows %v", len(ovs), err)
	}
	// A cursor in the NULL block: descending only NULL rows follow, ascending the dated ones.
	ovs, _, _, err := db.GetOverviewsByDatePage(gdb, DateCursor{Num: 11, Null: true}, 100, false)
	if err != nil || len(ovs) != 2 || ovs[0].ArticleNum != 12 || ovs[1].ArticleNum != 14 {
		t.Errorf("after NULL row 11 (desc): %d rows %v, want 12, 14", len(ovs), err)
	}
	ovs, _, _, err = db.GetOverviewsByDatePage(gdb, DateCursor{Num: 12, Null: true}, 100, true)
	if err != nil || len(ovs) != 1+len(wantDesc)-3 || ovs[0].ArticleNum != 11 || ovs[1].ArticleNum != 10 {
		t.Errorf("after NULL row 12 (asc): %d rows %v, want 11 then the dated rows from the zero date", len(ovs), err)
	}
}

// TestThreadListDatePageCursorGone: the cursor is a key, so a page continues the same whether
// its row still exists, has expired (deleted) or was hidden since: no difference tells a hidden
// row from an expired one. Also for a cursor in the NULL block and on the zero date.
func TestThreadListDatePageCursorGone(t *testing.T) {
	for _, tc := range []struct {
		name string
		cur  DateCursor
		asc  bool
	}{
		{"dated desc", DateCursor{Num: 3, Date: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)}, false},
		{"dated asc", DateCursor{Num: 3, Date: time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)}, true},
		{"zero date desc", DateCursor{Num: 10}, false},
		{"null desc", DateCursor{Num: 12, Null: true}, false},
		{"null asc", DateCursor{Num: 12, Null: true}, true},
	} {
		page := func(gdb *GroupDB, db *Database) []int64 {
			ovs, _, _, err := db.GetOverviewsByDatePage(gdb, tc.cur, 100, tc.asc)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			var nums []int64
			for _, o := range ovs {
				nums = append(nums, o.ArticleNum)
			}
			return nums
		}
		var results [][]int64
		for _, change := range []string{"", "DELETE FROM articles WHERE article_num = ?", "UPDATE articles SET hide = 1 WHERE article_num = ?"} {
			db, gdb := tlGroup(t)
			tlDatePageSeed(t, gdb)
			if change != "" {
				if _, err := RetryableExec(gdb.DB, change, tc.cur.Num); err != nil {
					t.Fatalf("%s: %s: %v", tc.name, change, err)
				}
			}
			results = append(results, page(gdb, db))
		}
		if len(results[0]) == 0 || !reflect.DeepEqual(results[0], results[1]) || !reflect.DeepEqual(results[0], results[2]) {
			t.Errorf("%s: present %v, expired %v, hidden %v: want the same page", tc.name, results[0], results[1], results[2])
		}
		for _, n := range results[0] {
			if n == tc.cur.Num {
				t.Errorf("%s: the cursor row %d is listed again", tc.name, n)
			}
		}
	}
}

// TestThreadListParseDateCursor: links carry only a positive number with "null" or a date in
// one of the stored text forms (dbDateFormat, the driver's timestamp forms), kept verbatim;
// anything else is no cursor.
func TestThreadListParseDateCursor(t *testing.T) {
	noon := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		num  int64
		key  string
		ok   bool
		date time.Time // checked when not zero
	}{
		{5, "2026-10-02 00:00:00", true, time.Time{}},
		{5, "0001-01-01 00:00:00", true, time.Time{}},
		{5, "9999-12-31 23:59:59", true, time.Time{}},
		{5, "null", true, time.Time{}},
		{5, "2026-10-02 12:00:00", true, noon},
		{5, "2026-10-02T12:00:00", true, noon},
		{5, "2026-10-02 12:00:00+00:00", true, noon},
		{5, "2026-10-02T14:00:00+02:00", true, noon},
		{5, "2026-10-02 07:00:00-05:00", true, noon},
		{5, "2026-10-02T12:00:00Z", true, noon},
		{5, "2026-10-02 12:00:00.5", true, noon.Add(500 * time.Millisecond)},
		{5, "2026-10-02T12:00:00.123456789+00:00", true, noon.Add(123456789)},
		{0, "2026-10-02 00:00:00", false, time.Time{}},
		{-1, "null", false, time.Time{}},
		{5, "", false, time.Time{}},
		{5, "NULL", false, time.Time{}},
		{5, "2026-10-02", false, time.Time{}},
		{5, "2026-10-02 12:00", false, time.Time{}},
		{5, "2026-13-02 00:00:00", false, time.Time{}},
		{5, "2026-02-30 00:00:00", false, time.Time{}},
		{5, "2026-10-02 25:00:00", false, time.Time{}},
		{5, "2026-10-02 1:00:00", false, time.Time{}},
		{5, "2026-10-02  12:00:00", false, time.Time{}},
		{5, "2026-10-02 00:00:00 ", false, time.Time{}},
		{5, " 2026-10-02 00:00:0", false, time.Time{}},
		{5, "+026-10-02 00:00:00", false, time.Time{}},
		{5, "2026-10-02 12:00:00 +00:00", false, time.Time{}},
		{5, "2026-10-02 12:00:00+0000", false, time.Time{}},
		{5, "2026-10-02 12:00:00+00", false, time.Time{}},
		{5, "2026-10-02 12:00:00+", false, time.Time{}},
		{5, "2026-10-02 12:00:00+25:00", false, time.Time{}},
		{5, "2026-10-02 12:00:00.", false, time.Time{}},
		{5, "2026-10-02 12:00:00.1234567890", false, time.Time{}},
		{5, "2026-10-02 12:00:00+00:00\n", false, time.Time{}},
		{5, "2026-10-02 12:00:00+00:00' OR 1=1 --", false, time.Time{}},
		{5, "2026-10-02 12:00:00" + strings.Repeat("0", 30), false, time.Time{}},
	} {
		cur, ok := ParseDateCursor(tc.num, tc.key)
		if ok != tc.ok {
			t.Errorf("ParseDateCursor(%d, %q) ok = %v, want %v", tc.num, tc.key, ok, tc.ok)
			continue
		}
		if ok && (cur.Num != tc.num || cur.DateKey() != tc.key) {
			t.Errorf("ParseDateCursor(%d, %q) = %+v (key %q): does not round-trip", tc.num, tc.key, cur, cur.DateKey())
		}
		if ok && !tc.date.IsZero() && !cur.Date.Equal(tc.date) {
			t.Errorf("ParseDateCursor(%d, %q) date %v, want %v", tc.num, tc.key, cur.Date, tc.date)
		}
	}
	// A cursor built from a date alone (no stored text) keys in dbDateFormat.
	if k := (DateCursor{Num: 1, Date: noon}).DateKey(); k != "2026-10-02 12:00:00" {
		t.Errorf("DateKey without Key = %q", k)
	}
}

// TestThreadListDatePageStoredForms: date_sent written in the driver's text form ("...+00:00",
// as a time.Time bound through mattn/go-sqlite3 stores it, e.g. by recover-db
// -reorder-by-datesent) next to dbDateFormat rows and NULL rows. Same-second blocks larger than
// the page and straddling page boundaries are listed exactly once in both directions, carrying
// the cursor through its link form (url.Values encoding, so the '+' of an offset survives), and
// paging ends.
func TestThreadListDatePageStoredForms(t *testing.T) {
	db, gdb := tlGroup(t)
	const blockA = "2026-10-02 12:00:00+00:00" // stored as text, 7 rows (one hidden)
	stored := map[int64]string{
		1:  "2026-10-01 12:00:00",
		2:  "2026-10-03 12:00:00",
		30: "2026-10-02 12:00:00", // the same second as blockA in dbDateFormat
		31: "2026-10-02 12:00:00", // the same second as blockA in dbDateFormat
		40: tlNullDate,
		41: tlNullDate,
	}
	for n := int64(10); n <= 16; n++ {
		stored[n] = blockA
	}
	var arts []tlArt
	for num, d := range stored {
		a := tlArt{num: num, date: d}
		if num == 13 {
			a.hide = 1
		}
		arts = append(arts, a)
	}
	// Block B: 5 rows whose date the driver writes from a time.Time.
	for n := int64(20); n <= 24; n++ {
		arts = append(arts, tlArt{num: n})
	}
	tlInsertArts(t, gdb, arts)
	blockB := time.Date(2026, 10, 2, 13, 0, 0, 0, time.UTC)
	if _, err := RetryableExec(gdb.DB, `UPDATE articles SET date_sent = ? WHERE article_num BETWEEN 20 AND 24`, blockB); err != nil {
		t.Fatalf("bind time.Time: %v", err)
	}
	var text string
	if err := RetryableQueryRowScan(gdb.DB, `SELECT CAST(date_sent AS TEXT) FROM articles WHERE article_num = 20`, nil, &text); err != nil {
		t.Fatalf("stored text of 20: %v", err)
	}
	if text != "2026-10-02 13:00:00+00:00" {
		t.Fatalf("driver stored %q, want the offset form", text)
	}
	for n := int64(20); n <= 24; n++ {
		stored[n] = text
	}

	// The expected order is ORDER BY date_sent on the stored text: dated rows newest first
	// (article number ascending within a date), then the NULL rows by number.
	var dated, nulls []int64
	for num, d := range stored {
		switch {
		case num == 13:
		case d == tlNullDate:
			nulls = append(nulls, num)
		default:
			dated = append(dated, num)
		}
	}
	sort.Slice(dated, func(i, j int) bool {
		a, b := stored[dated[i]], stored[dated[j]]
		if a != b {
			return a > b
		}
		return dated[i] < dated[j]
	})
	sort.Slice(nulls, func(i, j int) bool { return nulls[i] < nulls[j] })
	wantDesc := append(dated, nulls...)
	wantAsc := make([]int64, len(wantDesc))
	for i, num := range wantDesc {
		wantAsc[len(wantDesc)-1-i] = num
	}

	for _, asc := range []bool{false, true} {
		want := wantDesc
		if asc {
			want = wantAsc
		}
		for _, limit := range []int{1, 2, 3, 4, 5, 100} {
			var got []int64
			var cur DateCursor
			for pages := 0; ; pages++ {
				if pages > len(want)+1 {
					t.Fatalf("asc=%v limit %d: no end after %d pages (got %v)", asc, limit, pages, got)
				}
				ovs, next, more, err := db.GetOverviewsByDatePage(gdb, cur, limit, asc)
				if err != nil {
					t.Fatalf("asc=%v limit %d: %v", asc, limit, err)
				}
				for _, o := range ovs {
					got = append(got, o.ArticleNum)
				}
				if !more {
					break
				}
				link := url.Values{"cdate": {next.DateKey()}}.Encode()
				q, err := url.ParseQuery(link)
				if err != nil {
					t.Fatalf("asc=%v limit %d: link %q: %v", asc, limit, link, err)
				}
				var ok bool
				if cur, ok = ParseDateCursor(next.Num, q.Get("cdate")); !ok || cur.DateKey() != next.DateKey() {
					t.Fatalf("asc=%v limit %d: cursor %+v does not survive its link %q (%+v, %v)", asc, limit, next, link, cur, ok)
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("asc=%v limit %d: %v, want %v", asc, limit, got, want)
			}
		}
	}
}

func TestThreadListRootOfAndAdjacent(t *testing.T) {
	db, gdb := tlGroup(t)
	tlSeedThreads(t, gdb)

	for _, tc := range []struct {
		num   int64
		root  int64
		found bool
	}{{7, 2, true}, {2, 2, true}, {10, 3, true}, {99, 0, false}, {0, 0, false}} {
		root, found, err := db.GetThreadRootOf(gdb, tc.num)
		if err != nil || root != tc.root || found != tc.found {
			t.Errorf("GetThreadRootOf(%d) = %d %v %v, want %d %v", tc.num, root, found, err, tc.root, tc.found)
		}
	}

	// Article 4 is hidden.
	for _, tc := range []struct{ num, prev, next int64 }{
		{5, 3, 6}, {4, 3, 5}, {3, 2, 5}, {1, 0, 2}, {10, 9, 0}, {50, 10, 0},
	} {
		prev, next, err := db.GetAdjacentArticleNums(gdb, tc.num)
		if err != nil || prev != tc.prev || next != tc.next {
			t.Errorf("GetAdjacentArticleNums(%d) = %d %d %v, want %d %d", tc.num, prev, next, err, tc.prev, tc.next)
		}
	}
}

// TestThreadListBuildTreeNoWrites builds a tree the way the reader does (child list, batched
// overviews, BuildThreadTreeFromOverviews) and checks that nothing was cached on disk.
func TestThreadListBuildTreeNoWrites(t *testing.T) {
	db, gdb := tlGroup(t)
	tlSeedThreads(t, gdb)
	lists, err := db.GetThreadChildLists(gdb, []int64{3}, 0)
	if err != nil || lists[3] == nil {
		t.Fatalf("child lists: %v %v", lists, err)
	}
	ovs, err := db.GetOverviewsByArticleNums(gdb, append([]int64{3}, lists[3].Children...))
	if err != nil {
		t.Fatal(err)
	}
	tree, err := BuildThreadTreeFromOverviews(3, ovs)
	if err != nil {
		t.Fatal(err)
	}
	if tree.TotalNodes != 4 || len(tree.RootNode.Children) != 3 || tree.RootNode.Children[0].ArticleNum != 8 {
		t.Errorf("tree: %d nodes, root children %d", tree.TotalNodes, len(tree.RootNode.Children))
	}
	for _, table := range []string{"cached_trees", "tree_stats"} {
		var n int
		if err := RetryableQueryRowScan(gdb.DB, "SELECT COUNT(*) FROM "+table, nil, &n); err != nil || n != 0 {
			t.Errorf("%s: %d rows %v, want 0 (no writes during reads)", table, n, err)
		}
	}
	delete(ovs, 3)
	if _, err := BuildThreadTreeFromOverviews(3, ovs); !errors.Is(err, ErrArticleNotFound) {
		t.Errorf("missing root: err %v, want ErrArticleNotFound", err)
	}
}

// tlFullScan reports a plan step that scans a table without an index.
func tlFullScan(plan string) bool {
	for _, step := range strings.Split(plan, " | ") {
		if strings.HasPrefix(step, "SCAN ") && !strings.Contains(step, " USING ") && step != "SCAN CONSTANT ROW" {
			return true
		}
	}
	return false
}

// TestThreadListQueryPlans: every thread list query runs on its index, without a sort step
// (a temp B-tree would read the whole group before the LIMIT applies) and without full scans.
// The queries are built by the same functions the code runs.
func TestThreadListQueryPlans(t *testing.T) {
	_, gdb := tlGroup(t)
	tlSeedThreads(t, gdb)
	d := "2026-10-01 00:00:00"
	for _, tc := range []struct {
		name  string
		q     string
		args  []interface{}
		wants []string
	}{
		{"roots activity desc", threadRootsQuery(ThreadSortActivity, true), []interface{}{50, 0}, []string{"idx_thread_cache_last_activity", "INTEGER PRIMARY KEY"}},
		{"roots activity asc", threadRootsQuery(ThreadSortActivity, false), []interface{}{50, 0}, []string{"idx_thread_cache_last_activity", "INTEGER PRIMARY KEY"}},
		{"roots replies desc", threadRootsQuery(ThreadSortReplies, true), []interface{}{50, 0}, []string{"idx_thread_cache_message_count", "INTEGER PRIMARY KEY"}},
		{"roots replies asc", threadRootsQuery(ThreadSortReplies, false), []interface{}{50, 0}, []string{"idx_thread_cache_message_count", "INTEGER PRIMARY KEY"}},
		{"child lists", threadChildListsQuery(3), []interface{}{100, 100, 1, 2, 3}, []string{"INTEGER PRIMARY KEY"}},
		{"overviews by nums", overviewsByNumsQuery(3), []interface{}{1, 2, 3}, []string{"INTEGER PRIMARY KEY"}},
		{"date desc first", datePageQuery(false, false, false), []interface{}{101}, []string{"idx_articles_hide_date"}},
		{"date asc first", datePageQuery(true, false, false), []interface{}{101}, []string{"idx_articles_hide_date"}},
		{"date desc cursor", datePageQuery(false, false, true), []interface{}{d, d, 5, 101}, []string{"idx_articles_hide_date"}},
		{"date asc cursor", datePageQuery(true, false, true), []interface{}{d, d, 5, 101}, []string{"idx_articles_hide_date"}},
		{"date null desc first", datePageQuery(false, true, false), []interface{}{101}, []string{"idx_articles_hide_date"}},
		{"date null asc first", datePageQuery(true, true, false), []interface{}{101}, []string{"idx_articles_hide_date"}},
		{"date null desc cursor", datePageQuery(false, true, true), []interface{}{5, 101}, []string{"idx_articles_hide_date"}},
		{"date null asc cursor", datePageQuery(true, true, true), []interface{}{5, 101}, []string{"idx_articles_hide_date"}},
		{"thread root of", query_threadRootOf, []interface{}{7}, []string{"idx_threads_child"}},
		{"adjacent", query_adjacentArticleNums, []interface{}{5, 5}, nil},
	} {
		plan := w2DBPerfPlan(t, gdb.DB, tc.q, tc.args...)
		t.Logf("%s: %s", tc.name, plan)
		for _, w := range tc.wants {
			if !strings.Contains(plan, w) {
				t.Errorf("%s: plan %q does not use %s", tc.name, plan, w)
			}
		}
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s: plan %q sorts in a temp B-tree", tc.name, plan)
		}
		if tlFullScan(plan) {
			t.Errorf("%s: plan %q has a full scan", tc.name, plan)
		}
	}
}
