package main

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
)

func TestMaintenanceImportWriteFailure(t *testing.T) {
	adfOptWebSkipDB(t)
	adfOptWebResetFlags(t)
	db := adfWebCmdDB.GetMainDB()
	// Fail just the active-file insert. A descriptions pass would otherwise
	// create the same group with a different status.
	if _, err := database.RetryableExec(db, `CREATE TRIGGER fail_active_import BEFORE INSERT ON newsgroups
		WHEN NEW.name = 'maint.import' AND NEW.status = 'm'
		BEGIN SELECT RAISE(ABORT, 'insert failed'); END`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := database.RetryableExec(db, "DROP TRIGGER fail_active_import"); err != nil {
			t.Error(err)
		}
	})
	importActiveFile = adfWebCmdWriteFile(t, "maint.import 0 1 m\n")
	importDescFile = adfWebCmdWriteFile(t, "maint.import\tDescription\n")
	importCreateMissing = true
	if code := runMaintenance(adfWebCmdDB); code != 1 {
		t.Errorf("failed active insert returned %d, want 1", code)
	}
	if _, err := adfWebCmdDB.MainDBGetNewsgroup("maint.import"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("expected no group after failed insert, got %v", err)
	}
}

func TestMaintenanceExport(t *testing.T) {
	adfOptWebSkipDB(t)
	const group = "maint.export"
	adfOptWebGroup(t, group, true)
	db := adfWebCmdDB.GetMainDB()
	setMarks := func(high any) {
		t.Helper()
		if _, err := database.RetryableExec(db, "UPDATE newsgroups SET high_water = ?, low_water = NULL WHERE name = ?", high, group); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		if _, err := database.RetryableExec(db, "DELETE FROM newsgroups WHERE name = ?", group); err != nil {
			t.Error(err)
		}
	})
	out := adfWebCmdWriteFile(t, "previous\n")
	setMarks("unreadable")
	if err := writeActiveFileFromDB(adfWebCmdDB, out, true); err == nil {
		t.Error("export skipped a row and reported success")
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "previous\n" {
		t.Errorf("failed export replaced previous output, read error %v", err)
	}
	setMarks(nil)
	if err := writeActiveFileFromDB(adfWebCmdDB, out, true); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(out); err != nil || !strings.Contains(string(b), group+" 0 1 y\n") {
		t.Errorf("group with unset watermarks missing, read error %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(out)); err != nil || len(entries) != 1 {
		t.Errorf("expected only the output file, got %v, %v", entries, err)
	}
}

func TestMaintenanceExportReadOnly(t *testing.T) {
	adfOptWebSkipDB(t)
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permissions")
	}
	out := adfWebCmdWriteFile(t, "previous\n")
	if err := os.Chmod(out, 0400); err != nil {
		t.Fatal(err)
	}
	if err := writeActiveFileFromDB(adfWebCmdDB, out, true); !errors.Is(err, os.ErrPermission) {
		t.Errorf("expected permission error, got %v", err)
	}
	if b, err := os.ReadFile(out); err != nil || string(b) != "previous\n" {
		t.Errorf("read-only export was replaced, read error %v", err)
	}
}

func TestMaintenanceExpiryMissingGroup(t *testing.T) {
	adfOptWebSkipDB(t)
	adfOptWebResetFlags(t)
	adfOptWebGroup(t, "maint.expiry", true)
	updateNewsgroupsExpiryFile = adfWebCmdWriteFile(t, "maint.absent:10d\nmaint.expiry:30d\n")
	if code := runMaintenance(adfWebCmdDB); code != 1 {
		t.Errorf("missing group returned %d, want 1", code)
	}
	if g, err := adfWebCmdDB.MainDBGetNewsgroup("maint.expiry"); err != nil || g.ExpiryDays != 30 {
		t.Errorf("valid row after missing group was not applied: %v, %v", g, err)
	}
}

func TestMaintenanceActivityUnsetDate(t *testing.T) {
	adfOptWebSkipDB(t)
	group := "maint.activity." + strings.ToLower(rand.Text())
	adfOptWebGroup(t, group, true)
	db := adfWebCmdDB.GetMainDB()
	if _, err := database.RetryableExec(db, "UPDATE newsgroups SET updated_at = NULL, message_count = 1 WHERE name = ?", group); err != nil {
		t.Fatal(err)
	}
	rr10Article(t, group, 1, 0, -time.Hour)
	if err := updateNewsgroupLastActivity(adfWebCmdDB, 1); err != nil {
		t.Fatal(err)
	}
	var set bool
	if err := database.RetryableQueryRowScan(db, "SELECT updated_at IS NOT NULL FROM newsgroups WHERE name = ?", []any{group}, &set); err != nil || !set {
		t.Errorf("activity timestamp still unset: %v", err)
	}
}
