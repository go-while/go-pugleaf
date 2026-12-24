package database

// Tests of BulkUpdateNewsgroupSettings (plan admin-bulk-group-settings): one UPDATE in one
// transaction that writes only the given columns of only the named newsgroups.

import (
	"strings"
	"testing"
)

// bgsRow is the part of a newsgroups row the bulk settings may touch, plus columns they must not.
type bgsRow struct {
	ExpiryDays  int
	MaxArticles int
	MaxArtSize  int
	Status      string
	Active      bool
	Description string
}

// bgsBaseline is what bgsGroup writes into every new row.
var bgsBaseline = bgsRow{ExpiryDays: 7, MaxArticles: 100, MaxArtSize: 5000, Status: "y", Active: true, Description: "bgs"}

// bgsGroup inserts a newsgroup with the bgsBaseline values and returns its name.
func bgsGroup(t *testing.T) string {
	t.Helper()
	name := w0Name("bgsgrp")
	if _, err := RetryableExec(w0DB(t).GetMainDB(),
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, expiry_days, max_articles, max_art_size, status, hierarchy) VALUES (?, ?, 0, 0, ?, ?, ?, ?, ?, ?)",
		name, bgsBaseline.Description, bgsBaseline.Active, bgsBaseline.ExpiryDays, bgsBaseline.MaxArticles,
		bgsBaseline.MaxArtSize, bgsBaseline.Status, ExtractHierarchyFromGroupName(name)); err != nil {
		t.Fatalf("insert newsgroup %s: %v", name, err)
	}
	return name
}

// bgsRead returns the row of name.
func bgsRead(t *testing.T, name string) bgsRow {
	t.Helper()
	var r bgsRow
	if err := RetryableQueryRowScan(w0DB(t).GetMainDB(),
		"SELECT expiry_days, max_articles, max_art_size, status, active, description FROM newsgroups WHERE name = ?",
		[]interface{}{name}, &r.ExpiryDays, &r.MaxArticles, &r.MaxArtSize, &r.Status, &r.Active, &r.Description); err != nil {
		t.Fatalf("read newsgroup %s: %v", name, err)
	}
	return r
}

func bgsInt(v int) *int       { return &v }
func bgsStr(v string) *string { return &v }

// bgsExpect fails unless every named row has exactly want.
func bgsExpect(t *testing.T, what string, want bgsRow, names ...string) {
	t.Helper()
	for _, name := range names {
		if got := bgsRead(t, name); got != want {
			t.Errorf("%s: %s = %+v, want %+v", what, name, got, want)
		}
	}
}

// TestBulkUpdateNewsgroupSettingsColumns: each setting alone and all together write only their
// columns of only the named rows; an unnamed row keeps everything.
func TestBulkUpdateNewsgroupSettingsColumns(t *testing.T) {
	db := w0DB(t)
	cases := []struct {
		name  string
		s     NewsgroupBulkSettings
		apply func(*bgsRow)
	}{
		{"expiry", NewsgroupBulkSettings{ExpiryDays: bgsInt(30)}, func(r *bgsRow) { r.ExpiryDays = 30 }},
		{"max articles", NewsgroupBulkSettings{MaxArticles: bgsInt(0)}, func(r *bgsRow) { r.MaxArticles = 0 }},
		{"status", NewsgroupBulkSettings{Status: bgsStr("m")}, func(r *bgsRow) { r.Status = "m" }},
		{"max art size", NewsgroupBulkSettings{MaxArtSize: bgsInt(65536)}, func(r *bgsRow) { r.MaxArtSize = 65536 }},
		{"all", NewsgroupBulkSettings{ExpiryDays: bgsInt(1), MaxArticles: bgsInt(2), Status: bgsStr("n"), MaxArtSize: bgsInt(3)},
			func(r *bgsRow) { r.ExpiryDays, r.MaxArticles, r.Status, r.MaxArtSize = 1, 2, "n", 3 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b, other := bgsGroup(t), bgsGroup(t), bgsGroup(t)
			n, err := db.BulkUpdateNewsgroupSettings([]string{a, b}, tc.s)
			if err != nil {
				t.Fatalf("BulkUpdateNewsgroupSettings: %v", err)
			}
			if n != 2 {
				t.Errorf("BulkUpdateNewsgroupSettings = %d, want 2", n)
			}
			want := bgsBaseline
			tc.apply(&want)
			bgsExpect(t, "named", want, a, b)
			bgsExpect(t, "not named", bgsBaseline, other)
		})
	}
}

// TestBulkUpdateNewsgroupSettingsNames: unknown names are not counted, duplicates count once,
// and hostile names are bound values that match nothing.
func TestBulkUpdateNewsgroupSettingsNames(t *testing.T) {
	db := w0DB(t)
	a, other := bgsGroup(t), bgsGroup(t)
	names := []string{a, a, w0Name("bgs.absent"), "x') OR 1=1; --", "' OR name LIKE '%", "%"}
	n, err := db.BulkUpdateNewsgroupSettings(names, NewsgroupBulkSettings{Status: bgsStr("n")})
	if err != nil {
		t.Fatalf("BulkUpdateNewsgroupSettings: %v", err)
	}
	if n != 1 {
		t.Errorf("BulkUpdateNewsgroupSettings = %d, want 1", n)
	}
	want := bgsBaseline
	want.Status = "n"
	bgsExpect(t, "named", want, a)
	bgsExpect(t, "not named", bgsBaseline, other)
}

// TestBulkUpdateNewsgroupSettingsNothing: no names is a no-op, no settings is an error, and
// neither touches a row.
func TestBulkUpdateNewsgroupSettingsNothing(t *testing.T) {
	db := w0DB(t)
	g := bgsGroup(t)
	if n, err := db.BulkUpdateNewsgroupSettings(nil, NewsgroupBulkSettings{ExpiryDays: bgsInt(9)}); n != 0 || err != nil {
		t.Errorf("no names: = %d, %v; want 0, nil", n, err)
	}
	n, err := db.BulkUpdateNewsgroupSettings([]string{g}, NewsgroupBulkSettings{})
	if err == nil || !strings.Contains(err.Error(), "no settings") || n != 0 {
		t.Errorf("no settings: = %d, %v; want 0 and a 'no settings' error", n, err)
	}
	bgsExpect(t, "untouched", bgsBaseline, g)
}
