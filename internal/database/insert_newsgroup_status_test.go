package database

import (
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

// TestInsertNewsgroupBlankStatusIsY: InsertNewsgroup stores a blank (after trim) status as
// "y", the column default, and sets it in the model; a given status is kept as is. Until
// plan newsgroup-empty-status a blank status was written as an empty string and NNTP intake (which
// accepts only y, m and n) dropped every article for the group.
func TestInsertNewsgroupBlankStatusIsY(t *testing.T) {
	db := w0DB(t)
	top := strings.ReplaceAll(w0Name("ngstatus"), ".", "")
	hcntCleanup(t, db, top)

	for _, tc := range []struct{ leaf, status, want string }{
		{"blank", "", "y"},
		{"spaces", " \t", "y"},
		{"moderated", "m", "m"},
		{"noposting", "n", "n"},
		{"redirect", "=" + top + ".blank", "=" + top + ".blank"},
	} {
		g := &models.Newsgroup{Name: top + "." + tc.leaf, Active: true, Status: tc.status}
		if err := db.InsertNewsgroup(g); err != nil {
			t.Fatalf("InsertNewsgroup %s: %v", g.Name, err)
		}
		if g.Status != tc.want {
			t.Errorf("%s: model status after insert %q, want %q", g.Name, g.Status, tc.want)
		}
		got, err := db.GetIntakeGroup(g.Name)
		if err != nil {
			t.Fatalf("GetIntakeGroup %s: %v", g.Name, err)
		}
		if got.Status != tc.want {
			t.Errorf("%s: stored status %q (inserted %q), want %q", g.Name, got.Status, tc.status, tc.want)
		}
	}
}
