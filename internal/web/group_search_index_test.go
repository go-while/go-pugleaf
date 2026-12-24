package web

// Tests of plan web-group-search: the group name matcher, the in-memory snapshot of the active
// groups (order, TTL rebuild, one rebuild at a time, failed rebuilds) and /groups?q= with the
// /search redirect.
//
// Identifiers use the gs / TestGroupSearch prefix.

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
)

func TestGroupSearchMatcher(t *testing.T) {
	for _, tc := range []struct {
		term, name string
		want       bool
	}{
		{"lang.go", "comp.lang.go", true},     // plain term: anywhere in the name
		{"lang.go", "comp.lang.golang", true}, // ... not anchored
		{"ang.g", "comp.lang.go", true},       // mid-name
		{"LANG", "comp.lang.go", true},        // case-insensitive term
		{"lang", "Comp.Lang.Go", true},        // case-insensitive name
		{"  lang  ", "comp.lang.go", true},    // trimmed
		{"comp.lang", "compxlang", false},     // '.' is literal
		{"comp.lang.*", "comp.lang.go", true}, // prefix
		{"comp.lang.*", "alt.comp.lang.go", false},
		{"*.go", "comp.lang.go", true}, // suffix
		{"*.go", "comp.lang.go.misc", false},
		{"*lang*go*", "comp.lang.go.misc", true}, // ordered parts
		{"*lang*go*", "comp.go.lang", false},
		{"comp%go", "comp.lang.go", true}, // '%' is a wildcard, anchored at both ends
		{"comp%go", "comp.lang.golang", false},
		{"%lang%", "comp.lang.go", true},
		{"c**o", "comp.lang.go", true}, // a run of wildcards is one
		{"ab*bc", "abc", false},        // prefix and suffix may not overlap
		{"ab*bc", "abbc", true},
		{"a_b", "x.a_b.y", true}, // '_' is literal
		{"a_b", "x.axb.y", false},
		{`a\b`, `x.a\b`, true}, // '\' is literal
		{`a\b`, "x.ab", false},
		{"", "comp.lang.go", true}, // empty term: every name
		{"*", "comp.lang.go", true},
		{"%%", "comp.lang.go", true},
		{"nothing", "comp.lang.go", false},
	} {
		g, err := compileGroupGlob(tc.term)
		if err != nil {
			t.Errorf("compileGroupGlob(%q): %v", tc.term, err)
			continue
		}
		if got := g.match(strings.ToLower(tc.name)); got != tc.want {
			t.Errorf("%q matches %q = %v, want %v", tc.term, tc.name, got, tc.want)
		}
	}
}

func TestGroupSearchMatcherLimits(t *testing.T) {
	limit := database.MaxNewsgroupSearchWildcards
	if _, err := compileGroupGlob(strings.Repeat("a*", limit)); err != nil {
		t.Errorf("%d wildcards: %v, want accepted", limit, err)
	}
	if _, err := compileGroupGlob(strings.Repeat("a**%", limit)); err != nil {
		t.Errorf("%d wildcard runs: %v, want accepted", limit, err)
	}
	if _, err := compileGroupGlob(strings.Repeat("a*", limit+1)); !errors.Is(err, database.ErrTooManyWildcards) {
		t.Errorf("%d wildcards: %v, want ErrTooManyWildcards", limit+1, err)
	}
	if _, err := compileGroupGlob("  " + strings.Repeat("x", maxGroupSearchTerm) + "  "); err != nil {
		t.Errorf("%d bytes: %v, want accepted", maxGroupSearchTerm, err)
	}
	if _, err := compileGroupGlob(strings.Repeat("x", maxGroupSearchTerm+1)); !errors.Is(err, errGroupSearchTermTooLong) {
		t.Errorf("%d bytes: %v, want errGroupSearchTermTooLong", maxGroupSearchTerm+1, err)
	}
}

// gsFake is a loader and clock for a groupSearchIndex under test.
type gsFake struct {
	mu    sync.Mutex
	items []groupSearchItem
	err   error
	loads int
	now   time.Time
}

func (f *gsFake) load() ([]groupSearchItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads++
	if f.err != nil {
		return nil, f.err
	}
	return append([]groupSearchItem(nil), f.items...), nil
}

func (f *gsFake) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *gsFake) set(fn func(f *gsFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func gsItem(name string, count int64) groupSearchItem {
	return groupSearchItem{name: name, lower: strings.ToLower(name), messageCount: count}
}

// gsIndex returns an index on f with the result cache off, so these tests see the snapshot
// (group_search_cache_test.go tests the cache).
func gsIndex(f *gsFake) *groupSearchIndex {
	x := newGroupSearchIndex(f.load)
	x.now = f.clock
	x.cache.setLimits(0, 0)
	return x
}

// gsNames runs a search and returns the names found and the total.
func gsNames(t *testing.T, x *groupSearchIndex, term string, page, pageSize int) ([]string, int) {
	t.Helper()
	groups, total, err := x.search(term, page, pageSize)
	if err != nil {
		t.Fatalf("search(%q, %d): %v", term, page, err)
	}
	names := make([]string, 0, len(groups))
	for _, g := range groups {
		names = append(names, g.Name)
	}
	return names, total
}

func TestGroupSearchIndexOrderAndPages(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: []groupSearchItem{
		gsItem("b.two", 5), gsItem("a.one", 5), gsItem("c.three", 9), gsItem("d.zero", 0),
	}}
	x := gsIndex(f)
	names, total := gsNames(t, x, "", 1, 50)
	if want := "c.three a.one b.two d.zero"; strings.Join(names, " ") != want || total != 4 {
		t.Fatalf("order %q (total %d), want %q (4): message count descending, then name", names, total, want)
	}

	var many []groupSearchItem
	for i := range 120 {
		many = append(many, gsItem(fmt.Sprintf("p.g%03d", i), 0))
	}
	f.set(func(f *gsFake) { f.items = many })
	x.invalidate()
	if names, total := gsNames(t, x, "p.g", 3, 50); len(names) != 20 || total != 120 || names[0] != "p.g100" {
		t.Errorf("page 3: %d names from %v, total %d; want 20 from p.g100, total 120", len(names), names, total)
	}
	for _, page := range []int{4, 1000, math.MaxInt} {
		if names, total := gsNames(t, x, "p.g", page, 50); len(names) != 0 || total != 120 {
			t.Errorf("page %d: %v, total %d; want none, total 120", page, names, total)
		}
	}
}

func TestGroupSearchIndexTTL(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: []groupSearchItem{gsItem("old.group", 1)}}
	x := gsIndex(f)
	if _, total := gsNames(t, x, "group", 1, 50); total != 1 || f.loads != 1 {
		t.Fatalf("first search: total %d, loads %d; want 1, 1", total, f.loads)
	}
	f.set(func(f *gsFake) {
		f.items = append(f.items, gsItem("new.group", 1))
		f.now = f.now.Add(groupSearchTTL - time.Second)
	})
	if _, total := gsNames(t, x, "group", 1, 50); total != 1 || f.loads != 1 {
		t.Fatalf("within the TTL: total %d, loads %d; want the old snapshot (1), 1 load", total, f.loads)
	}
	f.set(func(f *gsFake) { f.now = f.now.Add(time.Second) })
	if _, total := gsNames(t, x, "group", 1, 50); total != 2 || f.loads != 2 {
		t.Fatalf("after the TTL: total %d, loads %d; want 2, 2", total, f.loads)
	}
	f.set(func(f *gsFake) { f.items = f.items[:1] })
	x.invalidate()
	if _, total := gsNames(t, x, "group", 1, 50); total != 1 || f.loads != 3 {
		t.Fatalf("after invalidate: total %d, loads %d; want 1, 3", total, f.loads)
	}
}

func TestGroupSearchIndexLoadErrors(t *testing.T) {
	boom := errors.New("boom")
	f := &gsFake{now: time.Unix(1e9, 0), err: boom}
	x := gsIndex(f)
	if _, _, err := x.search("x", 1, 50); !errors.Is(err, boom) {
		t.Fatalf("first build failed: err %v, want boom", err)
	}
	f.set(func(f *gsFake) { f.err, f.items = nil, []groupSearchItem{gsItem("kept.group", 1)} })
	if _, total := gsNames(t, x, "kept", 1, 50); total != 1 {
		t.Fatalf("after a failed first build: total %d, want 1", total)
	}

	// A failed rebuild keeps the old snapshot and is not retried before the next TTL.
	f.set(func(f *gsFake) { f.err = boom; f.now = f.now.Add(groupSearchTTL); f.loads = 0 })
	for range 3 {
		if _, total := gsNames(t, x, "kept", 1, 50); total != 1 {
			t.Fatalf("failed rebuild: total %d, want the old snapshot (1)", total)
		}
	}
	if f.loads != 1 {
		t.Errorf("failed rebuild: %d loads, want 1 until the next TTL", f.loads)
	}
	f.set(func(f *gsFake) {
		f.err = nil
		f.items = append(f.items, gsItem("kept.second", 1))
		f.now = f.now.Add(groupSearchTTL)
	})
	if _, total := gsNames(t, x, "kept", 1, 50); total != 2 {
		t.Errorf("rebuild after recovery: total %d, want 2", total)
	}
}

// TestGroupSearchIndexOneRebuild: while one search rebuilds a stale snapshot, the others answer
// from the old one at once instead of loading again.
func TestGroupSearchIndexOneRebuild(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: []groupSearchItem{gsItem("one.group", 1)}}
	x := gsIndex(f)
	if _, total := gsNames(t, x, "group", 1, 50); total != 1 {
		t.Fatalf("first search: total %d", total)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	x.load = func() ([]groupSearchItem, error) {
		close(entered)
		<-release
		return []groupSearchItem{gsItem("one.group", 1), gsItem("two.group", 1)}, nil
	}
	f.set(func(f *gsFake) { f.now = f.now.Add(groupSearchTTL) })
	done := make(chan int, 1)
	go func() {
		_, total, err := x.search("group", 1, 50)
		if err != nil {
			total = -1
		}
		done <- total
	}()
	select {
	case <-entered:
	case <-time.After(testWait):
		close(release)
		t.Fatal("the rebuild did not start")
	}
	if _, total := gsNames(t, x, "group", 1, 50); total != 1 {
		t.Errorf("search during the rebuild: total %d, want the old snapshot (1)", total)
	}
	close(release)
	select {
	case total := <-done:
		if total != 2 {
			t.Errorf("rebuilding search: total %d, want 2", total)
		}
	case <-time.After(testWait):
		t.Fatal("the rebuilding search did not return")
	}
	if _, total := gsNames(t, x, "group", 1, 50); total != 2 {
		t.Errorf("after the rebuild: total %d, want 2", total)
	}
}

// gsGroup inserts a group with the given name, active flag and NULL counters.
func gsGroup(t *testing.T, name string, active bool) {
	t.Helper()
	if _, err := database.RetryableExec(w0DB(t).GetMainDB(),
		"INSERT INTO newsgroups(name, description, last_article, message_count, active, hierarchy) VALUES (?, 'gs description', NULL, NULL, ?, ?)",
		name, active, database.ExtractHierarchyFromGroupName(name)); err != nil {
		t.Fatal(err)
	}
}

func TestGroupSearchLoadActiveOnly(t *testing.T) {
	seq := w0Seq.Add(1)
	active, inactive := fmt.Sprintf("gsload.a%d", seq), fmt.Sprintf("gsload.i%d", seq)
	gsGroup(t, active, true)
	gsGroup(t, inactive, false)
	items, err := loadGroupSearchItems(w0DB(t).GetMainDB())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, it := range items {
		switch it.name {
		case active:
			found = true
			if it.messageCount != 0 || it.lastArticle != 0 || it.description != "gs description" || it.lower != active {
				t.Errorf("active group read as %+v", it)
			}
		case inactive:
			t.Errorf("inactive group %s is in the snapshot", inactive)
		}
	}
	if !found {
		t.Errorf("active group %s with NULL counters is not in the snapshot", active)
	}
}

// TestGroupSearchMidNameSubstring: /groups?q= lists the groups whose names contain the term
// anywhere (the former search matched prefixes only, and /groups ignored q).
func TestGroupSearchMidNameSubstring(t *testing.T) {
	seq := w0Seq.Add(1)
	hit, miss := fmt.Sprintf("gsmid.x%d.middle.end", seq), fmt.Sprintf("gsmid.x%d.other.end", seq)
	gsGroup(t, hit, true)
	gsGroup(t, miss, true)
	w0Srv.groupSearch.invalidate()
	for _, path := range []string{"/groups", "/groups/"} {
		path += "?" + url.Values{"q": {fmt.Sprintf("X%d.MIDDLE", seq)}}.Encode()
		rec := w0Do(t, w0Req{Path: path})
		body := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d", path, rec.Code)
		}
		if !strings.Contains(body, `href="/groups/`+hit+`/threads"`) || strings.Contains(body, miss) {
			t.Errorf("GET %s: want %s listed and %s not", path, hit, miss)
		}
		if !strings.Contains(body, "Groups matching") || !strings.Contains(body, `<span class="pl-badge">1</span> group found`) {
			t.Errorf("GET %s: heading or count missing: %.2000q", path, body)
		}
	}
	// No match: the empty state and the way back to all groups.
	rec := w0Do(t, w0Req{Path: "/groups?q=gsnothingmatches"})
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "No group name contains") || !strings.Contains(body, `href="/groups">Show all groups`) {
		t.Errorf("no match: status %d, body lacks the empty state: %.2000q", rec.Code, body)
	}
}

func TestGroupSearchPagerKeepsQuery(t *testing.T) {
	seq := w0Seq.Add(1)
	for i := range 55 {
		gsGroup(t, fmt.Sprintf("gspage%d.n%02d", seq, i), true)
	}
	w0Srv.groupSearch.invalidate()
	q := fmt.Sprintf("gspage%d", seq)
	rec := w0Do(t, w0Req{Path: "/groups?q=" + q})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	if got := strings.Count(body, `href="/groups/`+q+`.n`); got != 50 {
		t.Errorf("page 1 lists %d groups, want 50", got)
	}
	next := "?q=" + q + "&page=2"
	if got, want := sitePagesHrefs(body, "?q="), []string{next, next, next, next}; !reflect.DeepEqual(got, want) {
		t.Errorf("pager hrefs %q, want %q (Next and Last, above and below the list)", got, want)
	}
	rec = w0Do(t, w0Req{Path: "/groups?q=" + q + "&page=2"})
	if got := strings.Count(rec.Body.String(), `href="/groups/`+q+`.n`); rec.Code != http.StatusOK || got != 5 {
		t.Errorf("page 2: status %d, %d groups; want 200, 5", rec.Code, got)
	}
	rec = w0Do(t, w0Req{Path: "/groups?q=" + q + "&page=99"})
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "past the last one") {
		t.Errorf("page 99: status %d, body lacks the past-the-end note", rec.Code)
	}
}

func TestGroupSearchHostileQueryEscaped(t *testing.T) {
	const evil = `"><script>alert(1)</script>`
	rec := w0Do(t, w0Req{Path: "/groups?" + url.Values{"q": {evil}}.Encode()})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<script>alert(1)") {
		t.Errorf("page contains the raw query")
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") || !strings.Contains(body, `value="&#34;&gt;&lt;script&gt;`) {
		t.Errorf("page lacks the escaped query in the heading or the filter field: %.3000q", body)
	}
}

func TestGroupSearchBadTerms(t *testing.T) {
	for _, q := range []string{strings.Repeat("a*", database.MaxNewsgroupSearchWildcards+1), strings.Repeat("x", maxGroupSearchTerm+1)} {
		rec := w0Do(t, w0Req{Path: "/groups?" + url.Values{"q": {q}}.Encode()})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("q of %d bytes: status %d, want 400", len(q), rec.Code)
		}
	}
	// A blank q is the plain listing.
	rec := w0Do(t, w0Req{Path: "/groups?q=%20%20"})
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "<h1>Newsgroups</h1>") {
		t.Errorf("blank q: status %d, not the plain listing", rec.Code)
	}
}

func TestGroupSearchOldSearchRedirects(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"/search?q=x", "/groups?q=x"},
		{"/search", "/groups"},
		{"/search/", "/groups"},
		{"/search?q=%20", "/groups"},
		{"/search/?q=a+b%26c&searchType=groups&page=2", "/groups?q=a+b%26c"},
	} {
		rec := w0Do(t, w0Req{Path: tc.path})
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != tc.want {
			t.Errorf("GET %s: %d to %q, want 301 to %q", tc.path, rec.Code, rec.Header().Get("Location"), tc.want)
		}
	}
	// The top bar search goes to the group listing.
	body := w0Do(t, w0Req{Path: "/SiteHelp"}).Body.String()
	if !strings.Contains(body, `<form class="pl-search" role="search" action="/groups" method="get">`) {
		t.Error("the top bar search form does not post to /groups")
	}
}
