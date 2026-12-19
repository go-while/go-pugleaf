package database

import (
	"errors"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

// TestCopyXrefModeEnable (docs/copy-xref-mode.md): the bit is off on a fresh main DB, is set
// with 0 newsgroups, a second call keeps it on (also once a newsgroup exists), and nothing
// clears it; on a main DB with a newsgroup it is refused and stays off.
func TestCopyXrefModeEnable(t *testing.T) {
	fresh := lo1DBFreshMain(t)
	fresh.ConfigCache = NewConfigCache(fresh)
	on, err := fresh.IsCopyXrefMode()
	if err != nil || on {
		t.Fatalf("fresh DB: IsCopyXrefMode = %v, %v; want off", on, err)
	}
	// a cached read before the change must not hide it afterwards
	if v, err := fresh.GetConfigValue(CFG_KEY_COPYXREFMODE); err != nil || v != "" {
		t.Fatalf("fresh DB: cached %s = %q, %v; want empty", CFG_KEY_COPYXREFMODE, v, err)
	}
	if err := fresh.EnableCopyXrefMode(); err != nil {
		t.Fatalf("EnableCopyXrefMode with 0 newsgroups: %v", err)
	}
	if on, err := fresh.IsCopyXrefMode(); err != nil || !on {
		t.Fatalf("after enable: IsCopyXrefMode = %v, %v; want on", on, err)
	}
	if v, err := fresh.GetConfigValue(CFG_KEY_COPYXREFMODE); err != nil || v != "true" {
		t.Errorf("after enable: cached %s = %q, %v; want \"true\"", CFG_KEY_COPYXREFMODE, v, err)
	}
	if err := fresh.EnableCopyXrefMode(); err != nil {
		t.Fatalf("second EnableCopyXrefMode: %v", err)
	}
	if err := fresh.InsertNewsgroup(&models.Newsgroup{Name: "cx.enable.group", Active: true, Status: "y", LowWater: 1}); err != nil {
		t.Fatalf("InsertNewsgroup: %v", err)
	}
	if err := fresh.EnableCopyXrefMode(); err != nil {
		t.Fatalf("EnableCopyXrefMode with the mode on and a newsgroup: %v, want nil", err)
	}
	if on, err := fresh.IsCopyXrefMode(); err != nil || !on {
		t.Fatalf("after the second calls: IsCopyXrefMode = %v, %v; want on", on, err)
	}

	used := lo1DBFreshMain(t)
	if err := used.InsertNewsgroup(&models.Newsgroup{Name: "cx.refuse.group", Active: true, Status: "y", LowWater: 1}); err != nil {
		t.Fatalf("InsertNewsgroup: %v", err)
	}
	if err := used.EnableCopyXrefMode(); !errors.Is(err, ErrCopyXrefModeNotFresh) {
		t.Fatalf("EnableCopyXrefMode with a newsgroup = %v, want ErrCopyXrefModeNotFresh", err)
	}
	if on, err := used.IsCopyXrefMode(); err != nil || on {
		t.Fatalf("after the refusal: IsCopyXrefMode = %v, %v; want off", on, err)
	}
}
