package database

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
)

// A fresh database has no size limit on any default provider: the fetcher skips every
// article over a provider's limit for good, so a limit must be the admin's own choice.
func TestRRProviderPresetsNoSizeLimit(t *testing.T) {
	db := w0DB(t)
	for _, def := range config.DefaultProviders {
		if def.MaxArtSize != 0 {
			t.Errorf("default provider %q: MaxArtSize %d, want 0", def.Name, def.MaxArtSize)
		}
		p, err := db.GetProviderByName(def.Name)
		if err != nil || p == nil {
			t.Errorf("default provider %q missing: %v", def.Name, err)
			continue
		}
		if p.MaxArtSize != 0 {
			t.Errorf("provider %q in a fresh database: max_art_size %d, want 0", def.Name, p.MaxArtSize)
		}
	}
}

// Migration 0045 resets the old preset 32768 to 0 on a database from before it and leaves
// every other value alone.
func TestRRProviderSizeLimitMigration0045(t *testing.T) {
	shared := w0DB(t)
	mainDB, err := sql.Open(driverNameMain, filepath.Join(t.TempDir(), "main.sq3"))
	if err != nil {
		t.Fatal(err)
	}
	defer mainDB.Close()
	old := &Database{mainDB: mainDB, dbconfig: shared.dbconfig}
	if err := old.migrateMainDB(); err != nil {
		t.Fatalf("main migrations: %v", err)
	}
	if _, err := mainDB.Exec(`DELETE FROM schema_migrations WHERE filename = '0045_main_providers_max_art_size_reset.sql'`); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		name      string
		old, want int
	}{{"rr7.old", 32768, 0}, {"rr7.new", 262144, 262144}, {"rr7.own", 131072, 131072}, {"rr7.none", 0, 0}}
	for _, r := range rows {
		if _, err := mainDB.Exec(`INSERT INTO providers (name, grp, host, port, ssl, username, password, max_conns, enabled, priority, max_art_size) VALUES (?, 'x', 'news.example.invalid', 119, 0, '', '', 2, 1, 1, ?)`, r.name, r.old); err != nil {
			t.Fatalf("insert %s: %v", r.name, err)
		}
	}
	if err := old.migrateMainDB(); err != nil {
		t.Fatalf("migration 0045 on an existing DB: %v", err)
	}
	for _, r := range rows {
		var got int
		if err := mainDB.QueryRow(`SELECT max_art_size FROM providers WHERE name = ?`, r.name).Scan(&got); err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		if got != r.want {
			t.Errorf("%s: max_art_size %d after the migration, want %d", r.name, got, r.want)
		}
	}
}
