package web

// Result cache of /groups?q= (plan group-search-cache): the last N search terms keep their
// sorted match list for at most T minutes, so a repeated term, or another page of it, is answered
// without scanning the snapshot of groupSearchIndex again. N and T are the admin settings
// GroupSearchCacheSize and GroupSearchCacheTTLMinutes (config keys in internal/config), read
// through the config cache at every search, so a change applies without a restart. There is no
// goroutine and no timer: an entry older than T is dropped by the lookup that finds it.
//
// Invalidation: groupSearchIndex.invalidate (the admin newsgroup handlers call it after a change)
// clears the cache together with the snapshot, so an admin sees the change at once. Other changes
// (groups the fetcher adds, counters) show up when the entry expires, that is within T plus the
// age of the snapshot the entry was cut from (at most groupSearchTTL: only a fresh snapshot feeds
// the cache, never the stale one a search gets while another rebuilds, nor the old items kept
// after a failed rebuild). Errors are not cached.
//
// Memory bound. Two limits keep the cache small whatever the terms and the number of groups:
//   - An entry keeps the number of all matches but only the first groupSearchCacheMaxHits of them
//     (20 pages of 50). A page that needs a later match is answered by a scan of the snapshot
//     (counted as a miss).
//   - The accounted bytes of all entries stay at or below groupSearchCacheMaxBytes. An entry costs
//     groupSearchCacheEntryBytes + len(key) + groupSearchHitBytes per slot of its hit slice (cap)
//     + the bytes of each kept name and description. Storing an entry evicts the least recently
//     used ones until it fits; an entry larger than the whole budget is not stored.
//
// An entry owns its []groupSearchHit and never points into a snapshot's items slice, so no old
// snapshot stays alive through it: only the name and description strings of its hits (each its
// own allocation, read from the DB), and the byte count includes them even while the live
// snapshot shares them. Worst case: 16 MiB of accounted bytes plus at most
// config.GroupSearchCacheSizeLimit list/map slots, for any number of groups and any setting.
// With 145k groups and the default size of 50, fifty broad terms ("*", "comp") keep 50 x 1000
// hits: at most 50 x (256 + 200 + 1365 x 48) bytes (entry, key of at most maxGroupSearchTerm
// bytes, a hit slice of 1000 used slots whose append growth stops below cap 1365; 1194 measured
// with Go 1.27), about 3.3 MB, plus their strings,
// about 3.5 MB at 70 bytes of name and description per group; the 16 MiB budget caps the strings
// should the descriptions be long.

import (
	"container/list"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/models"
)

const (
	groupSearchCacheMaxHits    = 1000     // matches kept per entry (pages 1-20 at 50 per page)
	groupSearchCacheMaxBytes   = 16 << 20 // accounted bytes of all entries
	groupSearchCacheEntryBytes = 256      // list element, map slot and entry struct, rounded up
	groupSearchHitBytes        = 48       // two string headers and two int64 (TestGroupSearchCacheHitSize)
)

// groupSearchHit is one cached match: the fields /groups shows.
type groupSearchHit struct {
	name, description         string
	messageCount, lastArticle int64
}

// groupSearchEntry is the cached result of one term. It is never changed after put, so a lookup
// reads its hits outside the lock.
type groupSearchEntry struct {
	key   string
	gen   uint64    // groupSearchIndex.gen of the snapshot the entry was cut from
	at    time.Time // when the search that stored it ran
	total int       // number of all matches
	hits  []groupSearchHit
	bytes int // accounted size (see the memory bound above)
}

// groupSearchCache is an LRU of groupSearchEntry by normalized term (groupGlob.key), guarded by
// one mutex.
type groupSearchCache struct {
	mu       sync.Mutex
	size     int           // most entries; 0 = off
	ttl      time.Duration // an entry this old is a miss
	maxBytes int           // groupSearchCacheMaxBytes; tests lower it
	lru      list.List     // *groupSearchEntry, front = most recently used
	byKey    map[string]*list.Element
	bytes    int // accounted bytes of all entries

	hits, misses atomic.Uint64
}

func newGroupSearchCache() *groupSearchCache {
	return &groupSearchCache{
		size:     config.DefaultGroupSearchCacheSize,
		ttl:      time.Duration(config.DefaultGroupSearchCacheTTLMinutes) * time.Minute,
		maxBytes: groupSearchCacheMaxBytes,
		byKey:    make(map[string]*list.Element),
	}
}

// setLimits sets the size and TTL. A smaller size drops the least recently used entries at once;
// a new TTL applies to the next lookup of every entry.
func (c *groupSearchCache) setLimits(size int, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.size, c.ttl = max(size, 0), ttl
	for c.lru.Len() > c.size {
		c.removeLocked(c.lru.Back())
	}
}

// enabled reports whether the cache is on (size > 0).
func (c *groupSearchCache) enabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.size > 0
}

// lookup returns the page (1-based) of the entry for key, and the number of all matches. ok is
// false when there is no entry, it is older than the TTL or from before an invalidate (gen), or
// the page needs matches past the kept ones (a page past the last match needs none); such a
// miss is counted while the cache is on.
func (c *groupSearchCache) lookup(key string, gen uint64, now time.Time, page, pageSize int) (out []*models.Newsgroup, total int, ok bool) {
	c.mu.Lock()
	if c.size <= 0 {
		c.mu.Unlock()
		return nil, 0, false
	}
	var e *groupSearchEntry
	if el, found := c.byKey[key]; found {
		e = el.Value.(*groupSearchEntry)
		if e.gen != gen || now.Sub(e.at) >= c.ttl {
			c.removeLocked(el)
			e = nil
		} else {
			c.lru.MoveToFront(el)
		}
	}
	c.mu.Unlock()
	if e == nil {
		c.misses.Add(1)
		return nil, 0, false
	}
	start, end := groupSearchPageBounds(e.total, page, pageSize)
	if start >= end { // past the last match: nothing to cut, start may lie past the kept hits
		c.hits.Add(1)
		return nil, e.total, true
	}
	if end > len(e.hits) {
		c.misses.Add(1)
		return nil, 0, false
	}
	c.hits.Add(1)
	return groupSearchHitsToNewsgroups(e.hits[start:end]), e.total, true
}

// put stores the result of a search on the snapshot of generation snapGen, unless the cache is
// off, the snapshot is from before an invalidate (gen moved on, checked under the lock that clear
// takes, so a result of an old snapshot never lands after a clear), or the entry alone is larger
// than the byte budget. hits must not be changed afterwards.
func (c *groupSearchCache) put(key string, snapGen uint64, gen *atomic.Uint64, at time.Time, total int, hits []groupSearchHit) {
	// The key may share the request's query string (TrimSpace and ToLower can return a part of
	// their input), which would keep that whole string alive: store a copy of len(key) bytes.
	key = strings.Clone(key)
	bytes := groupSearchCacheEntryBytes + len(key) + cap(hits)*groupSearchHitBytes
	for i := range hits {
		bytes += len(hits[i].name) + len(hits[i].description)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.size <= 0 || snapGen != gen.Load() || bytes > c.maxBytes {
		return
	}
	if el, found := c.byKey[key]; found {
		c.removeLocked(el)
	}
	for c.lru.Len() > 0 && (c.lru.Len() >= c.size || c.bytes+bytes > c.maxBytes) {
		c.removeLocked(c.lru.Back())
	}
	e := &groupSearchEntry{key: key, gen: snapGen, at: at, total: total, hits: hits, bytes: bytes}
	c.byKey[key] = c.lru.PushFront(e)
	c.bytes += bytes
}

// clear drops every entry.
func (c *groupSearchCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lru.Init()
	clear(c.byKey)
	c.bytes = 0
}

func (c *groupSearchCache) removeLocked(el *list.Element) {
	e := c.lru.Remove(el).(*groupSearchEntry)
	delete(c.byKey, e.key)
	c.bytes -= e.bytes
}

// groupSearchCacheStats is what the admin settings page shows of the cache.
type groupSearchCacheStats struct {
	Entries int
	Bytes   int // accounted bytes
	Hits    uint64
	Misses  uint64
}

func (c *groupSearchCache) stats() groupSearchCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return groupSearchCacheStats{Entries: c.lru.Len(), Bytes: c.bytes, Hits: c.hits.Load(), Misses: c.misses.Load()}
}

// groupSearchPageBounds returns the range [start, end) of the matches page (1-based, pageSize >
// 0) shows out of total; a page past the last one is empty (start == end == total), without an
// overflow of page*pageSize.
func groupSearchPageBounds(total, page, pageSize int) (start, end int) {
	start = total
	if page-1 <= total/pageSize {
		start = min((page-1)*pageSize, total)
	}
	end = total
	if pageSize < total-start {
		end = start + pageSize
	}
	return start, end
}

// groupSearchHitsToNewsgroups returns the hits as /groups shows them (nil for none, like a scan
// without a match on the page).
func groupSearchHitsToNewsgroups(hits []groupSearchHit) []*models.Newsgroup {
	if len(hits) == 0 {
		return nil
	}
	out := make([]*models.Newsgroup, 0, len(hits))
	for i := range hits {
		h := &hits[i]
		out = append(out, &models.Newsgroup{
			Name:         h.name,
			Description:  h.description,
			MessageCount: h.messageCount,
			LastArticle:  h.lastArticle,
			Active:       true,
		})
	}
	return out
}

// groupSearchCacheSettings returns the admin settings GroupSearchCacheSize and
// GroupSearchCacheTTLMinutes; a missing, invalid or out-of-range value reads as its default.
// The reads go through the config cache, cheap enough for every search.
func (s *WebServer) groupSearchCacheSettings() (size, ttlMinutes int) {
	size, ttlMinutes = config.DefaultGroupSearchCacheSize, config.DefaultGroupSearchCacheTTLMinutes
	if s.DB == nil {
		return size, ttlMinutes
	}
	read := func(key string, def, lo, hi int) int {
		v, err := s.DB.GetConfigValue(key)
		if err != nil {
			log.Printf("[WEB]: group search cache: read %s, using %d: %v", key, def, err)
			return def
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < lo || n > hi {
			return def
		}
		return n
	}
	size = read(config.CFG_KEY_GROUPSEARCH_CACHE_SIZE, size, 0, config.GroupSearchCacheSizeLimit)
	ttlMinutes = read(config.CFG_KEY_GROUPSEARCH_CACHE_TTL, ttlMinutes, config.GroupSearchCacheTTLMinLimit, config.GroupSearchCacheTTLMaxLimit)
	return size, ttlMinutes
}

// applyGroupSearchCacheSettings hands the current admin settings to the search cache.
func (s *WebServer) applyGroupSearchCacheSettings() {
	if s.groupSearch == nil {
		return
	}
	size, ttlMinutes := s.groupSearchCacheSettings()
	s.groupSearch.cache.setLimits(size, time.Duration(ttlMinutes)*time.Minute)
}
