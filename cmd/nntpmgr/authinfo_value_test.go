package main

// issues.md #24; the database lives below t.TempDir(), never ./data.

import (
	"path/filepath"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

func openTestDB(t *testing.T) *database.Database {
	t.Helper() // run as a user with euid >= 1000: OpenDatabase refuses root
	dir := t.TempDir()
	database.NO_CACHE_BOOT = true
	cfg := database.DefaultDBConfig()
	cfg.DataDir = dir
	cfg.BackupDir = filepath.Join(dir, "backups")
	db, err := database.OpenDatabase(cfg)
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	t.Cleanup(func() {
		close(db.StopChan)
		db.WG.Wait()
		if err := db.Shutdown(); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	return db
}

func TestAuthinfoValuesRefused(t *testing.T) {
	db := openTestDB(t)
	const user, pass = "reader0001", "old pass 1234" // inner spaces are fine
	if err := createNNTPUser(db, user, pass, false, 1, false); err != nil {
		t.Fatalf("create with inner spaces: %v", err)
	}
	for _, bad := range []string{" newpass1234", "\tnewpass1234", "newpass1234 "} {
		if err := setNNTPUserPassword(db, user, bad, false); err == nil {
			t.Errorf("setpassword %q accepted", bad)
		}
		if _, err := db.VerifyNNTPUserPassword(user, pass); err != nil {
			t.Fatalf("old login broken after refused reset %q: %v", bad, err)
		}
	}
	for _, c := range [][2]string{{" reader0002", pass}, {"reader0003\t", pass}, {"reader0004", " goodpass1234"}} {
		if err := createNNTPUser(db, c[0], c[1], false, 1, false); err == nil {
			t.Errorf("create %q/%q accepted", c[0], c[1])
		}
	}
}
