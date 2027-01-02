package web

// Tests of plan group-search-cache: the result cache of /groups?q= (hits, pages, LRU, TTL on an
// injected clock, size 0, resizing, key normalization, errors, the memory bound, invalidation,
// parallel searches) and its two admin settings.
//
// Identifiers use the gsc / TestGroupSearchCache prefix. No test sleeps or reads the wall clock:
// the index runs on gsFake.clock.

import (
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

const gscTTL = 60 * time.Minute

// gscIndex returns an index on f with the result cache set to size entries and ttl.
func gscIndex(f *gsFake, size int, ttl time.Duration) *groupSearchIndex {
	x := newGroupSearchIndex(f.load)
	x.now = f.clock
	x.cache.setLimits(size, ttl)
	return x
}

// gscItems returns n groups "<prefix>.gNNNN" with message counts that make the order
// non-trivial (count descending, then name).
func gscItems(prefix string, n int) []groupSearchItem {
	items := make([]groupSearchItem, 0, n)
	for i := range n {
		it := gsItem(fmt.Sprintf("%s.g%04d", prefix, i), int64(i%7))
		it.description = fmt.Sprintf("description %d", i)
		it.lastArticle = int64(i)
		items = append(items, it)
	}
	return items
}

func gscSearch(t *testing.T, x *groupSearchIndex, term string, page int) ([]*models.Newsgroup, int) {
	t.Helper()
	out, total, err := x.search(term, page, 50)
	if err != nil {
		t.Fatalf("search(%q, %d): %v", term, page, err)
	}
	return out, total
}

// gscCount runs fn and returns how many cache hits and misses it caused.
func gscCount(x *groupSearchIndex, fn func()) (hits, misses uint64) {
	before := x.cache.stats()
	fn()
	after := x.cache.stats()
	return after.Hits - before.Hits, after.Misses - before.Misses
}

// TestGroupSearchCacheHitSamePage: a cached answer equals the scan of an index without cache,
// for every page of a term, page 2 and later included, and needs no load.
func TestGroupSearchCacheHitSamePage(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: gscItems("hit", 120)}
	x, plain := gscIndex(f, 50, gscTTL), gsIndex(f)
	for _, term := range []string{"hit", "*.g00*", "HIT.G01"} {
		for _, page := range []int{1, 2, 3, 4, 99} {
			want, wantTotal := gscSearch(t, plain, term, page)
			for round := range 2 {
				var got []*models.Newsgroup
				var total int
				hits, misses := gscCount(x, func() { got, total = gscSearch(t, x, term, page) })
				if !reflect.DeepEqual(got, want) || total != wantTotal {
					t.Fatalf("%q page %d round %d: %d groups (total %d), want %d (total %d)", term, page, round, len(got), total, len(want), wantTotal)
				}
				// The first search of a term scans; every later one, any page, is a hit.
				wantHit := round == 1 || page != 1
				if (hits == 1) != wantHit || hits+misses != 1 {
					t.Errorf("%q page %d round %d: %d hits, %d misses; want a hit = %v", term, page, round, hits, misses, wantHit)
				}
			}
		}
	}
	if f.loads != 2 { // one each for x and plain
		t.Errorf("%d loads, want 2", f.loads)
	}
}

// TestGroupSearchCacheServesUntilTTL: a cached term keeps its answer while the snapshot is
// rebuilt with other groups, and is searched again once it is older than the TTL.
func TestGroupSearchCacheServesUntilTTL(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: gscItems("ttl", 3)}
	x := gscIndex(f, 50, 10*time.Minute)
	if _, total := gscSearch(t, x, "ttl", 1); total != 3 {
		t.Fatalf("first search: total %d, want 3", total)
	}
	f.set(func(f *gsFake) {
		f.items = gscItems("ttl", 5)
		f.now = f.now.Add(10*time.Minute - time.Second) // past groupSearchTTL: a scan would rebuild
	})
	if _, total := gscSearch(t, x, "ttl", 1); total != 3 || f.loads != 1 {
		t.Fatalf("within the TTL: total %d, loads %d; want the cached 3, 1 load", total, f.loads)
	}
	f.set(func(f *gsFake) { f.now = f.now.Add(time.Second) })
	if _, total := gscSearch(t, x, "ttl", 1); total != 5 || f.loads != 2 {
		t.Fatalf("at the TTL: total %d, loads %d; want 5 from a new snapshot, 2 loads", total, f.loads)
	}
	if st := x.cache.stats(); st.Entries != 1 || st.Hits != 1 || st.Misses != 2 {
		t.Errorf("stats %+v, want 1 entry, 1 hit, 2 misses", st)
	}

	// A shorter TTL applies to the entries already cached.
	f.set(func(f *gsFake) { f.now = f.now.Add(5 * time.Minute) })
	x.cache.setLimits(50, 5*time.Minute)
	if hits, _ := gscCount(x, func() { gscSearch(t, x, "ttl", 1) }); hits != 0 {
		t.Errorf("entry of 5 minutes after the TTL became 5 minutes: a hit, want a miss")
	}
}

// TestGroupSearchCacheLRU: at size N, storing term N+1 evicts the least recently used term.
func TestGroupSearchCacheLRU(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: append(append(gscItems("a", 2), gscItems("b", 2)...), gscItems("c", 2)...)}
	x := gscIndex(f, 2, gscTTL)
	hit := func(term string) bool {
		t.Helper()
		hits, _ := gscCount(x, func() { gscSearch(t, x, term, 1) })
		return hits == 1
	}
	for _, step := range []struct {
		term string
		hit  bool
	}{
		{"a.", false}, {"b.", false}, // [b a]
		{"a.", true},  // [a b]: a used last
		{"c.", false}, // [c a]: b, the least recently used, goes
		{"a.", true},  // [a c]
		{"b.", false}, // [b a]: c goes
		{"c.", false}, // [c b]: a goes
		{"b.", true},
	} {
		if got := hit(step.term); got != step.hit {
			t.Fatalf("search %q: hit %v, want %v", step.term, got, step.hit)
		}
	}
	if st := x.cache.stats(); st.Entries != 2 {
		t.Errorf("%d entries at size 2", st.Entries)
	}
}

// TestGroupSearchCacheResize: a smaller size drops the oldest entries at once; size 0 turns the
// cache off (nothing stored, nothing counted) and a size above 0 turns it on again.
func TestGroupSearchCacheResize(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: gscItems("rs", 50)}
	x := gscIndex(f, 50, gscTTL)
	terms := []string{"g000", "g001", "g002", "g003", "g004"}
	for _, term := range terms {
		gscSearch(t, x, term, 1)
	}
	x.cache.setLimits(2, gscTTL)
	if st := x.cache.stats(); st.Entries != 2 {
		t.Fatalf("after resizing to 2: %d entries", st.Entries)
	}
	// The 2 newest stay (searched first, so no new entry evicts them before the check).
	for _, tc := range []struct {
		term string
		hit  bool
	}{{"g004", true}, {"g003", true}, {"g000", false}} {
		if hits, _ := gscCount(x, func() { gscSearch(t, x, tc.term, 1) }); (hits == 1) != tc.hit {
			t.Errorf("%q after resizing to 2: hit %v, want %v", tc.term, hits == 1, tc.hit)
		}
	}

	x.cache.setLimits(0, gscTTL)
	before := x.cache.stats()
	if before.Entries != 0 {
		t.Fatalf("size 0: %d entries left", before.Entries)
	}
	plain := gsIndex(f)
	for range 3 {
		got, total := gscSearch(t, x, "rs.g001", 1)
		want, wantTotal := gscSearch(t, plain, "rs.g001", 1)
		if !reflect.DeepEqual(got, want) || total != wantTotal {
			t.Fatalf("size 0: %v (total %d), want %v (total %d)", got, total, want, wantTotal)
		}
	}
	if st := x.cache.stats(); st.Entries != 0 || st.Hits != before.Hits || st.Misses != before.Misses {
		t.Errorf("size 0: stats %+v, want no entries and the counters of %+v", st, before)
	}
	x.cache.setLimits(1, gscTTL)
	gscSearch(t, x, "rs.g001", 1)
	if hits, _ := gscCount(x, func() { gscSearch(t, x, "rs.g001", 1) }); hits != 1 {
		t.Errorf("size 1 after 0: no hit")
	}
}

// TestGroupSearchCacheKey: terms that compile to the same glob share an entry; plain and wild
// terms never do.
func TestGroupSearchCacheKey(t *testing.T) {
	for _, tc := range []struct{ term, key string }{
		{"comp.lang", "comp.lang"},
		{"  COMP.Lang ", "comp.lang"},
		{"comp.*", "comp.*"},
		{"COMP.%%", "comp.*"},
		{"comp.*%*", "comp.*"},
		{"*.go", "*.go"},
		{"%lang%go%", "*lang*go*"},
		{"*", "**"},
		{"%%", "**"},
		{"a*b", "a*b"},
		{"", ""},
	} {
		g, err := compileGroupGlob(tc.term)
		if err != nil {
			t.Fatalf("compileGroupGlob(%q): %v", tc.term, err)
		}
		if got := g.key(); got != tc.key {
			t.Errorf("key(%q) = %q, want %q", tc.term, got, tc.key)
		}
	}

	f := &gsFake{now: time.Unix(1e9, 0), items: gscItems("key", 10)}
	x := gscIndex(f, 50, gscTTL)
	gscSearch(t, x, "KEY.*", 1)
	for _, term := range []string{"key.%", " key.** ", "Key.%*"} {
		if hits, _ := gscCount(x, func() { gscSearch(t, x, term, 1) }); hits != 1 {
			t.Errorf("%q after KEY.*: miss, want a hit on the shared entry", term)
		}
	}
	if hits, _ := gscCount(x, func() { gscSearch(t, x, "key.", 1) }); hits != 0 {
		t.Errorf("plain term key. after KEY.*: a hit, want its own entry")
	}
	if st := x.cache.stats(); st.Entries != 2 {
		t.Errorf("%d entries, want 2", st.Entries)
	}
}

// TestGroupSearchCacheErrorsNotCached: refused terms store nothing and keep their errors.
func TestGroupSearchCacheErrorsNotCached(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: gscItems("err", 3)}
	x := gscIndex(f, 50, gscTTL)
	bad := []string{strings.Repeat("a*", database.MaxNewsgroupSearchWildcards+1), strings.Repeat("x", maxGroupSearchTerm+1)}
	for range 2 {
		for _, term := range bad {
			if _, _, err := x.search(term, 1, 50); err == nil {
				t.Fatalf("search of %d bytes: no error", len(term))
			}
		}
	}
	// A failed first load is not cached either.
	f2 := &gsFake{now: time.Unix(1e9, 0), err: fmt.Errorf("boom")}
	x2 := gscIndex(f2, 50, gscTTL)
	if _, _, err := x2.search("err", 1, 50); err == nil {
		t.Fatal("search without a snapshot: no error")
	}
	if st, st2 := x.cache.stats(), x2.cache.stats(); st.Entries != 0 || st2.Entries != 0 {
		t.Errorf("entries after errors: %d and %d, want 0", st.Entries, st2.Entries)
	}
}

// TestGroupSearchCacheMemoryBound: a broad term keeps only groupSearchCacheMaxHits matches
// (pages past them are scanned and still right), and the accounted bytes never pass maxBytes;
// an entry larger than the whole budget is not stored.
func TestGroupSearchCacheMemoryBound(t *testing.T) {
	const n = 5000
	f := &gsFake{now: time.Unix(1e9, 0), items: gscItems("wide", n)}
	x, plain := gscIndex(f, 50, gscTTL), gsIndex(f)
	gscSearch(t, x, "*", 1)
	x.cache.mu.Lock()
	e := x.cache.byKey["**"].Value.(*groupSearchEntry)
	kept, total, bytes := len(e.hits), e.total, x.cache.bytes
	x.cache.mu.Unlock()
	if kept != groupSearchCacheMaxHits || total != n {
		t.Fatalf("broad term keeps %d of %d matches, want %d of %d", kept, total, groupSearchCacheMaxHits, n)
	}
	if bytes > groupSearchCacheMaxBytes || bytes < groupSearchCacheMaxHits*groupSearchHitBytes {
		t.Errorf("accounted %d bytes for %d hits", bytes, kept)
	}
	lastKept := groupSearchCacheMaxHits / 50
	for _, tc := range []struct {
		page int
		hit  bool
	}{{1, true}, {lastKept, true}, {lastKept + 1, false}, {n / 50, false}, {n/50 + 1, true}} {
		want, wantTotal := gscSearch(t, plain, "*", tc.page)
		var got []*models.Newsgroup
		var gotTotal int
		hits, _ := gscCount(x, func() { got, gotTotal = gscSearch(t, x, "*", tc.page) })
		if !reflect.DeepEqual(got, want) || gotTotal != wantTotal {
			t.Errorf("page %d: %d groups (total %d), want %d (total %d)", tc.page, len(got), gotTotal, len(want), wantTotal)
		}
		if (hits == 1) != tc.hit {
			t.Errorf("page %d: hit %v, want %v", tc.page, hits == 1, tc.hit)
		}
	}

	// A small budget: entries are evicted to stay under it, a too large one is not stored.
	x.cache.clear()
	x.cache.mu.Lock()
	x.cache.maxBytes = 3 * (groupSearchCacheEntryBytes + 64*groupSearchHitBytes)
	x.cache.mu.Unlock()
	for i := range 40 {
		gscSearch(t, x, fmt.Sprintf("wide.g%03d", i), 1) // 10 matches each
		if st := x.cache.stats(); st.Bytes > x.cache.maxBytes || st.Entries == 0 {
			t.Fatalf("term %d: %d bytes in %d entries, budget %d", i, st.Bytes, st.Entries, x.cache.maxBytes)
		}
	}
	before := x.cache.stats()
	gscSearch(t, x, "*", 1)
	if st := x.cache.stats(); st.Entries != before.Entries || st.Bytes != before.Bytes {
		t.Errorf("entry larger than the budget changed the cache: %+v, was %+v", st, before)
	}
}

// TestGroupSearchCacheHitSize: groupSearchHitBytes is not below the real size of a hit.
func TestGroupSearchCacheHitSize(t *testing.T) {
	if size := int(unsafe.Sizeof(groupSearchHit{})); size > groupSearchHitBytes {
		t.Errorf("groupSearchHit is %d bytes, groupSearchHitBytes %d", size, groupSearchHitBytes)
	}
}

// TestGroupSearchCacheInvalidate: invalidate drops the entries, and a search whose snapshot was
// taken before an invalidate does not store its result.
func TestGroupSearchCacheInvalidate(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: gscItems("inv", 3)}
	x := gscIndex(f, 50, gscTTL)
	gscSearch(t, x, "inv", 1)
	gscSearch(t, x, "inv.g0001", 1)
	x.invalidate()
	if st := x.cache.stats(); st.Entries != 0 || st.Bytes != 0 {
		t.Fatalf("after invalidate: %+v, want empty", st)
	}

	// The admin changes a group while a search loads the snapshot: the snapshot is of the old
	// generation, so its result must not be cached past the change.
	load := x.load
	x.load = func() ([]groupSearchItem, error) {
		items, err := load()
		x.invalidate()
		return items, err
	}
	gscSearch(t, x, "inv", 1)
	if st := x.cache.stats(); st.Entries != 0 {
		t.Fatalf("result of a snapshot from before an invalidate was cached (%d entries)", st.Entries)
	}
	x.load = load
	gscSearch(t, x, "inv", 1)
	if st := x.cache.stats(); st.Entries != 1 {
		t.Errorf("after the next rebuild: %d entries, want 1", st.Entries)
	}
	var nilIndex *groupSearchIndex
	nilIndex.invalidate() // a server without an index: no panic
}

// TestGroupSearchCacheKeyOwnMemory: the stored key is a copy, not a part of the request's
// term (TrimSpace and ToLower return parts of their input), so an entry does not keep a large
// query string alive while it is charged len(key) bytes.
func TestGroupSearchCacheKeyOwnMemory(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: gscItems("own", 3)}
	x := gscIndex(f, 50, gscTTL)
	term := strings.Repeat(" ", 1<<16) + "own.g0001" + strings.Repeat(" ", 1<<16)
	if _, total := gscSearch(t, x, term, 1); total != 1 {
		t.Fatalf("total %d, want 1", total)
	}
	x.cache.mu.Lock()
	var stored []string
	for el := x.cache.lru.Front(); el != nil; el = el.Next() {
		stored = append(stored, el.Value.(*groupSearchEntry).key)
	}
	for k := range x.cache.byKey {
		stored = append(stored, k)
	}
	x.cache.mu.Unlock()
	if len(stored) != 2 {
		t.Fatalf("stored keys %q, want one entry", stored)
	}
	lo := uintptr(unsafe.Pointer(unsafe.StringData(term)))
	for _, k := range stored {
		if k != "own.g0001" {
			t.Fatalf("stored key %q", k)
		}
		if p := uintptr(unsafe.Pointer(unsafe.StringData(k))); p >= lo && p < lo+uintptr(len(term)) {
			t.Errorf("stored key shares the memory of the %d-byte term", len(term))
		}
	}
}

// TestGroupSearchCacheFailedRebuildNotCached: after an invalidate (an admin change) a failed
// rebuild keeps answering from the old items, but those results are not cached under the new
// generation: the next successful rebuild shows the change.
func TestGroupSearchCacheFailedRebuildNotCached(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: gscItems("fail", 2)}
	x := gscIndex(f, 50, gscTTL)
	if _, total := gscSearch(t, x, "fail", 1); total != 2 {
		t.Fatalf("first search: total %d, want 2", total)
	}
	f.set(func(f *gsFake) { f.items, f.err = gscItems("fail", 1), fmt.Errorf("boom") })
	x.invalidate()
	for range 2 {
		if _, total := gscSearch(t, x, "fail", 1); total != 2 {
			t.Fatalf("failed rebuild: total %d, want the old items (2)", total)
		}
	}
	if st := x.cache.stats(); st.Entries != 0 {
		t.Fatalf("results of the old items after a failed rebuild were cached (%d entries)", st.Entries)
	}
	f.set(func(f *gsFake) { f.err = nil; f.now = f.now.Add(groupSearchTTL) })
	if _, total := gscSearch(t, x, "fail", 1); total != 1 {
		t.Errorf("after the next successful rebuild: total %d, want the changed list (1)", total)
	}
	if st := x.cache.stats(); st.Entries != 1 {
		t.Errorf("after the successful rebuild: %d entries, want 1", st.Entries)
	}
}

// TestGroupSearchCacheStaleSnapshotNotCached: a search that gets the stale snapshot while
// another search rebuilds it answers from it but does not cache that answer.
func TestGroupSearchCacheStaleSnapshotNotCached(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: []groupSearchItem{gsItem("one.group", 1)}}
	x := gscIndex(f, 50, gscTTL)
	if _, total := gscSearch(t, x, "group", 1); total != 1 {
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
		_, total, err := x.search("two.", 1, 50)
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
	if _, total := gscSearch(t, x, ".group", 1); total != 1 {
		t.Errorf("search during the rebuild: total %d, want the stale snapshot (1)", total)
	}
	if st := x.cache.stats(); st.Entries != 1 {
		t.Errorf("during the rebuild: %d entries, want 1 (the answer of the stale snapshot is not cached)", st.Entries)
	}
	close(release)
	select {
	case total := <-done:
		if total != 1 {
			t.Errorf("rebuilding search for two.: total %d, want 1", total)
		}
	case <-time.After(testWait):
		t.Fatal("the rebuilding search did not return")
	}
	if _, total := gscSearch(t, x, ".group", 1); total != 2 {
		t.Errorf("after the rebuild: total %d, want 2 (not the stale answer)", total)
	}
}

// TestGroupSearchCacheParallel: parallel searches, invalidates and resizes give the right
// answers (run with -race).
func TestGroupSearchCacheParallel(t *testing.T) {
	f := &gsFake{now: time.Unix(1e9, 0), items: gscItems("par", 300)}
	x, plain := gscIndex(f, 4, gscTTL), gsIndex(f)
	terms := []string{"par", "g01", "*.g02*", "par.g0", "*7", "g1"}
	type answer struct {
		names []string
		total int
	}
	names := func(groups []*models.Newsgroup) []string {
		var out []string
		for _, g := range groups {
			out = append(out, g.Name)
		}
		return out
	}
	want := map[string]answer{}
	for _, term := range terms {
		for page := 1; page <= 7; page++ {
			out, total := gscSearch(t, plain, term, page)
			want[fmt.Sprintf("%s/%d", term, page)] = answer{names(out), total}
		}
	}
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 300 {
				term, page := terms[(w+i)%len(terms)], 1+(w*i)%7
				out, total, err := x.search(term, page, 50)
				if got, exp := (answer{names(out), total}), want[fmt.Sprintf("%s/%d", term, page)]; err != nil || !reflect.DeepEqual(got, exp) {
					select {
					case errs <- fmt.Sprintf("%q page %d: %v (total %d), err %v; want %v (total %d)", term, page, got.names, got.total, err, exp.names, exp.total):
					default:
					}
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 200 {
			if i%3 == 0 {
				x.invalidate()
			}
			x.cache.setLimits(i%5, gscTTL)
			_ = x.cache.stats()
		}
	}()
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

// TestGroupSearchCacheAdminSettings: the two settings are saved within their bounds only, take
// effect at once (a smaller size drops entries before the next search), and the settings tab
// shows them.
func TestGroupSearchCacheAdminSettings(t *testing.T) {
	db := w0DB(t)
	for _, key := range []string{config.CFG_KEY_GROUPSEARCH_CACHE_SIZE, config.CFG_KEY_GROUPSEARCH_CACHE_TTL} {
		old, err := db.GetConfigValue(key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.SetConfigValue(key, old); err != nil {
				t.Errorf("restoring %s: %v", key, err)
			}
			w0Srv.applyGroupSearchCacheSettings()
		})
	}
	_, cookie := w0NewUser(t, true)
	post := func(field, value string) (string, string) {
		t.Helper()
		resp, success, failure := adfOptPost(t, cookie, "/admin/settings", url.Values{"setting": {field}, field: {value}})
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("POST %s=%q: status %d, want 303", field, value, resp.StatusCode)
		}
		return success, failure
	}
	stored := func(key string) string {
		t.Helper()
		v, err := db.GetConfigValue(key)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	if success, failure := post(config.FORM_FIELD_GROUPSEARCH_CACHE_SIZE, "50"); failure != "" || !strings.Contains(success, "last 50 searches") {
		t.Fatalf("size 50: success=%q error=%q", success, failure)
	}
	w0Srv.groupSearch.invalidate()
	for i := range 3 {
		w0Do(t, w0Req{Path: fmt.Sprintf("/groups?q=gscsettings%d", i)})
	}
	if st := w0Srv.groupSearch.cache.stats(); st.Entries != 3 {
		t.Fatalf("after 3 searches at size 50: %d entries", st.Entries)
	}
	if success, failure := post(config.FORM_FIELD_GROUPSEARCH_CACHE_SIZE, "1"); failure != "" || success == "" {
		t.Fatalf("size 1: success=%q error=%q", success, failure)
	}
	if st := w0Srv.groupSearch.cache.stats(); st.Entries != 1 {
		t.Errorf("right after saving size 1: %d entries, want 1 (no restart, no search needed)", st.Entries)
	}
	for _, bad := range []string{"-1", strconv.Itoa(config.GroupSearchCacheSizeLimit + 1), "x", ""} {
		if success, failure := post(config.FORM_FIELD_GROUPSEARCH_CACHE_SIZE, bad); success != "" || failure == "" {
			t.Errorf("size %q: success=%q error=%q, want an error", bad, success, failure)
		}
		if v := stored(config.CFG_KEY_GROUPSEARCH_CACHE_SIZE); v != "1" {
			t.Errorf("size %q replaced the stored value with %q", bad, v)
		}
	}
	if success, failure := post(config.FORM_FIELD_GROUPSEARCH_CACHE_SIZE, "0"); failure != "" || !strings.Contains(success, "disabled") {
		t.Errorf("size 0: success=%q error=%q", success, failure)
	}
	if st := w0Srv.groupSearch.cache.stats(); st.Entries != 0 {
		t.Errorf("after saving size 0: %d entries", st.Entries)
	}
	w0Do(t, w0Req{Path: "/groups?q=gscsettingsoff"})
	if st := w0Srv.groupSearch.cache.stats(); st.Entries != 0 {
		t.Errorf("search at size 0 stored %d entries", st.Entries)
	}

	for _, bad := range []string{"0", strconv.Itoa(config.GroupSearchCacheTTLMaxLimit + 1), "1.5", ""} {
		if success, failure := post(config.FORM_FIELD_GROUPSEARCH_CACHE_TTL, bad); success != "" || failure == "" {
			t.Errorf("TTL %q: success=%q error=%q, want an error", bad, success, failure)
		}
	}
	if success, failure := post(config.FORM_FIELD_GROUPSEARCH_CACHE_TTL, "7"); failure != "" || !strings.Contains(success, "7 minutes") {
		t.Errorf("TTL 7: success=%q error=%q", success, failure)
	}
	if v := stored(config.CFG_KEY_GROUPSEARCH_CACHE_TTL); v != "7" {
		t.Errorf("stored TTL %q, want 7", v)
	}
	w0Srv.groupSearch.cache.mu.Lock()
	ttl := w0Srv.groupSearch.cache.ttl
	w0Srv.groupSearch.cache.mu.Unlock()
	if ttl != 7*time.Minute {
		t.Errorf("cache TTL %v after saving 7, want 7m", ttl)
	}

	body := w0Do(t, w0Req{Path: "/admin?tab=settings", Cookies: []*http.Cookie{cookie}}).Body.String()
	for _, want := range []string{
		`name="setting" value="` + config.FORM_FIELD_GROUPSEARCH_CACHE_SIZE + `"`,
		`name="` + config.FORM_FIELD_GROUPSEARCH_CACHE_SIZE + `"`,
		`value="0" min="0" max="` + strconv.Itoa(config.GroupSearchCacheSizeLimit) + `"`,
		`name="` + config.FORM_FIELD_GROUPSEARCH_CACHE_TTL + `"`,
		`value="7" min="` + strconv.Itoa(config.GroupSearchCacheTTLMinLimit) + `" max="` + strconv.Itoa(config.GroupSearchCacheTTLMaxLimit) + `"`,
		"<code>off</code>", "<code>7 minutes</code>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("settings tab lacks %q", want)
		}
	}
}
