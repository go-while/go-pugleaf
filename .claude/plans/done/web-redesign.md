# Plan: web frontend + admin redesign (Thunderbird-style, 3 panes)

Status: queued 2026-12-08. Basis: testing-001 3d9c871. Exploration by a Plan subagent (read-only); written by pugleaf-1.
Guards: G1 (no builds/tests on the workstation; all checks on test hosts via jobq), G2 (every finding of every severity
fixed; round 0 + council never skipped). Council slices are marked **council**; a final council on the merged
`plan-web-redesign` branch comes before "done".

## Context (user decisions 2026-12-08)
- "Full redesign of the webfrontend and admin, professional and clean", like Thunderbird.
- 3 panes: left favorites + group tree; top right thread list as a real tree with columns (subject, from, date,
  lines/bytes), sortable; bottom right the article. Every pane state has its own URL, works without JS, old deep links
  keep working or 301. Mobile: panes stack.
- Favorites: logged-in users server-side (migration 0040), guests localStorage, import after login.
- Remove the stats text block "System Features ... / System Management / All systems operational ... / System is ready for
  article import and browsing operations" (stats.html ~216-275).
- Header: drop "Inspired by RockSolid Light RIP Retro Guy"; rocket 🚀 -> pugleaf.net logo (pug.svg, 32x32 pixel art,
  web/pug.svg of the pugleaf.net site, 1190 bytes -> internal/web/static/logos/pug.svg).
  RockSolid theme removed; title without "RockSolid RetroBBS"; footer "Built with ❤️ by RockSolid fans" removed;
  /SiteMemory page stays, quietly linked in the footer.
- No read/unread tracking now.
- Open decisions: see "Decisions" at the end.

## What exists (key facts)
- renderPage(c, status, data, files...) (web_templates.go) parses base.html + files from embedded web/templates; cache
  tmplCache. Admin: renderTemplateSet(... "admin", adminTemplateFuncs, "base.html", ...) (web_adminPage.go:621). aichat
  has its own base_chat.html (links missing /static/theme-bootstrap-dark.css). Error page: writeTemplateSet(base.html,
  error.html) (web_utils.go:144). Demo page raw via readTemplateFile("thread-tree-demo.html").
- TemplateData (webserver_core_routes.go:60) filled by getBaseTemplateData (web_utils.go:61); embedded in page structs,
  except groupThreadsPage, singleThreadPage, threadTreePage, sectionThreadTreePage which build H{} maps by hand.
  ProfilePageData.User shadows TemplateData.User.
- Static: embedded internal/web/static, Cache-Control max-age=3600, no versioning (embedded_static.go).
- Routes (setupRoutes 396-580): /, /groups, /groups/{g} (flat, ?page/?cursor), /groups/{g}/threads (GetCachedThreads, 50/page),
  /groups/{g}/thread/{root} (flat full-body thread), /groups/{g}/tree/{root}, /groups/{g}/articles/{n}[/preview],
  /groups/{g}/message/{mid}, POST spam/hide/decrement-spam/unhide, /hierarchies, /hierarchy/{h}/... , /hierarchy-groups/{h},
  /sections, /search (group names only), /stats, /SiteHelp|Memory|News|IRC|Post, /SitePostSubmit, /demo/thread-tree,
  /api/thread-tree. Section fallback mux: /{section}, /{section}/{group}/, .../articles/{n}, .../message/{mid}, .../tree/{root}.
  knownNonSectionPaths (line 819). Admin: /admin?tab=settings|providers|newsgroups|sections|sitenews|users|spam|apitokens|
  nntpusers|aimodels|stats|crons|postqueue (all tab data loaded per request) + /admin/peers, /admin/peers/stats,
  /admin/cronjobs/viewlog/{id}.
- Thread tree: GetThreadTreeView -> BuildThreadTree (internal/database/tree_cache.go) reads thread_cache.child_articles,
  one overview query per node, writes cached_trees/tree_stats during GET; HTML via GetThreadTreeHTMLFor (tree_view_api.go:205,
  fmt strings, <details>). treeForViewer/treeOverviewFiller carry the hidden-article rule (non-admin: "[hidden article]",
  no subject/author/date/link). static/js/thread-tree.js (20 KB), css/thread-tree.css.
- Per-group DB: articles (PK article_num; subject, from_header, date_sent, references, bytes, lines, reply_count, spam,
  hide; indexes date_sent, (hide,date_sent DESC), (hide,article_num), message_id); threads (root, parent, child, depth;
  root rows child=root); thread_cache (thread_root PK, root_date, message_count, child_articles, last_activity; indexes
  last_activity DESC, message_count DESC; no root_date index). MemThreadCache serves activity-DESC pages. -no-threading
  (fetcher, mbox-importer): threads/thread_cache empty or partial -> GetCachedThreads empty/error; flat list orders by
  article_num; no subject/from index.
- CSP (contentSecurityPolicy line 234): script-src 'self' 'unsafe-inline'; style-src + cdn.jsdelivr.net,
  fonts.googleapis.com; pinned by adf_xss_test.go (adfXSSWantCSP) and httpx_test.go. Inline scripts remain in
  admin_newsgroups, admin_peers, admin_providers, admin_crons, admin_sitenews, admin_sections, aichat, sitepost.
- Body cap 1 MiB; multipart -> 415 (JS must send URLSearchParams).
- CSRF: http.NewCrossOriginProtection() around the router (webserver.go:63); no tokens. Session cookie SameSite=Lax.
  Flash read consumes it: the shell must never read flashes.
- FK on (db_init.go:472); user FKs ON DELETE CASCADE; migration test pattern group_routes_test.go (0039).
- Spam/hide redirects match the Referer: rows must keep id="article-N", threads id="thread-R".
- No attachment feature exists (bodies are text, QP/base64-decoded): stays as is.

## Design
### Shell (new base.html for reader, admin, error, aichat)
- Header: logo `<img src="/static/logos/pug.svg" width="32" height="32" alt="">` + "go-pugleaf"; search GET /search?q=;
  nav Groups, Hierarchies, Sections (if any), News, AI chat (if models); theme toggle; user menu as <details> (Profile,
  Favorites, Admin, Logout / Login ?redirect=, Register). Title `{{.Title}} · go-pugleaf`.
- Sidebar reader: Favorites (users: server-rendered; guests: `<ul id="pl-guest-favs" hidden>` filled by favorites.js);
  "Newsgroups" tree (top-level hierarchies from cached GetHierarchiesPaginated, ~40 + "All hierarchies…", plus the
  current group's ancestor chain from its name; links to /hierarchy/…; JS expands via /nav/tree?path=); Sections.
  Sidebar admin: links to /admin?tab=… + /admin/peers + /admin/peers/stats.
- Footer: time, Help, IRC, Stats, News, quiet "In memoriam" -> /SiteMemory. Remove "Built with ❤️ by RockSolid fans" and
  the Icons link.
- Blocks: {{block "layout"}} (pl-layout-page|pl-layout-panes), breadcrumb, content (old templates keep rendering while
  restyled). Skip link, landmarks, aria-current.
- internal/web/web_shell.go: ShellData{Mode reader|admin (from /admin prefix), AdminTab, Favorites, Hierarchies,
  CurrentGroup, GroupPath, ReturnTo (via safeRedirect), AssetVersion=config.AppVersion}; TemplateData.Shell set by
  getBaseTemplateData; base.html guards with {{with .Shell}}.
### CSS / JS (no CDN, no build step, Bootstrap 5.3.7 stays)
- static/css/pugleaf.css (tokens on [data-bs-theme], compact TB density, system-ui 13-14px, neutral greys + one accent,
  focus-visible, reduced motion, contrast >= 4.5:1), css/reader.css, css/admin.css. Links carry ?v={{AssetVersion}}.
  Bootstrap Icons replace emoji.
- js/theme-init.js (sync in head, localStorage pugleaf.theme light|dark|auto); js/pugleaf.js (toggle, menus, mobile
  sidebar, splitter [data-pl-splitter], "/" focuses search); js/reader.js (treegrid keyboard: roving tabindex, arrows,
  Enter, n/p; twisty expand client-side or fetch ?pane=rows&open=R; open row fetches ?pane=article + pushState/popstate;
  nav-tree fragments; one swapFragment() for same-origin server-escaped HTML); js/favorites.js. No inline script in new code.
### URLs and panes
- /groups/{g}: list pane (view=threads|flat; default threads when TotalThreads>0 else flat with "no thread index" note;
  cursor implies flat; sort/order; page; open=<root>; expand=all); article pane empty/group info.
- /groups/{g}/articles/{n}: article pane; list pane = given list state with row n highlighted, or on a bare deep link n's
  thread (SELECT root_article FROM threads WHERE child_article=? LIMIT 1), else flat page at cursor n+1.
- New canonical /groups/{g}/threads/{root}: thread expanded, root article shown.
- /groups/{g}/message/{mid}: like article view + rel=canonical to /articles/n.
- Legacy: /groups/{g}/threads -> 301 /groups/{g}?view=threads&page=N; /groups/{g}/tree/{root} -> 301
  /groups/{g}/threads/{root} (after group check and int parse: 404/400 as today); /groups/{g}/thread/{root} stays as a
  restyled "read whole thread" view.
- Fragments: same URL + ?pane=article|list|rows, only {{template "pane-…"}} via writeTemplateSet, same access/hide
  checks, X-Robots-Tag: noindex, Cache-Control: private, no-store.
### Thread list (no DB writes during GET)
- internal/database/thread_list.go: GetThreadRootsPage(groupDB, sort, desc, offset, limit) (activity via MemThreadCache
  default DESC else last_activity index; replies via message_count index; clampOffsetPage); GetThreadChildLists(groupDB,
  roots, maxLen) (one IN query; CASE length(child_articles) > ? THEN NULL -> huge thread collapsed with "open thread view");
  GetOverviewsByArticleNums (chunked IN <= 500); GetOverviewsByDatePage(groupDB, cursorDate, cursorNum, limit, asc) (keyset
  on (hide, date_sent DESC)+rowid: date-sorted flat list for -no-threading groups); GetThreadRootOf; GetAdjacentArticleNums;
  BuildThreadTreeFromOverviews (exported wrapper of buildTreeFromOverviews).
- internal/web/threadview.go: ListState (parse, clamp, Href via url.Values/PathEscape); ThreadRow{ArticleNum, Root, Depth,
  Guides []GuideKind (blank/pipe/tee/elbow), HasChildren, Expanded, Hidden, Selected, Subject, From, Date, Lines, Bytes,
  Replies, Spam, Href}; flattenThread(tree, viewer, budget) (~1000 rows/page, ~2000/thread); per-page sort for subject/
  from/lines ("sorted within page"); whole-group sorts only activity, replies, date (flat).
- Markup: <table role="treegrid"> with aria-level/expanded/setsize/posinset; connector cells aria-hidden, CSS borders;
  twisty <a href="?open=R" aria-label="Expand thread">; columns Subject (tree), From, Date (<time>), Lines (Bytes tooltip),
  Replies (roots), spam marker; rows id="article-N", each thread <tbody id="thread-R">. Hidden rule D2 kept.
### Article pane
- Header block Subject/From/Date/Lines-Bytes; Message-ID, Path, References, full headers in <details>.
- articleBodyLines(article, group): escaped PrintSanitized("bodytext") split at \n, quote depth from leading &gt; ->
  []BodyLine{Depth, IsSig, Text}; <pre class="pl-body"> with q1-q4, signature class.
- Toolbar: Reply (POST /SitePost newsgroup/reply_to/message_id as today), spam with counter, admin decrement-spam/hide,
  next/prev in thread, older/newer, "Read whole thread". Spam/hide handlers unchanged.
- Mobile < 768px: sidebar off-canvas via CSS checkbox; panes stack; article first with "Back to list" keeping list state.
### Favorites (**council**)
- Migration 0040_main_user_favorite_groups.sql:
  user_favorite_groups(user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, newsgroup_id INTEGER NOT NULL
  REFERENCES newsgroups(id) ON DELETE CASCADE, position INTEGER NOT NULL, created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (user_id, newsgroup_id)) WITHOUT ROWID; idx (user_id, position); idx (newsgroup_id). Writes renumber 0..n-1
  in one transaction (position not UNIQUE).
- internal/database/user_favorites.go: MaxFavoriteGroups=200, ErrFavoritesFull, FavoriteGroup{NewsgroupID, Name,
  Description, Active, MessageCount, Position}; Get/Add/Remove/Move(delta)/SetOrder/Import (RetryableTransactionExec,
  idempotent bodies; RetryableQuery + defer rows.Close()).
- internal/web/web_favorites.go (setupFavoritesRoutes before the fallback; knownNonSectionPaths += favorites, nav):
  GET /favorites (no-JS management); POST /favorites/add|remove|move|reorder|import (urlencoded; no session -> 303 login,
  no write; group check like checkGroupAccess without opening a group DB; 303 to safeRedirect(return), no flash; CSRF via
  CrossOriginProtection; import <= 500 names <= 255 bytes). Star partial fav_star.html.
- Guests: localStorage pugleaf.favorites.v1 (JSON names <= 200, textContent + encodeURIComponent); after login a banner
  posts /favorites/import; JS clears local list on ?fav_imported=1. Drag reorder fills a hidden order field.
### Admin (**council**)
- Same shell, admin nav in the sidebar; admin_modular.html loses nav-tabs (content switch stays); all admin_*.html,
  admin_peers.html, admin_peer_stats.html get consistent cards/tables (table-sm table-hover, sticky headers)/forms. Every
  form action, method, input name/value, element id and inline script unchanged; no admin handler changes.
- Must keep working: users CRUD+search (hash+nonce); AI models CRUD + Ollama sync; newsgroups create/edit/update/delete/
  assign-section/toggle/migrate-activity/hide-future-posts/fix-thread-activity/bulk enable/disable/delete; maintenance
  start/stop (FNA/FTA); providers CRUD; group routes CRUD+toggle; API tokens create/toggle/delete; site news CRUD+toggle;
  NNTP users create/update/delete/toggle/enable; peers page CRUD/toggle; peer stats; sections CRUD + assign/unassign;
  cache clear; hierarchies update/restore descriptions; unified settings; crons create/update/toggle/delete/stop/view log;
  post queue delete/retry; spam tab (decrement-spam, unhide); stats tab.

## Waves
### Wave 0 (inline by the lead) — **council**
pug.svg (byte copy, 1190 bytes); css/pugleaf.css + stubs reader.css/admin.css; js/theme-init.js, js/pugleaf.js + stubs
reader.js/favorites.js; new base.html; stub fav_star.html; web_shell.go; web_utils.go (Shell); webserver_core_routes.go
(TemplateData.Shell, setupFavoritesRoutes/setupReaderRoutes before fallback, knownNonSectionPaths += favorites, nav);
stubs web_favorites.go, web_readerRoutes.go; "Shell" in the four H{} maps; migration 0040 + user_favorites.go + test;
shell_test.go. Commit on plan-web-redesign.
### Wave 1 (parallel)
- threadlist-core: database/thread_list.go + test, web/threadview.go + test.
- favorites-ui (**council**): web_favorites.go, favorites.html, fav_star.html, js/favorites.js, fav_handlers_test.go.
- site-pages: home, groups, hierarchies, hierarchy_groups, hierarchy_tree, sections, section, search, pagination
  (?page= hrefs unchanged), help, news, memorial, irc, error; stats.html without the System Features/Management block;
  hm_home_test.go, search_default_test.go, new site_pages_test.go.
- account-pages (**council**): login, register, profile, sitepost, aichat; delete base_chat.html; web_aichatPage.go ->
  renderPage; fix w1_auth_test.go / lo2_forms_test.go if they break.
- admin-reskin (**council**): admin_modular.html, admin_*.html, admin_peers.html, admin_peer_stats.html, css/admin.css;
  tests adf_cron, adf_peer_stats, adf_peers, adf_opt_admin, adf_nntpusers, web_admin_routes, w1_server, mxp_server.
### Wave 2
- reader-list (**council**, hidden-article rule): webgroupPage.go (groupPage only); web_groupThreadsPage.go (301);
  web_threadTreePage.go (tree/section tree -> 301); web_readerRoutes.go (/groups/{g}/threads/{root}, /nav/tree); new
  web_readerPage.go (ReaderPageData, renderReader, fragments, /nav/tree); reader.html, pane_threadlist.html (reader-pager);
  css/reader.css, js/reader.js; delete group.html, threads.html, thread-tree.html; tests fl_web_tree, adf_hide,
  adf_pagination, adf_xss (CSP paths), w1_api (section tree), new reader_list_test.go, httpx_test.go (route list).
### Wave 3
- reader-article (**council**, reply/spam/hide forms): web_articlePage.go, web_threadPage.go (struct instead of H);
  pane_article.html; thread.html; delete article.html; web_sectionsPage.go per the section decision; js/reader.js; tests
  adf_hide (article), fu_pagination (thread page), w1_api, new reader_article_test.go.
### Wave 4
- cleanup (council only if CSP changes): delete theme-rocksolid.css, theme-switcher.js, theme-bootstrap.css,
  js/thread-tree.js, css/thread-tree.css, thread-tree-demo.html (fonts only if unused); remove /demo/thread-tree +
  threadTreeDemoPage; optional GetThreadTreeHTML(For) removal (JSON /api/thread-tree stays); tests httpx, emb_templates,
  adf_xss JS scan (no innerHTML/insertAdjacentHTML outside swapFragment, no document.write), scripts/test-web-leftovers.sh:169.
- docs: internal/web/README.md, docs/web-deployment.md, web/robots.template.txt (Disallow ?open= / ?pane= variants),
  README UI section.
- e2e: scripts/test-web-redesign.sh (DATA=./data-test-webui, non-default port; threaded group + mbox-importer
  -no-threading group; all reader URLs; legacy 301s; favorites login/add/move/remove/import + cross-site 403; admin tabs
  200; /stats without "System Features"; /static/theme-rocksolid.css 404); pugleaf-verifier with ./build_webserver.sh.

## Tests (test hosts only)
shell_test.go (logo, no RockSolid/Retro Guy/🚀 in header/title, footer /SiteMemory, ?v= links, admin nav only on admin,
favorites order, guest placeholder, pug.svg 200 image/svg+xml); user_favorites_test.go (fresh + pre-0040 migrate,
foreign_key_check clean, FK enforced, cascades on DeleteUser/DeleteNewsgroup/BulkDeleteNewsgroups, order/move/reorder,
cap, import dedup); fav_handlers_test.go (guest 303 no write; cross-site POST via rootHandler() 403 no write x5; unknown/
inactive group for non-admin; safeRedirect; import limits; multipart 415); thread_list_test.go (+ query-plan test, empty
thread tables, length cut-off); threadview_test.go (connector glyphs, hidden placeholders, budget, Href round trip with
group a"b<c, per-page sort, articleBodyLines escaping); reader handler tests (threads/flat, -no-threading fallback,
redirects status/Location/HEAD, fragments 404 for hidden + noindex, XSS escaping); ported markup tests.

## Risks
URL semantics (/groups/g?page=N now thread page on threaded groups; cursor = flat); section names "favorites"/"nav"
shadowed; crawl surface of ?open= (canonical, noindex, robots, BotDetectionMiddleware); performance (no per-node queries,
batched IN, budgets, indexed sorts, clamped offsets, keyset date list); accessibility (treegrid, keyboard, contrast);
CSP unchanged for admin/sitepost/aichat; no-JS paths; static cache (?v=); multipart 415; flashes; H{} maps; ProfilePageData.User.

## Decisions (the user, 2026-12-08)
1. Section group routes: option A: after sectionGroupAllowed, 301 to the matching /groups/… URL; /{section} stays a
   group-list page; delete section-group.html / section-article.html in wave 3.
2. Default theme: auto (follows the system); header toggle overrides per browser (light|dark|auto).
3. irc.html stays as it is (incl. "Inspired by RockSolid Light" and #rocksolid). The "RockSolid RetroBBS NetNews
   Server" tagline goes from the title/header (decided with the header change).
4. In this plan: delete web/templates/admin.html (empty) and /static/icons.html (600 KB, footer link already removed);
   tighten CSP: drop cdn.jsdelivr.net and fonts.googleapis.com from style-src (and adfXSSWantCSP/httpx_test.go) in the
   wave-4 cleanup slice, which then is a **council** slice. Removing 'unsafe-inline' stays out of scope.

## Checks
gofmt -l on touched dirs; go vet ./...; go build ./...; the .claude/CLAUDE.md go test -race list; scripts/test-web-redesign.sh
on a test host with a scratch -data root; ./build_webserver.sh.

## Progress
- Wave 0 (2026-12-09): integration branch plan-web-redesign in /claude/trees/go-pugleaf/plan-web-redesign (from origin/testing-001
  bd91e76; the main checkout stays on the user's branch). Head f1389f1 (eeccd09 + fixes 887a387, 18bc02f, 4a333af, 58a60f2,
  4a42bfc, f1389f1). council r4: luna 9, haiku 9, sonnet 9; extra: sol 9, astra 8; 0 open findings; accepted by
  master-pugleaf-0 for the integration branch. Condition before live: visual check (desktop + phone width + keyboard) in a
  real browser on a test host, screenshots in /claude/projects/go-pugleaf/reviews/council-webredesign-w0-2026-12-08/.
- Wave 1: site-pages merged (908c3db, one reviewer Sonnet 9, no findings). account-pages and favorites-ui in council;
  threadlist-core and admin-reskin in progress. Wave 2 brief must require reader.js wrapped in an IIFE (chat page globals).
- account-pages merged (c72e3f6; r0 + council r1 clean, accepted by master-pugleaf-0, visual check before live incl. chat on
  short viewports/zoom). threadlist-core: review found the 0-budget mismatch (fix requested). favorites-ui: FA (__proto__ sets)
  and FB (DB errors read as "not found") being fixed.
- Wave 2 brief must cover (threadlist review notes): Total is an upper bound (pager); flat-view cursor must not use a hidden
  article's date for non-admins (oracle); cache or cap the per-GET tree build (buildTreeFromOverviews O(n^2) on chains and one
  [TREE:CROSSPOST] log line per outside parent); ErrTooManyArticleNums -> "thread too large" page, not 500; fav_star form must
  not be nested in another form; reader.js wrapped in an IIFE (chat page globals).
- Wave 1 complete (2026-12-09), all on plan-web-redesign: site-pages 908c3db, account-pages c72e3f6, threadlist-core bbfc559,
  favorites-ui a932631, admin-reskin c13b153. Council slices accepted by master-pugleaf-0 for the integration branch; the
  visual check before live now also covers: chat on short viewports/zoom; favorites flows (guest + user: add, move, remove,
  import banner, Forget them, 200 limit); every admin tab, each modal opens and Cancel closes, one save per form type.
  Reviews: /claude/projects/go-pugleaf/reviews/council-webredesign-{w0,account,favorites,admin}-*, webredesign-{site-pages,threadlist}-*.
- Wave 2 reader-list (paused 2026-12-09 ~04:50 UTC at the user's request; cron resumes 11:05 UTC): branch wr-reader-list,
  worktree /claude/trees/go-pugleaf/wr-reader-list, head c08f162 (885024a, 92fe869, f1276f4, d6c283c, 8fa890f r0 fixes,
  21aae16 r1 fixes, c08f162 comment nit). Round 0 (RA list/URL state, RB NULL dates, RC stale cursor) fixed; council r1 Sol 8
  (race fixed), Sonnet 8 (memory-path duplicate refuted: dormant path, removed); r2 Terra 9, Haiku 8, no findings. Next:
  target not reached -> extra round (Sol high + Astra low, full slice c13b153...c08f162), then master-pugleaf-0 decision,
  then merge into plan-web-redesign and full checks; then wave 3 reader-article (its brief: accept cdate with cursor in
  list state; spam/hide anchor from the thread view should be #article-N; requirement list from waves 1-2).
  Review folder: /claude/projects/go-pugleaf/reviews/council-webredesign-reader-list-2026-12-09/.
- 2026-12-09 07:35 UTC (started early by mistake, stopped; resume at 11:05 UTC): extra round Astra 8, no findings
  (report x/x-astra.md); the Sol run was cut off by a session restart: run Sol (#high) again with x/brief.md from
  x/head. Wave 3 worktree already created: /claude/trees/go-pugleaf/wr-reader-article, branch wr-reader-article at
  c08f162; no implementer started yet.
- 2026-12-09 11:05 resumed. Wave 2 extra round: Astra 8 (no findings), Sol 8 with SX1 (Med: flat cursor key drops the
  stored date text, e.g. "+00:00" rows from recover-db -reorder-by-datesent -> skipped/repeated rows); verifiers 3/3
  CONFIRMED (Sonnet, Haiku, Astra#low; two-of-three pilot from Rev 3.107). Fix in progress on wr-reader-list (cursor
  carries the stored date text). Wave 3 implementer started on wr-reader-article (brief
  /claude/projects/go-pugleaf/reviews/webredesign-wave3-brief.md).
- 2026-12-09 ~13:00 UTC: wave 2 SX1 fixed (23ed296; x2 Terra 9, Sonnet 9, no findings); REPORT.md written; decision
  requested from master-pugleaf-0 (target not reached, 0 open findings). Wave 3: implementer done (bc11df8), merged
  23ed296 in (c21cafb); round 0 Haiku 8, Sonnet 6, Luna 8, Astra 7; RS1/RH2/RA1/RA2 confirmed 4/4 and verifiers 3/3,
  RH1 pre-existing (issue list); fixed d7f5890 + ed6ecd0 (tests green, new tests fail on c21cafb); council r1 (Sol high,
  Sonnet) running. Wave 4 started at ed6ecd04 in parallel: wr-cleanup (council), wr-docs, wr-e2e (brief
  /claude/projects/go-pugleaf/reviews/webredesign-wave4-brief.md).
- 2026-12-09: wave 2 accepted by master-pugleaf-0 (stuck decision, integration only), final-gate all yes
  (tests-23ed296.log green on 10.10.11.102), merged into plan-web-redesign as 8e4fc0ea. council r1/x/x2 in REPORT.md.
  Wave 3 council r1: Sonnet 8 (0 findings), Sol 7 (S1/S2 navigation, each confirmed 2/3) -> fixes running.
- 2026-12-09 afternoon: wave 3 council r1 Sol 7 (S1/S2) Sonnet 8 -> fixed eaf69d8d; r2 Terra 9 Sonnet 9 (0 findings);
  extra round Sol 8 Astra 8 (X1, same finding) -> 3f81e02a; x2 Terra 7 (T1) Sonnet 9 -> 670c8144; x3 Luna 9 (Haiku
  pending). Wave 4: wr-cleanup 2f6a479d round 0 4x9, r1 Sol 9 Sonnet 9, extra Sol 9 Astra 9, 0 findings, decision asked
  from master-pugleaf-0; wr-docs 1e5d7b06 (review 8 findings + 2 wording, all fixed; robots skips pane/open/expand/sort/
  order/cdate/cursor and /nav/, view and page stay crawlable); wr-e2e bbab1dde (review 4 findings fixed, 70/70 against
  the cleanup code, server bound to 127.0.0.1 with a watchdog).
- 2026-12-09 ~13:05 UTC: wave 3 accepted by master-pugleaf-0 at 670c8144 (final-gate all yes), cleanup accepted at
  2f6a479d (final-gate all yes). Merged into plan-web-redesign: a8ea8871 (wave 3), 8b33405b (cleanup), 8a827051 (docs
  1e5d7b06), 5c871599 (e2e 9a1c78e8). Full CLAUDE.md checks and scripts/test-web-redesign.sh on the merged head running
  on test hosts; then pugleaf-verifier (build_webserver.sh) and the screenshot check for the user's visual review.
- 2026-12-09 ~13:40 UTC: merged head 5c871599 green: gofmt/vet/build + full go test -race list, 33 packages ok on
  10.10.11.114 (reviews/webredesign-integration-2026-12-09/full-5c871599.log); test-web-redesign.sh 70/70 on 10.10.11.115
  (e2e-5c871599.log). pugleaf-verifier on 10.10.10.43: build_webserver.sh ok (0.6.29), curl checks, CSP without external
  hosts, 70/70 again, 28 screenshots (desktop/mobile/dark) in reviews/webredesign-integration-2026-12-09/screens/, no
  console errors. Waiting for the user's visual check and OK before merging plan-web-redesign into testing-001.
  Cosmetic points for the visual check: "Spam0" without a space; "Read whole thread" twice on the article view; mobile
  Date column truncated. Issue list: static directory listing (pre-existing).
- 2026-12-09 15:26 UTC: on the user's request deployed plan-web-redesign to the arc1-ca webserver as 0.6.30 (commit
  8e59ebb "version 0.6.30" on plan-web-redesign; branch pushed over ssh into arc1-ca's build clone only, not GitHub;
  built in /tank0/go-pugleaf/src/wt-web-redesign; old binary webserver.prev-0.6.28-20261209). /stats 0.6.30, CSP
  without CDN hosts, migration 0040 applied, real group/article pages 200 in 30-140 ms, no errors in the journal.
- 2026-12-09 15:30 UTC (user: "merge and deploy" to go.pugleaf.net): plan-web-redesign merged into testing-001
  (d58866ae), version 0.6.31 (9b7592e6), pushed ff to origin. web-mo1: build clone reset to the rewritten
  origin/testing-001, DB backup pugleaf.sq3.20261209-before-0.6.31, all 9 tools built and installed (*.prev kept),
  pugleaf-nntp + pugleaf-web restarted; /stats 0.6.31, new header, CSP without CDN hosts, migration 0040, NNTP 200 greeting.

## Outcome
- Integration branch plan-web-redesign (head 8e59ebb1 incl. version 0.6.30), merged into testing-001 as d58866ae,
  version 0.6.31 (9b7592e6), pushed 2026-12-09. Deployed: arc1-ca webserver 0.6.30 (branch build), go.pugleaf.net
  (web-mo1) all tools 0.6.31.
- Wave branches (worktrees in /claude/trees/go-pugleaf/, left for the user to clean up): wave 0/1 (see earlier
  progress notes), wr-reader-list (23ed296), wr-reader-article (670c8144), wr-cleanup (2f6a479d), wr-docs (1e5d7b06),
  wr-e2e (9a1c78e8); merge commits 8e4fc0ea, a8ea8871, 8b33405b, 8a827051, 5c871599 on plan-web-redesign.
  arc1-ca keeps a worktree /tank0/go-pugleaf/src/wt-web-redesign (branch plan-web-redesign, pushed there over ssh).
- Reviews: /claude/projects/go-pugleaf/reviews/council-webredesign-*-2026-12-09/ (REPORT.md, verifier tables),
  webredesign-docs-2026-12-09/, webredesign-e2e-2026-12-09/, webredesign-integration-2026-12-09/ (full tests, e2e,
  28 screenshots). Waves 2, 3 and cleanup accepted by master-pugleaf-0 (9s, 0 open findings).
- Verification: merged head green (gofmt, vet, build, full go test -race list on 10.10.11.114), e2e 70/70,
  pugleaf-verifier build_webserver.sh + curl + Chromium screenshots without console errors.
- Leftovers: cosmetic ("Spam0" spacing, "Read whole thread" twice, mobile Date column truncated); history
  restoration between bare URLs of one thread reloads the list (scroll/focus lost); issue-candidates.md: whole-thread
  page counts hidden replies, NULL date_sent in GetArticleByNum, MemThreadCache writer, /articles/{n}/preview without
  caller, GetThreadTreeHTML/readTemplateFile test-only, static directory listing, unknown section 303.
  Pool container 10.10.10.43 keeps Go 1.27.4, user matrix and Chromium from the verifier run.
