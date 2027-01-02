package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history"
)

// stagedHistory records the adds; committed says whether the writer has committed them all
// (false: every add is still pending). onAdd runs after each add.
type stagedHistory struct {
	recordingHistory
	n         int64
	committed bool
	onAdd     func(messageID string)
}

func (s *stagedHistory) AddArticleAt(messageID string, groupID, articleNum int64) {
	s.recordingHistory.AddArticleAt(messageID, groupID, articleNum)
	s.n++
	if s.onAdd != nil {
		s.onAdd(messageID)
	}
}

func (s *stagedHistory) GetStats() history.HistoryStats {
	st := history.HistoryStats{TotalAdds: s.n}
	if !s.committed {
		st.Pending = s.n
	}
	return st
}

// TestRebuildProgressMarksOnlyCommittedGroups: the resume marker names the last group whose
// history adds are committed, and never a group after one that failed. The run is cancelled
// during the last group, so the marker stays for the next run.
func TestRebuildProgressMarksOnlyCommittedGroups(t *testing.T) {
	for _, tc := range []struct {
		name      string
		committed bool
		failB     bool
		want      string // "" = no marker
	}{
		{name: "committed", committed: true, want: "hr.c"},
		{name: "pending", committed: false, want: ""},
		{name: "failed-group", committed: true, failB: true, want: "hr.a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := xrefTestDB(t)
			xrefTestGroup(t, db, "hr.a", map[int64]string{1: "<a1@hr.test>"})
			xrefTestGroup(t, db, "hr.b", map[int64]string{1: "<b1@hr.test>"})
			xrefTestGroup(t, db, "hr.c", map[int64]string{1: "<c1@hr.test>"})
			if tc.failB {
				gdb, err := db.GetGroupDB("hr.b")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := gdb.DB.Exec(`ALTER TABLE articles RENAME TO fixture_articles`); err != nil {
					gdb.Return()
					t.Fatal(err)
				}
				gdb.Return()
			}
			historyDir := filepath.Join(db.GetDataDir(), "history")
			if err := os.MkdirAll(historyDir, 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := &stagedHistory{committed: tc.committed, onAdd: func(mid string) {
				if mid == "<c1@hr.test>" {
					cancel() // the run stops after the last group: the marker is kept
				}
			}}
			runGroups(ctx, db, h, db.GetDataDir(), historyDir, 10, 100000, false, false, false)
			got, err := readRebuildProgress(historyDir)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("resume marker = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRebuildProgressIgnoresLegacyMarker: rebuild.progress was written by an older rebuild,
// which moved it past a group that failed, and it holds any group name (also one like
// "committed hr.a"); a resumed run removes it unread and starts with the first group. The
// marker of this version is honoured.
func TestRebuildProgressIgnoresLegacyMarker(t *testing.T) {
	db := xrefTestDB(t)
	xrefTestGroup(t, db, "hr.a", map[int64]string{1: "<a1@hr.test>"})
	xrefTestGroup(t, db, "hr.b", map[int64]string{1: "<b1@hr.test>"})
	historyDir := filepath.Join(db.GetDataDir(), "history")
	if err := os.MkdirAll(historyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	added := func(h *stagedHistory, mid string) bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, c := range h.adds {
			if c.messageID == mid {
				return true
			}
		}
		return false
	}

	// the old marker: the bare name of the last group done, here one that looks like a tag
	legacy := filepath.Join(historyDir, "rebuild.progress")
	if err := os.WriteFile(legacy, []byte("committed hr.a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := &stagedHistory{committed: true}
	runGroups(context.Background(), db, h, db.GetDataDir(), historyDir, 10, 100000, false, false, false)
	if !added(h, "<a1@hr.test>") || !added(h, "<b1@hr.test>") {
		t.Fatalf("legacy marker: adds %v, want both groups again", h.adds)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy marker still there after the run: %v", err)
	}

	if err := writeRebuildProgress(historyDir, "hr.a"); err != nil {
		t.Fatal(err)
	}
	h = &stagedHistory{committed: true}
	runGroups(context.Background(), db, h, db.GetDataDir(), historyDir, 10, 100000, false, false, false)
	if added(h, "<a1@hr.test>") || !added(h, "<b1@hr.test>") {
		t.Fatalf("current marker after hr.a: adds %v, want only hr.b", h.adds)
	}
}
