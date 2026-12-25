package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/history"
)

func rr5Exec(t *testing.T, path, query string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

// TestRRMigrateRefusesGroupsWithoutTheirArticles: without v2 files the migration refuses when the
// main DB counts articles for a group whose group DB is gone or empty; with a count of 0 it runs
func TestRRMigrateRefusesGroupsWithoutTheirArticles(t *testing.T) {
	for _, tc := range []struct {
		name         string
		unmounted    bool // all group DB files are gone, else one of them is empty
		fromGroupDBs bool
	}{
		{"history and group DBs not mounted", true, false},
		{"from group DBs, not mounted", true, true},
		{"from group DBs, one empty", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newV3Fixture(t, true)
			if tc.unmounted {
				if err := os.RemoveAll(filepath.Join(fx.dataDir, "db")); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(filepath.Join(fx.dataDir, "db"), 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				rr5Exec(t, groupDBFilePath(fx.dataDir, "v3mig.g05"), "DELETE FROM articles")
			}
			mainDB := filepath.Join(fx.dataDir, "cfg", "pugleaf.sq3")
			rr5Exec(t, mainDB, "UPDATE newsgroups SET message_count = 3 WHERE name = 'v3mig.g05'")
			o := fx.opts()
			o.FromGroupDBs = tc.fromGroupDBs
			if _, err := runV3Migrate(context.Background(), o); err == nil || !strings.Contains(err.Error(), "v3mig.g05") {
				t.Fatalf("err %v, want a refusal naming v3mig.g05", err)
			}
			for _, name := range []string{history.V3VersionFile, history.V3ManifestFile} {
				if _, err := os.Lstat(filepath.Join(fx.hd, name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refused run wrote %s (%v)", name, err)
				}
			}
			rr5Exec(t, mainDB, "UPDATE newsgroups SET message_count = 0")
			if st := v3Run(t, o); !st.Done {
				t.Fatalf("count 0: %+v", *st)
			}
		})
	}
}

// TestRRMigrateResumeRefusesMissingGroups: the same check for a run that goes on after an
// interruption, when the group DBs were not mounted again (after a reboot)
func TestRRMigrateResumeRefusesMissingGroups(t *testing.T) {
	fx := newV3Fixture(t, true)
	rr5Exec(t, filepath.Join(fx.dataDir, "cfg", "pugleaf.sq3"), "UPDATE newsgroups SET message_count = 3 WHERE name = 'v3mig.g05'")
	o := fx.opts()
	o.FromGroupDBs, o.crashAt = true, "pass1"
	if _, err := runV3Migrate(context.Background(), o); !errors.Is(err, errV3SimulatedCrash) {
		t.Fatalf("crash run: %v", err)
	}
	db := filepath.Join(fx.dataDir, "db")
	if err := os.Rename(db, db+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(db, 0o755); err != nil {
		t.Fatal(err)
	}
	o.crashAt = ""
	if _, err := runV3Migrate(context.Background(), o); err == nil || !strings.Contains(err.Error(), "v3mig.g05") {
		t.Fatalf("resumed without the group DBs: err %v, want a refusal naming v3mig.g05", err)
	}
	if err := os.Remove(db); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(db+".away", db); err != nil {
		t.Fatal(err)
	}
	if st := v3Run(t, o); !st.Done {
		t.Fatalf("resumed with the group DBs: %+v", *st)
	}
}
