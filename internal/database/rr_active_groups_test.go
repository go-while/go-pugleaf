package database

import (
	"strings"
	"testing"
)

// TestRRTopGroupsActiveOnly: the largest groups of the public statistics page are active ones.
func TestRRTopGroupsActiveOnly(t *testing.T) {
	db := w0DB(t)
	active, inactive := fuQueriesGroup(t, true), fuQueriesGroup(t, false)
	for i, name := range []string{active, inactive} {
		if _, err := RetryableExec(db.GetMainDB(), "UPDATE newsgroups SET message_count = ? WHERE name = ?", int64(1)<<40+int64(i), name); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = RetryableExec(db.GetMainDB(), "DELETE FROM newsgroups WHERE name = ?", name) })
	}
	groups, err := db.GetTopGroupsByMessageCount(1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("GetTopGroupsByMessageCount(1) = %d groups, %v", len(groups), err)
	}
	if groups[0].Name != active {
		t.Errorf("largest group is %s, want the active %s and not the larger inactive %s", groups[0].Name, active, inactive)
	}
}

// TestRRTreeFollowsActive: the cached hierarchy tree lists a group that was switched on and
// drops one that was switched off, one by one and in bulk.
func TestRRTreeFollowsActive(t *testing.T) {
	adfOptHierSkipLowEUID(t)
	db := w0DB(t)
	top := strings.ReplaceAll(w0Name("rrtree"), ".", "")
	hcntCleanup(t, db, top)
	a, b, c := top+".a", top+".b", top+".c"
	for leaf, active := range map[string]bool{"a": true, "b": false, "c": true} {
		if err := db.InsertNewsgroup(hcntGroup(top, leaf, 5, active)); err != nil {
			t.Fatal(err)
		}
	}
	bulk := func(active bool, names ...string) error {
		_, err := db.BulkUpdateNewsgroupActive(names, active)
		return err
	}
	for _, step := range []struct {
		what string
		do   func() error
		want []string
	}{
		{"at first", func() error { return nil }, []string{a, c}},
		{"b on", func() error { return db.UpdateNewsgroupActive(b, true) }, []string{a, b, c}},
		{"a off", func() error { return db.UpdateNewsgroupActive(a, false) }, []string{b, c}},
		{"b and c off", func() error { return bulk(false, b, c) }, nil},
		{"a and b on", func() error { return bulk(true, a, b) }, []string{a, b}},
	} {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.what, err)
		}
		groups, _, err := db.GetDirectGroupsAtLevel(top, "name", 1, 10)
		if err != nil {
			t.Fatalf("%s: %v", step.what, err)
		}
		var got []string
		for _, g := range groups {
			got = append(got, g.Name)
		}
		if strings.Join(got, " ") != strings.Join(step.want, " ") {
			t.Errorf("%s: the tree lists %v, want %v", step.what, got, step.want)
		}
	}
}
