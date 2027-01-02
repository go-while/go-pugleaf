package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
)

// TestRROverviewHasNextAtClamp: the last page the API serves by number (101) says that there is
// no next page, also when the group has more articles, so a client that follows has_next ends.
func TestRROverviewHasNextAtClamp(t *testing.T) {
	w1APIEnable(t)
	db := w0DB(t)
	_, token, err := db.CreateAPIToken("rr-overview", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	group := w0NewGroup(t, true)
	// 106 pages of 128: the page count comes from message_count, no article rows are needed
	if _, err := database.RetryableExec(db.GetMainDB(), "UPDATE newsgroups SET message_count = 13500 WHERE name = ?", group); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ask, page int
		hasNext   bool
	}{{100, 100, true}, {101, 101, false}, {102, 101, false}} {
		rec := w0Do(t, w0Req{Path: fmt.Sprintf("/api/v1/groups/%s/overview?page=%d", group, tc.ask), Header: map[string]string{APIAuthHeader: token}})
		var got struct {
			Page    int  `json:"page"`
			HasNext bool `json:"has_next"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("page=%d: HTTP %d, %v", tc.ask, rec.Code, err)
		}
		if got.Page != tc.page || got.HasNext != tc.hasNext {
			t.Errorf("page=%d: page %d has_next %v, want page %d has_next %v", tc.ask, got.Page, got.HasNext, tc.page, tc.hasNext)
		}
	}
}

// TestRRThreadsLinkWithoutIndex: the group links of the listings (/groups/<g>/threads) open a
// group without a thread index in the flat view with its articles, one with an index in threads.
func TestRRThreadsLinkWithoutIndex(t *testing.T) {
	for _, threaded := range []bool{false, true} {
		group := rlGroup(t, "rrthreads", []rlArt{{num: 1}, {num: 2, parent: 1}, {num: 3}}, threaded)
		_, _, hdr := rlGet(t, "/groups/"+group+"/threads")
		code, body, _ := rlGet(t, hdr.Get("Location"))
		want := 3
		if threaded {
			want = 2 // the collapsed threads 1 and 3
		}
		if code != http.StatusOK || rlRows(body) != want {
			t.Errorf("thread index %v: %q = %d with %d rows, want 200 with %d", threaded, hdr.Get("Location"), code, rlRows(body), want)
		}
	}
}

// TestRRPagerKeepsSort: the page links of a list sorted by name carry the order, those of a
// list in its default order do not.
func TestRRPagerKeepsSort(t *testing.T) {
	oldHierarchy, oldSection := LIMIT_hierarchyGroupsPage, LIMIT_sectionPage
	LIMIT_hierarchyGroupsPage, LIMIT_sectionPage = 25, 25 // the hierarchy page has a pager from 26 groups on
	t.Cleanup(func() { LIMIT_hierarchyGroupsPage, LIMIT_sectionPage = oldHierarchy, oldSection })
	top := fmt.Sprintf("rrpager%d", w0Seq.Add(1))
	section := lo2PagesSection(t)
	for i := range 26 {
		name := fmt.Sprintf("%s.g%02d", top, i)
		if _, err := database.RetryableExec(w0DB(t).GetMainDB(),
			"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (?, '', 1, 1, 1, ?)", name, top); err != nil {
			t.Fatal(err)
		}
		lo2PagesAssign(t, section.ID, name)
	}
	for _, path := range []string{"/hierarchy-groups/" + top, "/" + section.Name + "/"} {
		for query, want := range map[string]string{
			"":                  "?page=2",
			"?sort=name":        "?page=2&sort=name",
			"?sort=name&page=2": "?page=1&sort=name",
		} {
			rec := w0Do(t, w0Req{Path: path + query})
			hrefs := sitePagesHrefs(rec.Body.String(), "?page=")
			if len(hrefs) == 0 {
				t.Errorf("GET %s%s = %d without page links", path, query, rec.Code)
			}
			for _, href := range hrefs {
				if href != want {
					t.Errorf("GET %s%s: page link %q, want %q", path, query, href, want)
				}
			}
		}
	}
}
