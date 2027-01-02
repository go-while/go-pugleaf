package main

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/history"
)

func rr5SetCount(t *testing.T, db *database.Database, group string, n int) {
	t.Helper()
	if _, err := database.RetryableExec(db.GetMainDB(), "UPDATE newsgroups SET message_count = ? WHERE name = ?", n, group); err != nil {
		t.Fatal(err)
	}
}

// TestRRTrimV2KeepsUnexpectedlyEmptyGroup: a group DB without articles whose main DB row counts
// some keeps its history refs; with a count of 0 the group is really empty and they go
func TestRRTrimV2KeepsUnexpectedlyEmptyGroup(t *testing.T) {
	db := xrefTestDB(t)
	id := xrefTestGroup(t, db, "rr5.empty", nil)
	hd := filepath.Join(db.GetDataDir(), "history")
	xrefTestHistory(t, hd)
	writeHistoryRow(t, hd, "<rr5@test>", strconv.FormatInt(id, 10)+":4")
	for _, tc := range []struct{ count, removed, skipped int }{{3, 0, 1}, {0, 1, 0}} {
		rr5SetCount(t, db, "rr5.empty", tc.count)
		rec := &recordingHistory{}
		ts := runTrim(context.Background(), db, rec, db.GetDataDir(), hd, false)
		if ts.Errors != 0 || len(rec.removes) != tc.removed || ts.GroupsSkipped != int64(tc.skipped) {
			t.Errorf("message_count %d: removes %v, stats %+v; want %d removed, %d skipped", tc.count, rec.removes, *ts, tc.removed, tc.skipped)
		}
	}
}

// TestRRTrimV3KeepsUnexpectedlyEmptyGroup: the same on a v3 index
func TestRRTrimV3KeepsUnexpectedlyEmptyGroup(t *testing.T) {
	fx := newV3TrimFixture(t)
	gdb, err := fx.db.GetGroupDB("v3t.c")
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.RetryableExec(gdb.DB, "DELETE FROM articles")
	gdb.Return()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		count   int
		skipped int64 // with the two groups of the fixture without a usable group DB file
		want    map[string][]history.Location
	}{
		{2, 3, map[string][]history.Location{"<c1@t>": locs(loc(fx.c, 1)), "<cgone@t>": locs(loc(fx.c, 9))}},
		{0, 2, map[string][]history.Location{"<c1@t>": nil, "<cgone@t>": nil}},
	} {
		rr5SetCount(t, fx.db, "v3t.c", tc.count)
		h := v3mHistory(t, fx.hd)
		o := fx.opts(false)
		o.Force = true // the fixture also has a group that is gone from the main DB
		st, err := runV3Trim(context.Background(), o, fx.db, h)
		if err != nil || st.Errors != 0 || st.GroupsSkipped != tc.skipped {
			t.Fatalf("message_count %d: err %v, stats %+v; want %d groups skipped", tc.count, err, *st, tc.skipped)
		}
		v3mClose(t, h)
		v3mCheck(t, v3mLookup(t, fx.hd, "<c1@t>", "<cgone@t>"), tc.want)
	}
}
