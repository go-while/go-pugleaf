package database

// Favorite newsgroups of web users (migration 0040, plan web-redesign). Every write renumbers
// the user's positions to 0..n-1 inside one transaction, so the order stays dense whatever
// happened before (a cascade from a deleted newsgroup leaves a gap until the next write).

import (
	"database/sql"
	"errors"
	"fmt"
)

// MaxFavoriteGroups is the most favorite groups one user can keep.
const MaxFavoriteGroups = 200

// ErrFavoritesFull is returned by AddFavoriteGroup when the user already has MaxFavoriteGroups.
var ErrFavoritesFull = errors.New("favorite groups list is full")

// FavoriteGroup is one favorite of a user, with the newsgroup fields the sidebar shows.
type FavoriteGroup struct {
	NewsgroupID  int64
	Name         string
	Description  string
	Active       bool
	MessageCount int64
	Position     int
}

const query_GetFavoriteGroups = `SELECT f.newsgroup_id, n.name, n.description, n.active, COALESCE(n.message_count, 0), f.position
	FROM user_favorite_groups f JOIN newsgroups n ON n.id = f.newsgroup_id
	WHERE f.user_id = ? ORDER BY f.position, n.name`

// GetFavoriteGroups returns the favorites of userID in their order, inactive groups included
// (the caller decides who sees them).
func (db *Database) GetFavoriteGroups(userID int64) ([]*FavoriteGroup, error) {
	rows, err := RetryableQuery(db.mainDB, query_GetFavoriteGroups, userID)
	if err != nil {
		return nil, fmt.Errorf("GetFavoriteGroups user %d: %w", userID, err)
	}
	defer rows.Close()
	var favs []*FavoriteGroup
	for rows.Next() {
		f := &FavoriteGroup{}
		if err := rows.Scan(&f.NewsgroupID, &f.Name, &f.Description, &f.Active, &f.MessageCount, &f.Position); err != nil {
			return nil, fmt.Errorf("GetFavoriteGroups user %d: scan: %w", userID, err)
		}
		favs = append(favs, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetFavoriteGroups user %d: %w", userID, err)
	}
	return favs, nil
}

const query_FavoriteOrder = `SELECT f.newsgroup_id FROM user_favorite_groups f JOIN newsgroups n ON n.id = f.newsgroup_id
	WHERE f.user_id = ? ORDER BY f.position, n.name`

// favoriteOrderTx reads the user's favorite newsgroup ids in their current order.
func favoriteOrderTx(tx *sql.Tx, userID int64) ([]int64, error) {
	rows, err := tx.Query(query_FavoriteOrder, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// writeFavoriteOrderTx makes order the user's list: rows not in order are deleted, missing
// ones inserted, and positions set to the index in order.
func writeFavoriteOrderTx(tx *sql.Tx, userID int64, old, order []int64) error {
	keep := make(map[int64]bool, len(order))
	for _, id := range order {
		keep[id] = true
	}
	for _, id := range old {
		if !keep[id] {
			if _, err := tx.Exec(`DELETE FROM user_favorite_groups WHERE user_id = ? AND newsgroup_id = ?`, userID, id); err != nil {
				return err
			}
		}
	}
	for pos, id := range order {
		if _, err := tx.Exec(`INSERT INTO user_favorite_groups (user_id, newsgroup_id, position) VALUES (?, ?, ?)
			ON CONFLICT (user_id, newsgroup_id) DO UPDATE SET position = excluded.position`, userID, id, pos); err != nil {
			return err
		}
	}
	return nil
}

// updateFavorites runs change on the user's current order inside one transaction and writes
// the order it returns. change may run more than once (RetryableTransactionExec retries), so
// it must not keep state between calls.
func (db *Database) updateFavorites(userID int64, what string, change func(old []int64) ([]int64, error)) error {
	err := RetryableTransactionExec(db.mainDB, func(tx *sql.Tx) error {
		old, err := favoriteOrderTx(tx, userID)
		if err != nil {
			return err
		}
		order, err := change(old)
		if err != nil {
			return err
		}
		return writeFavoriteOrderTx(tx, userID, old, order)
	})
	if err != nil {
		return fmt.Errorf("%s favorites of user %d: %w", what, userID, err)
	}
	return nil
}

// AddFavoriteGroup appends newsgroupID to the user's favorites. Adding a group that is already
// a favorite changes nothing. ErrFavoritesFull when the list holds MaxFavoriteGroups.
func (db *Database) AddFavoriteGroup(userID, newsgroupID int64) error {
	return db.updateFavorites(userID, "add to", func(old []int64) ([]int64, error) {
		for _, id := range old {
			if id == newsgroupID {
				return old, nil
			}
		}
		if len(old) >= MaxFavoriteGroups {
			return nil, ErrFavoritesFull
		}
		return append(append([]int64(nil), old...), newsgroupID), nil
	})
}

// RemoveFavoriteGroup removes newsgroupID from the user's favorites (no error if it is not one).
func (db *Database) RemoveFavoriteGroup(userID, newsgroupID int64) error {
	return db.updateFavorites(userID, "remove from", func(old []int64) ([]int64, error) {
		order := make([]int64, 0, len(old))
		for _, id := range old {
			if id != newsgroupID {
				order = append(order, id)
			}
		}
		return order, nil
	})
}

// MoveFavoriteGroup moves newsgroupID by delta places (negative: up), clamped to the list.
// A group that is not a favorite changes nothing.
func (db *Database) MoveFavoriteGroup(userID, newsgroupID int64, delta int) error {
	return db.updateFavorites(userID, "move in", func(old []int64) ([]int64, error) {
		from := -1
		for i, id := range old {
			if id == newsgroupID {
				from = i
				break
			}
		}
		if from < 0 || delta == 0 {
			return old, nil
		}
		var to int // compared before adding, so a huge delta cannot overflow
		switch last := len(old) - 1; {
		case delta <= -from:
			to = 0
		case delta >= last-from:
			to = last
		default:
			to = from + delta
		}
		order := make([]int64, 0, len(old))
		for i, id := range old {
			if i != from {
				order = append(order, id)
			}
		}
		order = append(order[:to], append([]int64{newsgroupID}, order[to:]...)...)
		return order, nil
	})
}

// SetFavoriteOrder puts the listed favorites first, in the given order; ids that are not
// favorites and repeats are ignored, favorites not listed follow in their old order.
func (db *Database) SetFavoriteOrder(userID int64, ids []int64) error {
	return db.updateFavorites(userID, "reorder", func(old []int64) ([]int64, error) {
		isFav := make(map[int64]bool, len(old))
		for _, id := range old {
			isFav[id] = true
		}
		seen := make(map[int64]bool, len(old))
		order := make([]int64, 0, len(old))
		for _, id := range ids {
			if isFav[id] && !seen[id] {
				seen[id] = true
				order = append(order, id)
			}
		}
		for _, id := range old {
			if !seen[id] {
				order = append(order, id)
			}
		}
		return order, nil
	})
}

// ImportFavoriteGroups appends the given newsgroups to the user's favorites in their order,
// skipping groups that are already favorites and repeats, until the list holds
// MaxFavoriteGroups. It returns how many were added; the rest (if any) did not fit.
func (db *Database) ImportFavoriteGroups(userID int64, ids []int64) (int, error) {
	var added int
	err := db.updateFavorites(userID, "import into", func(old []int64) ([]int64, error) {
		added = 0
		have := make(map[int64]bool, len(old)+len(ids))
		for _, id := range old {
			have[id] = true
		}
		order := append([]int64(nil), old...)
		for _, id := range ids {
			if len(order) >= MaxFavoriteGroups {
				break
			}
			if have[id] {
				continue
			}
			have[id] = true
			order = append(order, id)
			added++
		}
		return order, nil
	})
	if err != nil {
		return 0, err
	}
	return added, nil
}
