package database

import (
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/models"
)

// gaf_database_test.go covers the database slice of the gemini-audit fixes (2026-12-11).

// TestGafArticleCacheByteLimit: the article cache also evicts by bytes (M-01).
func TestGafArticleCacheByteLimit(t *testing.T) {
	ac := NewArticleCache(100, time.Hour, nil)
	ac.maxBytes = 100
	for i := int64(1); i <= 5; i++ {
		ac.Put("gaf.cache", i, &models.Article{BodyText: strings.Repeat("b", 30)})
	}
	if ac.totalSize > 100 || ac.lruList.Len() != 3 {
		t.Fatalf("totalSize=%d entries=%d, want <= 100 bytes in 3 entries", ac.totalSize, ac.lruList.Len())
	}
	if _, ok := ac.Get("gaf.cache", 1); ok {
		t.Fatal("oldest entry still cached")
	}
	// an update that grows an entry evicts too
	ac.Put("gaf.cache", 5, &models.Article{BodyText: strings.Repeat("b", 90)})
	if ac.totalSize > 100 {
		t.Fatalf("totalSize=%d after a growing update, want <= 100", ac.totalSize)
	}
}

// TestGafHierarchyLikeEscaped: '_' and '%' in a /hierarchy-groups path match literally (M-10).
func TestGafHierarchyLikeEscaped(t *testing.T) {
	db := w0DB(t)
	base := w0Name("gafhier")
	want := base + ".a_b.x"
	adfReadersNullGroup(t, want, true, 0)
	adfReadersNullGroup(t, base+".axb.x", true, 0)
	groups, total, err := db.GetNewsgroupsByHierarchy(base+".a_b", 1, 10, "name")
	if err != nil {
		t.Fatalf("GetNewsgroupsByHierarchy: %v", err)
	}
	if total != 1 || len(groups) != 1 || groups[0].Name != want {
		t.Fatalf("got %d groups (total %d), want only %s", len(groups), total, want)
	}
	if _, total, err = db.GetNewsgroupsByHierarchy(base+".%", 1, 10, "name"); err != nil || total != 0 {
		t.Fatalf("'%%' hierarchy: total %d err %v, want 0 groups", total, err)
	}
}

// TestGafSearchUserByNNTPHash: the posting-account hash of an NNTP post (nntp_users username)
// finds the linked web user (M-07).
func TestGafSearchUserByNNTPHash(t *testing.T) {
	db := w0DB(t)
	web := w1APIUser(t)
	nu, _ := nshAuthNewUser(t, true, web.ID)
	hash, err := db.ComputeHashedUsername(nu.Username, "1765400000")
	if err != nil {
		t.Fatalf("ComputeHashedUsername: %v", err)
	}
	u, err := db.SearchUserByComputedHash(hash, "1765400000")
	if err != nil || u == nil || u.ID != web.ID {
		t.Fatalf("SearchUserByComputedHash = %+v, %v; want web user %d", u, err, web.ID)
	}
}

// TestGafThreadIntakeMaxRefs: the intake walk looks up only the nearest threadIntakeMaxRefs
// references (M-02): a stored parent behind that many unknown references makes no parent.
func TestGafThreadIntakeMaxRefs(t *testing.T) {
	db := fuBatchIsolatedDB(t)
	group := w0Name("gafintake.maxrefs")
	task := db.Batch.GetOrCreateTasksMapKey(group)

	parent := thrIntakeMsgID("parent")
	thrIntakeRun(t, db, task, thrIntakeArticle(parent, 1, nil, task))
	refs := func(fillers int) []string {
		out := []string{parent}
		for i := 0; i < fillers; i++ {
			out = append(out, thrIntakeMsgID("absent"))
		}
		return out
	}
	near, far := thrIntakeMsgID("near"), thrIntakeMsgID("far")
	thrIntakeRun(t, db, task,
		thrIntakeArticle(near, 2, refs(threadIntakeMaxRefs-1), task),
		thrIntakeArticle(far, 3, refs(threadIntakeMaxRefs), task))

	parentNum := thrIntakeNum(t, db, group, parent)
	if row, ok := thrIntakeRow(t, db, group, thrIntakeNum(t, db, group, near)); !ok || row.parent != parentNum {
		t.Errorf("near: row %v (found %v), want a reply to %d", row, ok, parentNum)
	}
	wantRoot(t, db, group, thrIntakeNum(t, db, group, far), "parent behind 64 references")
}
