package database

import (
	"testing"
	"time"
)

// DeleteNewsgroup (recover-db -merge-case-variants) removes every progress.db row of one
// group name: progress, fetch_retries and fetch_stalls, and nothing of another spelling.
func TestProgressDeleteNewsgroup(t *testing.T) {
	p, err := NewProgressDB(t.TempDir())
	if err != nil {
		t.Fatalf("NewProgressDB: %v", err)
	}
	defer func() {
		if err := p.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	now := time.Unix(1700000000, 0)
	for _, group := range []string{"NET.general", "net.general"} {
		if err := p.UpdateProgress("prov", group, 10); err != nil {
			t.Fatalf("UpdateProgress %s: %v", group, err)
		}
		if err := p.RecordFetchFailures("prov", group, map[string]string{"<m1@x>": "timeout", "<m2@x>": "timeout"}); err != nil {
			t.Fatalf("RecordFetchFailures %s: %v", group, err)
		}
		if _, err := p.RecordFetchStall("prov", group, 5, now); err != nil {
			t.Fatalf("RecordFetchStall %s: %v", group, err)
		}
	}
	count := func(table, group string) int {
		t.Helper()
		var n int
		if err := p.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE newsgroup_name = ?`, group).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	if got := count("fetch_retries", "NET.general"); got != 2 {
		t.Fatalf("fixture: %d fetch_retries rows, want 2", got)
	}

	n, err := p.DeleteNewsgroup("NET.general")
	if err != nil {
		t.Fatalf("DeleteNewsgroup: %v", err)
	}
	if n != 4 {
		t.Fatalf("DeleteNewsgroup removed %d rows, want 4 (1 progress, 2 retries, 1 stall)", n)
	}
	for _, table := range []string{"progress", "fetch_retries", "fetch_stalls"} {
		if got := count(table, "NET.general"); got != 0 {
			t.Fatalf("%s keeps %d rows of NET.general", table, got)
		}
	}
	if got := []int{count("progress", "net.general"), count("fetch_retries", "net.general"), count("fetch_stalls", "net.general")}; got[0] != 1 || got[1] != 2 || got[2] != 1 {
		t.Fatalf("rows of net.general (progress, retries, stalls) = %v, want [1 2 1]", got)
	}
	if n, err := p.DeleteNewsgroup("NET.general"); err != nil || n != 0 {
		t.Fatalf("second DeleteNewsgroup = %d, %v; want 0", n, err)
	}
}
