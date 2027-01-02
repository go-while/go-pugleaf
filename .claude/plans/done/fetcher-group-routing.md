# Plan: fetcher group routing (per-provider patterns + global pins)

## Context
Request (user, 2026-11-27): "the pugleaf fetcher needs routing to groups, similar to the peering patterns. so we can
add and suck from the public servers that newsdeef.eu lists. gmane is listed on arc1-ca as server, needs a routing
field to set: gmane.*,gwene.*. so the fetcher will only fetch those groups from this backend. and a global routing
field where can pin the patterns to fixed servers, so the fetcher will not try these global routing groups on other
servers."
A) providers.routing: a provider with patterns is only used for matching groups; empty = today.
B) global pins: a matching group is fetched only from the pinned provider(s).
Also (user, same day): `-group` accepts several patterns separated by space, comma or `;` (none is a valid group
character). Today `-group 'tin.*,lists.*'` becomes the single prefix `tin.*,lists.` and matches nothing (arc1-ca
2026-11-27 08:36, "Wildcard skipped: 18").
Name collision to keep in mind: news.tin.org's `tin.*` vs the archive's `tin.it.*` (Telecom Italia, from archive.org):
a route for news.tin.org is `tin.*,!tin.it.*` (the provider's LIST also gates).

What exists (file:line at testing-001 25bb6bf):
- Fetcher provider choice: cmd/nntp-fetcher/main.go:199 GetProviders (ORDER BY priority ASC, queries.go:102); :229-251
  builds ONE pool from the first enabled provider (break :250). No failover, no multi-provider. Fixed caps (must not
  change): :235-239 (eternal-september/ET_V4/ET_V6 <=3, blueworldhosting/BW_V4_Prefix <=16; consts :30-32).
  -reset-progress uses pools[0] (:257-274). Group gate :276-296 pools[0].FileCachedListNewsgroups(data/cache)
  (nntp-backend-pool.go:791-812, <host>.list, stale after 24h :851): groups not in that list are dropped, no log.
  Single NewProcessorE(db, pools[0]) (:301): check workers SelectGroup :357, progress per provider name :381,
  provider-switch fallback to date-based download when no progress but articles :389-415, GetQ workers
  proc.Pool.GetArticle :477-530. 411 -> ErrNewsgroupNotFound (pool.go:260-263), skipped without log (main.go:360-362).
  List sync UpdateNewsgroupList :904-1004 uses the first enabled provider (:920-927), ListNewsgroups (pool.go:135),
  filter addMissingGroups :1013. fetcherBackendConfig backend.go:21.
- Processor globals: processor.Batch (processor.go:100-104; BatchQueue proc_DLArt.go:24-29); Processor.Pool
  processor.go:29, used at proc_DLArt.go:266, :483, :537, :710, :869-899. Progress keyed (provider name, group).
- Providers schema: 0001_main_schema.sql:13-27, +posting 0011, +proxy_* 0012, +compress 0033, defaults 0035; latest
  migration 0038. Queries: queries.go:53 AddProvider, :71 DeleteProvider, :79 SetProvider (writes every field),
  :102-119 GetProviders, :1583 GetProviderByName. Structs: models.Provider models.go:25-48; config.Provider
  config.go:147-168; seed db_init.go:458-495. Web: web_admin_provider.go:15-195 create, :197-456 update, :458 delete;
  routes webserver_core_routes.go:471-473; data web_admin.go:34, web_adminPage.go:134; template
  web/templates/admin_providers.html header "pugleaf-fetcher will only fetch from first enabled provider!" :24, edit
  :111, create :319. Other readers (ignore routing): cmd/web/main_functions.go:967 ConnectPools,
  cmd/post-queue/main.go:264. Tests: internal/database/providers_compress_test.go, provider_defaults_test.go,
  internal/web/adf_opt_admin_test.go:167/212/541.
- Peering patterns: peers.in_patterns/out_patterns (0034_main_peers.sql, INN newsfeeds syntax, ! and @).
  internal/nntp/nntp-peering-pattern.go: ParsePeerPatterns :58 (comma/whitespace split), matchPeerPatterns :73 (LAST
  match wins: 1 want, 0 '!', -1 '@'; no match = not wanted), MatchNewsgroupPatterns :38. Glob wildmatGlob
  nntp-wildmat.go:66; wildmatSplit :29 has the RFC 3977 char checks. Tests nntp-peering-pattern_test.go:14-113,
  nntp-wildmat_test.go:13/88.
- newsdeef list: newsdeef.eu web/index.html:392-405 ("Hierarchies from
  other servers", <pre> of "host  patterns", e.g. "news.gmane.io gmane.*, gwene.*", "news.digitalmars.com
  digitalmars.*, D, D.gnu"); host only, no port/TLS.

## Design
Schema, internal/database/migrations/0039_main_fetcher_routing.sql:
```sql
ALTER TABLE providers ADD COLUMN routing TEXT NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS group_routes (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  patterns TEXT NOT NULL,                                  -- same syntax as providers.routing
  provider_id INTEGER NOT NULL REFERENCES providers(id),   -- no CASCADE
  priority INTEGER NOT NULL DEFAULT 0,                     -- lower first among pins for one group
  enabled INTEGER NOT NULL DEFAULT 1,
  notes TEXT NOT NULL DEFAULT '',
  created_at DATETIME DEFAULT CURRENT_TIMESTAMP);
CREATE INDEX IF NOT EXISTS idx_group_routes_provider ON group_routes(provider_id);
```
Models: models.Provider.Routing string; new models.GroupRoute{ID, Patterns, ProviderID, Priority, Enabled, Notes,
CreatedAt}. config.Provider unchanged.

Matching (reuse peering): ParsePeerPatterns once, last match wins (matchPeerPatterns); wanted iff decision 1. New
exported nntp.ValidateRoutingPatterns(s) error: wildmatSplit char rules; '@' refused; only-'!' list refused. Empty
routing = no restriction.

Router, new internal/nntp/nntp-group-routing.go (pure, compiled once per run):
```go
type GroupRouter struct{ /* compiled provider routing + pins */ }
func NewGroupRouter(providers []*models.Provider, routes []*models.GroupRoute) (*GroupRouter, error) // enabled only
func (r *GroupRouter) Candidates(group string) (ids []int64, pinned bool)
func (r *GroupRouter) Allowed(providerID int64, group string) bool
func (r *GroupRouter) Participants() []int64 // primary + routed + pin targets, priority order
```
Precedence for group G:
1. Enabled pins wanting G -> candidates = their providers in (route.priority, provider.priority) order, pinned=true.
   Disabled pinned providers dropped; none left -> no candidate (log, no fallback). A pin beats the pinned provider's
   own routing.
2. Else enabled providers whose routing wants G (priority order), then the primary (first enabled provider with empty
   routing = today when no routing is set).
3. Else nothing.
Non-primary providers with empty routing and no pins stay unused, as today.

Fetcher (cmd/nntp-fetcher): load providers + GetEnabledGroupRoutes, build router, Participants(); each gets a pool
(capProviderConns keeps the exact :235-239 logic) and its cached LIST (LIST failure -> logged, carries nothing).
Each group goes to ONE provider per run: the first candidate whose LIST has it; pinned without such a candidate ->
skipped, counted, first 10 names logged [FETCHER-ROUTE]; unpinned routed groups fall back to the primary.
Passes run in sequence in priority order: refactor main.go:299-682 into runPass(proc, pool, groups, opts); before
each pass proc.Pool = pool and processor.Batch = processor.NewBatchQueue(); workers sized from the pass pool's
MaxConns; after waitHere.Wait() close Batch.GetQ and wait for GetQ workers (new wgGet); stop between passes on
common.WantShutdown(); proc.Close, DB shutdown, logProviderBytes(pools) once at the end. Provider-switch case
(:389-415) avoids full refetch when a group moves.
-group: split on space, comma and ';' into several patterns (each `x.*` prefix or exact name); log the list.
New flags: -provider NAME (only that pass; -reset-progress / -fetch-newsgroups-from-remote use it);
-routing-dry-run (print assignment and skips, exit). No routing = unchanged behaviour.
411 on an assigned group: counted and logged per pass, no failover in the same run.
List sync: provider = -provider or primary; addMissingGroups filters router.Allowed(p, name).

DB: provider queries add routing (insert, set, both selects, COALESCE); new group_routes.go (Get/GetEnabled/Insert/
Update/Delete/Toggle, CountGroupRoutesForProvider, ValidateGroupRoute); DeleteProvider refuses when routes reference
the provider.

Web: provider create/edit forms get a routing textarea (validated, shown short in the list; the update form must post
it since SetProvider writes every field). New "Global routing" card under providers: table + add/edit/delete/toggle,
provider <select>; routes /admin/routes, /routes/update, /routes/delete, /routes/toggle. Replace header text :24.
Web reads per request; the fetcher compiles once per run.

Risks: main.go refactor and processor.Batch reassignment (grep every Batch. reader); more upstream connections per run
(sequential passes, one pool active, idle pools closed after their pass); a wrong pin silently stops a hierarchy
(dry-run + skip log); SetProvider clearing routing if a form omits it (web test).

## Decisions (user, 2026-11-27: "yes" to all proposals below)
All ten proposals are accepted as written (Q8: yes, optional preset menu from the newsdeef list).

## Open questions for the user (answered: proposals accepted)
1. Without -provider, one run fetches from the primary plus every routed/pinned provider (proposed), or one cron line
   per provider?
2. Routed provider first for its groups, primary as fallback when the routed one lacks the group or is down
   (proposed; only pins forbid fallback)?
3. Several providers pinned for one group: failover among them in priority order (proposed), or only the first?
4. Pin beats the pinned provider's own routing (proposed: yes)?
5. 411 on an assigned group: skip for this run (proposed) or try the next candidate at once?
6. Group-list sync adds only groups the chosen provider may serve (proposed)?
7. '@' in routing fields: refuse (proposed) or treat as '!'?
8. newsdeef servers as a preset menu in the provider form (host + routing; port/TLS typed in; nothing auto-inserted),
   or skip?
9. Delete of a provider that has pins: refuse (proposed) or cascade?
10. Web ConnectPools / post-queue ignore routing (proposed: fetcher only)?

## Waves
### Wave 0 (inline, on plan-fetcher-group-routing)
Migration 0039, models.Provider.Routing, models.GroupRoute; internal/database/queries.go provider SQL + scans (incl.
:1583), new internal/database/group_routes.go, DeleteProvider guard; internal/nntp/nntp-group-routing.go (router +
ValidateRoutingPatterns); processor.NewBatchQueue(). Tests: internal/database/group_routes_test.go,
internal/nntp/nntp-group-routing_test.go. Commit so wave 1 compiles.
### Wave 1 (parallel)
- slice `fetcher`: cmd/nntp-fetcher/main.go, backend.go, new routing.go (participants, assignment, cap helper,
  dry-run, -group splitting), internal/processor/processor.go only if wave 0 missed something. Tests: new
  cmd/nntp-fetcher/routing_test.go (assignment with fake LIST maps, caps unchanged for ET/BW, addMissingGroups filter,
  -group splitting).
- slice `web`: internal/web/web_admin_provider.go, new web_admin_routes.go, webserver_core_routes.go (4 routes),
  web_admin.go, web_adminPage.go, web/templates/admin_providers.html. Tests: extend internal/web/adf_opt_admin_test.go.
### Wave 2
- slice `e2e+docs`: cmd/nntp-fetcher/e2e_routing_test.go, docs/ROUTING.md (syntax, precedence, newsdeef examples),
  help text in showUsageExamples. Optional (Q8): internal/web/provider_presets.go + template menu.

## Checks (test hosts only, guard G1, via jobq)
gofmt -l internal/nntp internal/database internal/web internal/models internal/processor cmd/nntp-fetcher;
go vet ./...; go build ./...; go test -race ./internal/nntp/... ./internal/database/... ./internal/web/...
./internal/processor/... ./internal/models/... ./cmd/nntp-fetcher/... ./cmd/web/... ./cmd/post-queue/..., then the
full CLAUDE.md list; PUGLEAF_KNOWN_BUGS=1 go test ./internal/nntp/ ./cmd/nntp-server/ lists only known markers;
./build_fetcher.sh, ./build_webserver.sh. Review council applies (DB migration, fetcher, admin pages).

## End-to-end
cmd/nntp-fetcher/e2e_routing_test.go on a test host (-race -count=2), testkit process runner, t.TempDir() as -data.
Fakeservers: A (primary, empty routing): alt.test, gmane.test, pin.test; B (routing gmane.*,gwene.*): gmane.test;
C (pin target for pin.*): closed port. Seed providers A/B/C, active groups, group_routes(pin.*, C). Assert: alt.test
only from A; gmane.test from B, A gets no GROUP gmane.test; pin.test not fetched, A never gets GROUP pin.test, skip
line present; -routing-dry-run prints the same and exits 0 without ARTICLE traffic; routing cleared -> only A
contacted; -fetch-newsgroups-from-remote '$all' -fetch-newsgroups-force -provider B adds only gmane.* groups;
-group 'alt.*,gmane.*' selects both.

## Run notes
- The main checkout stays on testing-001 (lesson 2026-11-23). Integration = the wave-0 branch; each later
  implementer starts with `git merge --ff-only <integration sha>` in its own worktree, and the lead merges each
  wave branch with --no-ff into the integration branch (worktree /claude/trees/go-pugleaf/plan-fetcher-group-routing).

## Outcome (2026-11-27)
- Integration branch plan-fetcher-group-routing (worktree /claude/trees/go-pugleaf/plan-fetcher-group-routing):
  wave 0 d7bb497+346615d (merge 57def8e), wave 1 web 98b2bee (51b26cc), wave 1 fetcher 2bcbf80+5c6c4ee (50c3d6a),
  wave 2 223490e+279bb01 (93433db), round-0 fixes 184ec8a (0c2eb21), r1 notes 38ade80+a49f9a7 (4efb826), help nit 397adc4.
  Merged into testing-001 as 790c7b4 (not pushed at merge time).
- Worktree branches: worktree-agent-ab20dc4e232514251, -aca36702fa3c559a9, -ae24ae9ca98c63934, -aa6e965a00ee447b1,
  -ada41f6bc3fd8eb92 (left for the user to clean up).
- Review: round 0 Haiku 7 / Sonnet 8 / Luna 8 / Astra 8 (F1 date-start backlog: user chose keep + warn + backfill
  command); council r1 Sol 9 / Sonnet 8 (no findings); r2 Sol 9 / Sonnet 9 (no findings); accepted by the user.
  Reports: /claude/projects/go-pugleaf/council-routing-2026-11-27/.
- Issue list (low): multi-participant run exits 0 when one LIST fails; backlog notice loads all newsgroups per save;
  no cap on route count; early returns in main skip fetcherShutdown (pre-existing); XHDR goroutine on early-return
  paths reads proc.Pool once (pre-existing pattern); -group '$all' plus names drops the names; last-write-wins route
  edit; providers on one host share a LIST cache file; <data>/progress.db is a directory (pre-existing).
