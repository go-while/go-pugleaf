package database

import (
	"errors"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

// copyXrefGroup adds an empty newsgroup to db; counter ("message_count" or "last_article")
// set to 1 marks it as holding articles ("" leaves it empty).
func copyXrefGroup(t *testing.T, db *Database, name, counter string) {
	t.Helper()
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: true, Status: "y", LowWater: 1}); err != nil {
		t.Fatalf("InsertNewsgroup %s: %v", name, err)
	}
	if counter != "" {
		if _, err := RetryableExec(db.mainDB, "UPDATE newsgroups SET "+counter+" = 1 WHERE name = ?", name); err != nil {
			t.Fatalf("set %s of %s: %v", counter, name, err)
		}
	}
}

// TestCopyXrefModeEnable (docs/copy-xref-mode.md): the bit is off on a fresh main DB and is
// set with 0 newsgroups and with only empty newsgroups; a second call keeps it on (also once
// a group holds articles) and nothing clears it. While a newsgroup holds articles (by
// message_count or by last_article) it is refused and stays off; CopyXrefModeAllowed gives
// the same answer.
func TestCopyXrefModeEnable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		groups  map[string]string // newsgroup name -> counter set to 1 ("" = empty group)
		allowed bool
	}{
		{name: "no groups", allowed: true},
		{name: "empty groups", groups: map[string]string{"cx.empty.a": "", "cx.empty.b": ""}, allowed: true},
		{name: "message_count", groups: map[string]string{"cx.empty.a": "", "cx.used.count": "message_count"}},
		{name: "last_article", groups: map[string]string{"cx.used.last": "last_article"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := lo1DBFreshMain(t)
			db.ConfigCache = NewConfigCache(db)
			for name, counter := range tc.groups {
				copyXrefGroup(t, db, name, counter)
			}
			if on, err := db.IsCopyXrefMode(); err != nil || on {
				t.Fatalf("IsCopyXrefMode = %v, %v before enabling; want off", on, err)
			}
			if ok, err := db.CopyXrefModeAllowed(); err != nil || ok != tc.allowed {
				t.Fatalf("CopyXrefModeAllowed = %v, %v; want %v", ok, err, tc.allowed)
			}
			// a cached read before the change must not hide it afterwards
			if v, err := db.GetConfigValue(CFG_KEY_COPYXREFMODE); err != nil || v != "" {
				t.Fatalf("cached %s = %q, %v; want empty", CFG_KEY_COPYXREFMODE, v, err)
			}
			err := db.EnableCopyXrefMode()
			if !tc.allowed {
				if !errors.Is(err, ErrCopyXrefModeNotFresh) {
					t.Fatalf("EnableCopyXrefMode = %v, want ErrCopyXrefModeNotFresh", err)
				}
				if on, err := db.IsCopyXrefMode(); err != nil || on {
					t.Fatalf("IsCopyXrefMode = %v, %v after the refusal; want off", on, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("EnableCopyXrefMode: %v", err)
			}
			if on, err := db.IsCopyXrefMode(); err != nil || !on {
				t.Fatalf("IsCopyXrefMode = %v, %v after enabling; want on", on, err)
			}
			if v, err := db.GetConfigValue(CFG_KEY_COPYXREFMODE); err != nil || v != "true" {
				t.Errorf("cached %s = %q, %v after enabling; want \"true\"", CFG_KEY_COPYXREFMODE, v, err)
			}
			if err := db.EnableCopyXrefMode(); err != nil {
				t.Fatalf("second EnableCopyXrefMode: %v", err)
			}
			copyXrefGroup(t, db, "cx.later.used", "message_count")
			if err := db.EnableCopyXrefMode(); err != nil {
				t.Fatalf("EnableCopyXrefMode with the mode on and a group with articles: %v, want nil", err)
			}
			if on, err := db.IsCopyXrefMode(); err != nil || !on {
				t.Fatalf("IsCopyXrefMode = %v, %v after the later calls; want on", on, err)
			}
		})
	}
}
