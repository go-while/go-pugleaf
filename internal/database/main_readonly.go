package database

import (
	"database/sql"
	"fmt"
	"path/filepath"
)

// MainDBFile is the path of the main database below dataDir (the file initMainDB opens).
// recover-db -merge-case-variants opens it read-only for its dry run.
func MainDBFile(dataDir string) string {
	return filepath.Join(dataDir, "cfg", "pugleaf.sq3")
}

// PendingMainMigrations returns, in order, the file names of the main-database migrations
// that db has not applied. It only reads, so db may be a read-only connection: a database
// without a schema_migrations table has every main migration pending. recover-db's dry run
// uses it to stop instead of reading an old schema (OpenDatabase would migrate it).
func PendingMainMigrations(db *sql.DB) ([]string, error) {
	var hasTable bool
	if err := RetryableQueryRowScan(db,
		`SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'schema_migrations')`, nil, &hasTable); err != nil {
		return nil, err
	}
	applied := map[string]bool{}
	if hasTable {
		var err error
		if applied, err = getAppliedMigrations(db, string(MigrationTypeMain)); err != nil {
			return nil, err
		}
	}
	migrations, err := getMigrationFiles()
	if err != nil {
		return nil, fmt.Errorf("migration files: %w", err)
	}
	var pending []string
	for _, m := range migrations {
		if m.Type == MigrationTypeMain && !applied[m.FileName] {
			pending = append(pending, m.FileName)
		}
	}
	return pending, nil
}
