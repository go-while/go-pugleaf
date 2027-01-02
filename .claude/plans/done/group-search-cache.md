# Plan: result cache for the newsgroup search (/groups?q=)

## Context
The user (2026-12-09): "add a simple newsgroups search cache, cache the last 50 requests for 60min max
(configurable via admin)". Today (testing-001 e4d4ef54, plan web-group-search, done) /groups?q= is answered by
internal/web/group_search_index.go: an in-memory snapshot of the active group names (rebuilt every groupSearchTTL =
5 min) scanned with a compiled glob per request, then sorted and paged (web_groupsPage.go groupSearchPage).

## Design
- A small LRU result cache in front of the scan: key = the normalized term (trimmed, lower-cased, a run of
  wildcards collapsed, as compileGroupGlob sees it), value = the sorted match list (all pages) + total + time.
  Pages are cut from the cached list, so page 2 of a cached term is a hit.
- Size: last N terms (default 50); TTL: an entry older than T is a miss (default 60 min). Both are admin settings in
  the unified settings (web_admin_settings_unified.go + admin_settings.html, config keys in internal/config, values
  in the main DB config table like the other settings): size 0-1000 (0 = cache off), TTL 1-1440 minutes. New values
  apply without a restart (read at use or on save; resizing drops the oldest entries).
- Invalidation: the admin newsgroup changes (create, edit, delete, enable/disable, bulk actions) clear the cache, so
  an admin sees the change at once; other changes (fetcher-added groups) show up within T. Errors (too many
  wildcards, too long) are not cached.
- Memory is bounded and stated: a broad term ("*" on arc1-ca, 145k groups) must not let 50 entries pin 50 full
  copies or old snapshots; e.g. cache only entries up to a match limit, or cap the total cached matches, and do not
  keep a whole old snapshot alive through an entry. Pick one, document it in a comment, test it.
- Thread safety: one mutex around the LRU (container/list + map or a slice); no goroutine, no timer (expiry checked
  on lookup). Hit/miss counters exposed where the other web caches show theirs, if such a place exists (admin
  statistics/cache stats); otherwise only a [WEB] debug line is not needed.

## Waves
- Wave 1 (slice `group-search-cache`): internal/web/group_search_index.go (+ new group_search_cache.go),
  web_groupsPage.go, web_admin_settings_unified.go, web/templates/admin_settings.html, internal/config (keys,
  defaults), the admin newsgroup handlers only for the invalidate call, tests.

## Checks
gofmt, vet, build, full go test -race list on a test host. Tests: hit returns the same page as a miss; page 2 from
cache; LRU evicts the least recently used at N+1; an entry older than T is rebuilt (inject the clock, no sleeps or
wall-clock asserts); size 0 disables; admin setting save validates bounds and takes effect without restart; admin
group create/enable clears the cache; the memory bound holds for a broad term; race test with parallel searches.

## Status (audit 2026-12-22)
Built and reviewed on branch group-search-cache (f9a67875), never merged; 5 adjacent-add conflicts with PathCluster in config.go and web_admin.go. Remainder = merge, full tests, deploy.

## Outcome (2026-12-24)
Merged into testing-001 as 0fb260d4 (group-search-cache-2): LRU result cache for /groups?q=, size and TTL in the admin
page. Review: /claude/projects/go-pugleaf/reviews/group-search-cache-2026-12-24/.
