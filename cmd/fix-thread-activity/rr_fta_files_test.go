package main

import (
	"os"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// A catalog group without a database file has no threads to fix: it is left without a file.
func TestRRFixThreadActivityCreatesNoGroupFile(t *testing.T) {
	db := adfOptOpenDB(t)
	for name, active := range map[string]bool{"rr4.fta.unused": true, "rr4.fta.off": false} {
		if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: active}); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", name, err)
		}
		_ = fixGroupThreadActivity(db, name) // tells the caller that there is no file
		if _, err := os.Stat(database.GroupDBFile(db.GetDataDir(), name)); !os.IsNotExist(err) {
			t.Errorf("fixGroupThreadActivity created the database file of %s (stat: %v)", name, err)
		}
	}
}
