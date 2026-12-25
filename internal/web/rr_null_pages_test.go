package web

import (
	"net/http"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// TestRRNullRowsOpen: an article without a date (1) or without a body (2) is listed, so its
// article page and its thread page open.
func TestRRNullRowsOpen(t *testing.T) {
	group := rlGroup(t, "rrnull", []rlArt{{num: 1, nullDate: true}, {num: 2}}, true)
	groupDB, err := w0DB(t).GetGroupDB(group)
	if err != nil {
		t.Fatal(err)
	}
	defer groupDB.Return()
	if _, err := database.RetryableExec(groupDB.DB, "UPDATE articles SET body_text = NULL WHERE article_num = 2"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/articles/1", "/articles/2", "/thread/1", "/thread/2"} {
		if code, _, _ := rlGet(t, "/groups/"+group+path); code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, code)
		}
	}
}
