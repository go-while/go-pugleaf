# Plan: topbar group search from an in-memory name index

## Context
The user (2026-12-09, after the web redesign went live as 0.6.31): the newsgroup search field in the top bar goes
to /search, where the user must tick "Group names only", the only option. Remove that search page. Enter in the
top bar should show the matching groups directly, and a plain term should search `*term*` (substring), not a
prefix. A `%term%` LIKE query over `newsgroups` is expensive (arc1-ca has ~212k groups), so answer it from memory.

Today: `internal/web/web_searchPage.go` (searchPage, radio "searchType"), `web/templates/search.html`,
`SearchPageData` (webserver_core_routes.go:181), SQL via `DB.SearchNewsgroups`/`CountSearchNewsgroups`
(prefix `term%` unless the term has `*`/`%`; ORDER BY message_count DESC, name ASC; active groups only;
MaxNewsgroupSearchWildcards = 10, ErrTooManyWildcards). The admin newsgroup search
(web_adminPage.go:96, SearchNewsgroupsWithOptions) stays as it is.

## Design
- **Matcher** (pure function, unit-tested): case-insensitive glob over group names. `*` and `%` are wildcards
  (a run counts as one; more than MaxNewsgroupSearchWildcards -> the existing 400 error); every other byte is
  literal (`_`, `\`, `.`). A term without a wildcard means `*term*`. A term with wildcards is matched as written,
  anchored at both ends (`comp.lang.*` = prefix, `*.test` = suffix, `*lang*go*` = ordered substrings). Linear in
  the name length per segment (no regexp, no backtracking blow-up). Terms are trimmed; the length is capped
  (e.g. 200 bytes -> 400 or truncated, implementer's choice, tested).
- **Index**: an in-memory snapshot of the active groups: name, lower-cased name, description, message_count,
  sorted by message_count DESC, name ASC (the current order). Built with one query of the main DB
  (`active = 1`; NULL counters read as 0, see search_default_test.go) on the first search, then rebuilt when
  older than a TTL (5 minutes). One rebuild at a time: while a rebuild runs, other requests keep using the old
  snapshot; only the very first build makes requests wait. No background goroutine and no ticker (nothing to
  stop on shutdown). A rebuild error keeps the old snapshot (logged with [WEB]); no snapshot at all -> 500
  with publicErrorDetail. Optional: an Invalidate() the admin newsgroup activate/deactivate handlers call, if
  that is a one-line call per site; otherwise the TTL is enough (say so in the report).
- **Route**: the top bar form posts GET to `/groups?q=<term>`. `groupsPage` with a non-empty q filters through
  the index: 50 per page, total match count, pagination that keeps q (escaped), a heading "Groups matching ..."
  with the count, an empty state ("No group name contains ...") and a link back to all groups. Without q the
  page is unchanged (page cache path as today). The groups page gets the same filter field (prefilled with q)
  instead of its "Search" button.
- **Removal**: delete web/templates/search.html, searchPage and SearchPageData. `/search` and `/search/` answer
  301 to `/groups` with q carried over when given (searchType and page dropped). Update the /search links in
  home.html, help.html, error.html, groups.html and the help text (substring by default, `*` wildcard).
- **Robots**: crawlers do not need the search results: disallow `/groups?q=` and `/groups/?q=` (and the
  `&q=` form if the template uses that pattern) in web/robots.template.txt, matching its style.
- SearchNewsgroups/CountSearchNewsgroups lose their only non-admin caller; remove them only if nothing else
  uses them (the admin path uses the *WithOptions variants), keep newsgroupSearchPattern if the admin path
  needs it.

## Waves
### Wave 1
- slice `web-group-search`: everything above.
  Owned files: internal/web/web_searchPage.go (delete or reduce to the 301), internal/web/web_groupsPage.go,
  internal/web/webserver_core_routes.go (SearchPageData, routes), a new internal/web/group_search_index.go (or
  internal/cache/), web/templates/search.html (delete), groups.html, base.html (form action), home.html,
  help.html, error.html, web/robots.template.txt, internal/database/queries.go (only to remove dead code),
  tests: search_default_test.go, site_pages_test.go, w2_templates_test.go, httpx_test.go (route list), a new
  group_search_index_test.go; scripts/test-web-hardening.sh if it calls /search.

## Checks
gofmt -l internal/web internal/database; go vet ./...; go build ./...; the full go test -race list of CLAUDE.md,
on a test host only.

Tests to add: matcher table (plain substring mid-name, case, prefix/suffix/middle globs, `%` as wildcard, `_` and
`\` literal, 11 wildcards -> error, empty term), index (inactive groups excluded, order by count then name, NULL
counters, TTL rebuild picks up a new group, rebuild error keeps the old snapshot via an injectable loader/clock),
handler (/groups?q=<mid-name substring> lists the group and not others, pagination keeps q, hostile q escaped,
/search?q=x 301 -> /groups?q=x, /search 301 -> /groups, too many wildcards -> 400). One of them must fail on
the base (e.g. the substring match: on the base a mid-name term finds nothing).

## End-to-end
On a test host: build_webserver.sh, start with -data ./data-test-group-search on a non-default port and
-webhost 127.0.0.1, seed a few groups, curl /groups?q=<substring>, /search?q=x (301), check the top bar form
action is /groups.

## Progress
- 2026-12-09: implemented by pugleaf-implementer (627c4fb5) + README/comment lines (2d5d082b) on web-group-search.
  Round 0 (haiku 8, sonnet 8, luna 9, astra 9), council r1 (sonnet 9, sol 9), extra round (sol 9, astra 9): 0 findings;
  accepted by master-pugleaf-0. Review: /claude/projects/go-pugleaf/reviews/council-web-group-search-2026-12-09/.
- Integration branch plan-web-group-search (worktree /claude/trees/go-pugleaf/plan-web-group-search): d6aae1bb (0.6.32)
  + merge 215e8a2b + version 0.6.33 e4d4ef54. Deployed to arc1-ca webserver 16:40 UTC for the user's visual check.
- Open: full test list log at 2d5d082b + final-gate; user's visual check; merge into testing-001 and go.pugleaf.net
  deploy only after the user's OK; deploy step: copy web/robots.template.txt to web/robots.txt where wanted.

## Outcome
- Branch web-group-search (627c4fb5, 2d5d082b; worktree /claude/trees/go-pugleaf/web-group-search), integration
  plan-web-group-search (d6aae1bb + merge 215e8a2b + version 0.6.33 e4d4ef54; worktree
  /claude/trees/go-pugleaf/plan-web-group-search). testing-001 fast-forwarded to e4d4ef54 and pushed 2026-12-09 on the
  user's "merge and deploy to go.pugleaf.net". Final gate: all checkable lines yes (head 2d5d082b).
- Tests: full go test -race list + vet + build green at 2d5d082b (10.10.11.101, tests-2d5d082b.log); redirect test
  fails on base (basefail-9b7592e6.log). Review record: /claude/projects/go-pugleaf/reviews/council-web-group-search-2026-12-09/.
- Deployed: arc1-ca webserver 0.6.33 (16:40 UTC, + web/robots.txt from the template on the user's yes), go.pugleaf.net
  webserver 0.6.33 (17:08 UTC; no web/robots.txt there, inline default). Search on arc1-ca: first query 0.4 s, then ~10 ms.
- Also in 0.6.32/0.6.33: web-art-meta-line (article Date/Size/#N on one bar with the actions, "Spam 0").
- Notes left (REPORT.md): empty active groups are searchable; invalidate() not wired to admin handlers (5 min TTL).
  Extra worktrees agent-a5395d6436c018094 / agent-a4fe0c359c4ba804e (harness-made, empty) for the user to clean up.
