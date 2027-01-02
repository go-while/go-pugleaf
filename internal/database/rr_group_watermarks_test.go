package database

import "testing"

// TestRRGroupWatermarks: the lowest and highest visible number, whatever is hidden or missing
// at the ends of the group.
func TestRRGroupWatermarks(t *testing.T) {
	db := w0DB(t)
	for _, tc := range []struct {
		name      string
		n         int
		hidden    []int64
		low, high int64
	}{
		{"empty", 0, nil, 0, 0},
		{"all visible", 5, nil, 1, 5},
		{"hidden at both ends", 6, []int64{1, 2, 6}, 3, 5},
		{"one visible", 3, []int64{1, 3}, 2, 2},
		{"all hidden", 3, []int64{1, 2, 3}, 0, 0},
	} {
		gdb, _ := nshReadGroup(t, tc.n, tc.hidden...)
		low, high, err := db.NNTPGroupWatermarks(gdb)
		if err != nil || low != tc.low || high != tc.high {
			t.Errorf("%s: %d, %d, %v; want %d, %d", tc.name, low, high, err, tc.low, tc.high)
		}
	}
}
