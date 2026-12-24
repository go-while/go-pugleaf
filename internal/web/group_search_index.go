package web

// Group name search of /groups?q= (plan web-group-search): the names of the active groups are
// matched in memory against a snapshot of the main DB, rebuilt when it is older than
// groupSearchTTL, instead of a LIKE '%term%' query that scans the newsgroups table on every
// request.

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// groupSearchTTL is how long a snapshot of the active groups answers searches before the next
// search rebuilds it. New, renamed or (de)activated groups show up in the search within it.
const groupSearchTTL = 5 * time.Minute

// maxGroupSearchTerm bounds the length of a search term in bytes (after trimming).
const maxGroupSearchTerm = 200

// errGroupSearchTermTooLong is returned for a term longer than maxGroupSearchTerm.
var errGroupSearchTermTooLong = fmt.Errorf("search term is longer than %d bytes", maxGroupSearchTerm)

// groupGlob is a compiled search term: the lower-cased literal parts between the wildcards.
// Without a wildcard the term matches anywhere in the name (*term*); with one it is anchored at
// both ends, so "comp.*" is a prefix and "*.test" a suffix search.
type groupGlob struct {
	parts       []string // literal parts in order, never empty strings when wild
	wild        bool     // the term had at least one wildcard
	anchorStart bool     // wild and the term does not start with a wildcard
	anchorEnd   bool     // wild and the term does not end with a wildcard
}

// compileGroupGlob compiles a search term. '*' and '%' are wildcards (a run of them counts as
// one, at most database.MaxNewsgroupSearchWildcards, else database.ErrTooManyWildcards); every
// other byte ('_', '\', '.') is literal. Matching is case-insensitive. The term is trimmed; an
// empty term matches every name.
func compileGroupGlob(term string) (*groupGlob, error) {
	term = strings.TrimSpace(term)
	if len(term) > maxGroupSearchTerm {
		return nil, errGroupSearchTermTooLong
	}
	term = strings.ToLower(term)
	if !strings.ContainsAny(term, "*%") {
		return &groupGlob{parts: []string{term}}, nil
	}
	isWild := func(c byte) bool { return c == '*' || c == '%' }
	g := &groupGlob{wild: true}
	wilds, start := 0, 0
	for i := 0; i < len(term); i++ {
		if !isWild(term[i]) {
			continue
		}
		if i > start {
			g.parts = append(g.parts, term[start:i])
		}
		if i == 0 || !isWild(term[i-1]) { // the first wildcard of a run
			wilds++
			if wilds > database.MaxNewsgroupSearchWildcards {
				return nil, database.ErrTooManyWildcards
			}
		}
		start = i + 1
	}
	if start < len(term) {
		g.parts = append(g.parts, term[start:])
	}
	g.anchorStart = !isWild(term[0])
	g.anchorEnd = !isWild(term[len(term)-1])
	return g, nil
}

// match reports whether the lower-cased name matches. Each literal part is searched once,
// leftmost after the previous one (greedy is exact for '*'-only globs): linear in the name per
// part, no backtracking.
func (g *groupGlob) match(lower string) bool {
	if !g.wild {
		return strings.Contains(lower, g.parts[0])
	}
	s, parts := lower, g.parts
	if g.anchorStart && len(parts) > 0 {
		if !strings.HasPrefix(s, parts[0]) {
			return false
		}
		s, parts = s[len(parts[0]):], parts[1:]
	}
	if g.anchorEnd && len(parts) > 0 {
		last := parts[len(parts)-1]
		if !strings.HasSuffix(s, last) {
			return false
		}
		s, parts = s[:len(s)-len(last)], parts[:len(parts)-1]
	}
	for _, p := range parts {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return true
}

// key returns the result cache key of the glob: the trimmed, lower-cased term with every run of
// wildcards ('*' or '%') written as one '*', so terms that compile to the same glob share an
// entry. A plain term has no '*' and a wild key always has one, so the two kinds never collide.
func (g *groupGlob) key() string {
	if !g.wild {
		return g.parts[0]
	}
	var b strings.Builder
	if !g.anchorStart {
		b.WriteByte('*')
	}
	b.WriteString(strings.Join(g.parts, "*"))
	if !g.anchorEnd {
		b.WriteByte('*')
	}
	return b.String()
}

// groupSearchItem is one active group of a snapshot.
type groupSearchItem struct {
	name         string
	lower        string // strings.ToLower(name); shares name's bytes when name has no upper case
	description  string
	messageCount int64
	lastArticle  int64
}

// groupSearchSnapshot is an immutable list of the active groups, sorted by message count
// descending, then name ascending (the order of the former SQL search).
type groupSearchSnapshot struct {
	at    time.Time
	gen   uint64 // groupSearchIndex.gen when the build started
	items []groupSearchItem
	// fallback: a failed rebuild re-labelled the previous items with at and gen (so the next
	// rebuild waits for ttl); the items are older than at and maybe from before an invalidate,
	// so results cut from them are not cached.
	fallback bool
}

// groupSearchIndex serves group name searches from a snapshot. The first search builds it
// (searches wait for that build); a snapshot older than ttl, or one taken before invalidate,
// is rebuilt by the search that notices it, while concurrent searches keep using the old
// snapshot. There is no background goroutine: nothing runs between searches.
type groupSearchIndex struct {
	load func() ([]groupSearchItem, error) // reads the active groups (any order)
	now  func() time.Time
	ttl  time.Duration

	snap  atomic.Pointer[groupSearchSnapshot]
	gen   atomic.Uint64
	build sync.Mutex // held by the one search that (re)builds the snapshot

	cache *groupSearchCache // results by term (group_search_cache.go)
}

func newGroupSearchIndex(load func() ([]groupSearchItem, error)) *groupSearchIndex {
	return &groupSearchIndex{load: load, now: time.Now, ttl: groupSearchTTL, cache: newGroupSearchCache()}
}

// invalidate makes the next search rebuild the snapshot and drops the cached results. The
// generation moves first, so a search still running on the old snapshot cannot store its result
// after the clear (groupSearchCache.put). A nil index does nothing.
func (x *groupSearchIndex) invalidate() {
	if x == nil {
		return
	}
	x.gen.Add(1)
	x.cache.clear()
}

func (x *groupSearchIndex) fresh(s *groupSearchSnapshot) bool {
	return s != nil && s.gen == x.gen.Load() && x.now().Sub(s.at) < x.ttl
}

// snapshot returns a current snapshot, rebuilding it when needed. A failed rebuild keeps the
// old snapshot (and tries again after ttl); only without any snapshot is the error returned.
func (x *groupSearchIndex) snapshot() (*groupSearchSnapshot, error) {
	cur := x.snap.Load()
	if x.fresh(cur) {
		return cur, nil
	}
	if cur == nil {
		x.build.Lock()
	} else if !x.build.TryLock() {
		return cur, nil // another search is rebuilding: answer from the old snapshot
	}
	defer x.build.Unlock()
	cur = x.snap.Load()
	if x.fresh(cur) {
		return cur, nil
	}
	gen := x.gen.Load()
	items, err := x.load()
	if err != nil {
		if cur == nil {
			return nil, err
		}
		log.Printf("[WEB]: group search: rebuild failed, keeping the snapshot of %d groups: %v", len(cur.items), err)
		x.snap.Store(&groupSearchSnapshot{at: x.now(), gen: gen, items: cur.items, fallback: true})
		return cur, nil
	}
	slices.SortFunc(items, func(a, b groupSearchItem) int {
		if c := cmp.Compare(b.messageCount, a.messageCount); c != 0 {
			return c
		}
		return strings.Compare(a.name, b.name)
	})
	s := &groupSearchSnapshot{at: x.now(), gen: gen, items: items}
	x.snap.Store(s)
	return s, nil
}

// search returns page (1-based) of the groups whose names match term, pageSize per page, and
// the number of all matches, from the result cache when it holds the term and the page, else by
// a scan of the snapshot whose result goes into the cache. Errors (never cached):
// errGroupSearchTermTooLong, database.ErrTooManyWildcards, or the load error when no snapshot
// exists yet.
func (x *groupSearchIndex) search(term string, page, pageSize int) ([]*models.Newsgroup, int, error) {
	g, err := compileGroupGlob(term)
	if err != nil {
		return nil, 0, err
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 1
	}
	key := g.key()
	if out, total, ok := x.cache.lookup(key, x.gen.Load(), x.now(), page, pageSize); ok {
		return out, total, nil
	}
	snap, err := x.snapshot()
	if err != nil {
		return nil, 0, err
	}
	// Only a fresh snapshot of real data feeds the cache: not the stale one a search gets while
	// another rebuilds, nor a fallback after a failed rebuild. So a cached result is at most
	// groupSearchTTL older than its entry, and never from before an invalidate.
	collect := !snap.fallback && x.fresh(snap) && x.cache.enabled()
	var hits []groupSearchHit // the first groupSearchCacheMaxHits matches, for the cache
	// A page past the last possible one starts after every item (no overflow of page*pageSize).
	start := len(snap.items)
	if page-1 <= len(snap.items)/pageSize {
		start = (page - 1) * pageSize
	}
	total := 0
	var out []*models.Newsgroup
	for i := range snap.items {
		it := &snap.items[i]
		if !g.match(it.lower) {
			continue
		}
		if total >= start && len(out) < pageSize {
			out = append(out, &models.Newsgroup{
				Name:         it.name,
				Description:  it.description,
				MessageCount: it.messageCount,
				LastArticle:  it.lastArticle,
				Active:       true,
			})
		}
		if collect && len(hits) < groupSearchCacheMaxHits {
			hits = append(hits, groupSearchHit{name: it.name, description: it.description, messageCount: it.messageCount, lastArticle: it.lastArticle})
		}
		total++
	}
	if collect {
		x.cache.put(key, snap.gen, &x.gen, x.now(), total, hits)
	}
	return out, total, nil
}

// activeTotals returns the number of active groups and the sum of their message counts from the
// snapshot (at most ttl old), for / and /stats; 0, 0 when no snapshot can be built.
func (x *groupSearchIndex) activeTotals() (groups int, articles int64) {
	snap, err := x.snapshot()
	if err != nil {
		log.Printf("[WEB]: group totals: %v", err)
		return 0, 0
	}
	for i := range snap.items {
		if snap.items[i].messageCount > 0 {
			articles += snap.items[i].messageCount
		}
	}
	return len(snap.items), articles
}

// query_groupSearchItems reads the active groups for the search snapshot (NULL counters of a
// group without articles read as 0).
const query_groupSearchItems = `SELECT name, description, message_count, last_article FROM newsgroups WHERE active = 1`

// loadGroupSearchItems reads the active groups of the main DB for a snapshot.
func loadGroupSearchItems(db *sql.DB) ([]groupSearchItem, error) {
	if db == nil {
		return nil, errors.New("main database is not open")
	}
	rows, err := database.RetryableQuery(db, query_groupSearchItems)
	if err != nil {
		return nil, fmt.Errorf("query active groups: %w", err)
	}
	defer rows.Close()
	var items []groupSearchItem
	for rows.Next() {
		var it groupSearchItem
		var desc sql.NullString
		var count, last sql.NullInt64
		if err := rows.Scan(&it.name, &desc, &count, &last); err != nil {
			return nil, fmt.Errorf("read active groups: %w", err)
		}
		it.lower = strings.ToLower(it.name)
		it.description, it.messageCount, it.lastArticle = desc.String, count.Int64, last.Int64
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read active groups: %w", err)
	}
	return items, nil
}
