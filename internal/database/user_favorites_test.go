package database

// Tests of migration 0040 and user_favorites.go (plan web-redesign, wave 0): order, move,
// reorder, cap, import, foreign keys and cascades.
//
// Identifiers use the ufav / TestUfav prefix.

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

// ufavUser inserts a user and returns its id.
func ufavUser(t *testing.T, db *Database) int64 {
	t.Helper()
	name := strings.ReplaceAll(w0Name("ufav"), ".", "_")
	if err := db.InsertUser(&models.User{Username: name, Email: name + "@test.invalid", PasswordHash: "x", DisplayName: name}); err != nil {
		t.Fatalf("InsertUser %s: %v", name, err)
	}
	u, err := db.GetUserByUsername(name)
	if err != nil {
		t.Fatalf("GetUserByUsername %s: %v", name, err)
	}
	return u.ID
}

// ufavGroup inserts a newsgroup and returns its name and id.
func ufavGroup(t *testing.T, db *Database, active bool) (string, int64) {
	t.Helper()
	name := w0Name("ufav.grp")
	if err := db.InsertNewsgroup(&models.Newsgroup{Name: name, Active: active}); err != nil {
		t.Fatalf("InsertNewsgroup %s: %v", name, err)
	}
	var id int64
	if err := db.mainDB.QueryRow(`SELECT id FROM newsgroups WHERE name = ?`, name).Scan(&id); err != nil {
		t.Fatalf("id of %s: %v", name, err)
	}
	return name, id
}

// ufavIDs returns the favorite newsgroup ids of user in order, and checks the positions are 0..n-1.
func ufavIDs(t *testing.T, db *Database, user int64) []int64 {
	t.Helper()
	favs, err := db.GetFavoriteGroups(user)
	if err != nil {
		t.Fatalf("GetFavoriteGroups: %v", err)
	}
	ids := []int64{}
	for i, f := range favs {
		if f.Position != i {
			t.Errorf("favorite %d (%s) has position %d, want %d", f.NewsgroupID, f.Name, f.Position, i)
		}
		ids = append(ids, f.NewsgroupID)
	}
	return ids
}

func ufavWant(t *testing.T, db *Database, user int64, want ...int64) {
	t.Helper()
	if want == nil {
		want = []int64{}
	}
	if got := ufavIDs(t, db, user); !reflect.DeepEqual(got, want) {
		t.Fatalf("favorites = %v, want %v", got, want)
	}
}

// TestUfavOrderMoveReorder: add appends (idempotent), move clamps at both ends, reorder puts the
// listed ids first and ignores strangers and repeats, remove renumbers.
func TestUfavOrderMoveReorder(t *testing.T) {
	db := w0DB(t)
	user := ufavUser(t, db)
	other := ufavUser(t, db)
	var g [4]int64
	for i := range g {
		_, g[i] = ufavGroup(t, db, true)
		if err := db.AddFavoriteGroup(user, g[i]); err != nil {
			t.Fatalf("AddFavoriteGroup: %v", err)
		}
	}
	if err := db.AddFavoriteGroup(user, g[1]); err != nil {
		t.Fatalf("AddFavoriteGroup again: %v", err)
	}
	ufavWant(t, db, user, g[0], g[1], g[2], g[3])
	ufavWant(t, db, other)

	if err := db.MoveFavoriteGroup(user, g[3], -1); err != nil {
		t.Fatal(err)
	}
	ufavWant(t, db, user, g[0], g[1], g[3], g[2])
	if err := db.MoveFavoriteGroup(user, g[2], -1<<62); err != nil {
		t.Fatal(err)
	}
	ufavWant(t, db, user, g[2], g[0], g[1], g[3])
	if err := db.MoveFavoriteGroup(user, g[2], 1<<62); err != nil {
		t.Fatal(err)
	}
	ufavWant(t, db, user, g[0], g[1], g[3], g[2])
	if err := db.MoveFavoriteGroup(user, g[0], -1); err != nil { // already first
		t.Fatal(err)
	}
	ufavWant(t, db, user, g[0], g[1], g[3], g[2])

	_, stranger := ufavGroup(t, db, true)
	if err := db.SetFavoriteOrder(user, []int64{g[2], stranger, g[2], g[1]}); err != nil {
		t.Fatal(err)
	}
	ufavWant(t, db, user, g[2], g[1], g[0], g[3])
	if err := db.MoveFavoriteGroup(user, stranger, 1); err != nil {
		t.Fatal(err)
	}
	ufavWant(t, db, user, g[2], g[1], g[0], g[3])

	if err := db.RemoveFavoriteGroup(user, g[1]); err != nil {
		t.Fatal(err)
	}
	if err := db.RemoveFavoriteGroup(user, stranger); err != nil {
		t.Fatal(err)
	}
	ufavWant(t, db, user, g[2], g[0], g[3])
}

// TestUfavCapAndImport: the cap refuses the 201st add, import skips known groups and repeats
// and stops at the cap.
func TestUfavCapAndImport(t *testing.T) {
	db := w0DB(t)
	user := ufavUser(t, db)
	_, a := ufavGroup(t, db, true)
	_, b := ufavGroup(t, db, true)
	if err := db.AddFavoriteGroup(user, a); err != nil {
		t.Fatal(err)
	}
	n, err := db.ImportFavoriteGroups(user, []int64{b, a, b})
	if err != nil || n != 1 {
		t.Fatalf("ImportFavoriteGroups = %d, %v; want 1, nil", n, err)
	}
	ufavWant(t, db, user, a, b)

	ids := make([]int64, 0, MaxFavoriteGroups+5)
	for i := 0; i < MaxFavoriteGroups+5; i++ {
		_, id := ufavGroup(t, db, true)
		ids = append(ids, id)
	}
	n, err = db.ImportFavoriteGroups(user, ids)
	if err != nil || n != MaxFavoriteGroups-2 {
		t.Fatalf("ImportFavoriteGroups over the cap = %d, %v; want %d, nil", n, err, MaxFavoriteGroups-2)
	}
	if got := ufavIDs(t, db, user); len(got) != MaxFavoriteGroups {
		t.Fatalf("%d favorites after import, want %d", len(got), MaxFavoriteGroups)
	}
	if err := db.AddFavoriteGroup(user, ids[len(ids)-1]); !errors.Is(err, ErrFavoritesFull) {
		t.Fatalf("AddFavoriteGroup on a full list: %v, want ErrFavoritesFull", err)
	}
	if err := db.AddFavoriteGroup(user, a); err != nil { // already there: no error on a full list
		t.Fatalf("AddFavoriteGroup of a favorite on a full list: %v", err)
	}
}

// TestUfavForeignKeysAndCascades: unknown users and groups are refused, and the rows go with
// DeleteUser, DeleteNewsgroup and BulkDeleteNewsgroups.
func TestUfavForeignKeysAndCascades(t *testing.T) {
	db := w0DB(t)
	user := ufavUser(t, db)
	_, live := ufavGroup(t, db, true)
	if err := db.AddFavoriteGroup(user, 1<<40); err == nil {
		t.Error("AddFavoriteGroup of a missing newsgroup: no error")
	}
	if err := db.AddFavoriteGroup(1<<40, live); err == nil {
		t.Error("AddFavoriteGroup for a missing user: no error")
	}

	oneName, one := ufavGroup(t, db, false)
	bulkName, bulk := ufavGroup(t, db, false)
	for _, id := range []int64{live, one, bulk} {
		if err := db.AddFavoriteGroup(user, id); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := db.DeleteNewsgroup(oneName); err != nil || !ok {
		t.Fatalf("DeleteNewsgroup = %v, %v", ok, err)
	}
	if n, err := db.BulkDeleteNewsgroups([]string{bulkName}); err != nil || n != 1 {
		t.Fatalf("BulkDeleteNewsgroups = %d, %v", n, err)
	}
	ufavWant(t, db, user, live)

	if err := db.DeleteUser(user); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	var n int
	if err := db.mainDB.QueryRow(`SELECT COUNT(*) FROM user_favorite_groups WHERE user_id = ?`, user).Scan(&n); err != nil || n != 0 {
		t.Errorf("favorites rows after DeleteUser: %d, %v", n, err)
	}
	ufavFKCheck(t, db.mainDB)
}

func ufavFKCheck(t *testing.T, mainDB *sql.DB) {
	t.Helper()
	rows, err := mainDB.Query(`PRAGMA foreign_key_check(user_favorite_groups)`)
	if err != nil {
		t.Fatalf("foreign_key_check: %v", err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Error("foreign_key_check(user_favorite_groups) reports violations")
	}
	if err := rows.Err(); err != nil {
		t.Error(err)
	}
}

// TestUfavMigration0040Existing: on a main DB from before 0040 the migration applies and the new
// table works.
func TestUfavMigration0040Existing(t *testing.T) {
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
	for _, stmt := range []string{
		`DROP TABLE user_favorite_groups`,
		`DELETE FROM schema_migrations WHERE filename = '0040_main_user_favorite_groups.sql'`,
		`INSERT INTO users (username, email, password_hash, display_name) VALUES ('old', 'old@test.invalid', 'x', 'old')`,
		`INSERT INTO newsgroups (name, active) VALUES ('old.group', 1)`,
	} {
		if _, err := mainDB.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := old.migrateMainDB(); err != nil {
		t.Fatalf("migration 0040 on an existing DB: %v", err)
	}
	var user, group int64
	if err := mainDB.QueryRow(`SELECT id FROM users WHERE username = 'old'`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := mainDB.QueryRow(`SELECT id FROM newsgroups WHERE name = 'old.group'`).Scan(&group); err != nil {
		t.Fatal(err)
	}
	if err := old.AddFavoriteGroup(user, group); err != nil {
		t.Fatalf("AddFavoriteGroup after 0040: %v", err)
	}
	favs, err := old.GetFavoriteGroups(user)
	if err != nil || len(favs) != 1 || favs[0].Name != "old.group" || !favs[0].Active {
		t.Fatalf("GetFavoriteGroups after 0040 = %+v, %v", favs, err)
	}
	ufavFKCheck(t, mainDB)
}
