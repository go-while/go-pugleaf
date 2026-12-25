# internal/web

net/http web gateway for go-pugleaf: the public site with the three-pane newsgroup reader, the
JSON API under `/api/v1`, and the admin UI.
Started from `cmd/web`, which owns the process lifecycle; this package owns the HTTP surface.
Routing, the request context and client-IP handling come from three in-package adapter files that replaced
the former third-party web framework: `httprouter.go` (router on `net/http` ServeMux, middleware chain),
`httpctx.go` (request/response context) and `httpclientip.go` (trusted-proxy client IP). The router caps every
request body at 1 MiB (`Router.SetMaxBodyBytes`); only `POST /SitePostSubmit` gets its own cap, derived from
`WebPostMaxArticleSize` (`SetRouteMaxBodyBytes`). A urlencoded form past the cap is answered 413 and any
multipart body 415 before the route runs: there is no upload feature, so nothing is ever spooled to disk.

For signatures and details use `go doc ./internal/web` — this file is a map, not an API reference.
Deployment and operational behaviour (reverse proxy, sessions, CSRF, `-data`, robots, the redirects of
old links) live in [`docs/web-deployment.md`](../../docs/web-deployment.md).

## Page layout

Every HTML page is `web/templates/base.html` plus the page's own templates (`renderPage` in
`web_templates.go`); the admin pages, the error page and the AI chat use the same shell. `base.html`
draws the header (pug logo, newsgroup search, main navigation, theme button, account menu or
Log in / Register), the sidebar, the main area and the footer (Help, IRC, Stats, News and a quiet
"In memoriam" link to `/SiteMemory`). Page templates fill the blocks `head`, `layout` (`page`, or
`panes` for the reader), `breadcrumb`, `content` and `scripts`.

`web_shell.go` fills `ShellData` (`TemplateData.Shell`, set by `getBaseTemplateData` in `web_utils.go`)
once per request:

- `Mode`: `admin` for `/admin` and `/admin/...`, else `reader`. The admin sidebar lists the admin
  sections (`/admin?tab=...`, `/admin/peers`, `/admin/peers/stats`) with the current one marked; the reader
  sidebar shows Favorites, the current group with its hierarchy ancestors, and the "Newsgroups" tree
  (the 40 largest hierarchies, cached for a minute, plus "All hierarchies"). Sections follow in both modes.
- `Favorites` / `GuestFavs`: a logged-in user's favorite groups (inactive ones only for admins), or for
  guests an empty list that `favorites.js` fills from the browser.
- `ReturnTo`: this page as a local URL (through `safeRedirect`) for the login link and the favorites forms.
- `AssetVersion`: `config.AppVersion`, appended as `?v=` to the shell's own CSS and JS links, so a new
  release is not served from an old browser cache.

The shell never reads the flash messages (reading one consumes it).

Static files are embedded (`embedded_static.go`, served under `/static/` with `Cache-Control: public,
max-age=3600`). Bootstrap 5.3.7 and Bootstrap Icons 1.13.1 are local copies under `static/`; no page
loads anything from another host. The files of the redesigned UI:

| File | Role |
|---|---|
| `static/css/pugleaf.css` | design tokens on `[data-bs-theme]` (light and dark), shell layout, shared component classes (`pl-panel`, `pl-table`, `pl-btn`, `pl-badge`, `pl-pager`, `pl-form`, ...), mobile sidebar |
| `static/css/reader.css` | reader panes: thread list (treegrid with connector guides, sticky column headers), article pane, whole-thread page; the panes stack below 768px |
| `static/css/admin.css` | admin pages only (rules scoped to `.pl-mode-admin`) |
| `static/js/theme-init.js` | loaded in `<head>`: sets `data-bs-theme` from the stored theme before the page paints |
| `static/js/pugleaf.js` | theme button, account menu, `/` focuses the search, Escape closes the mobile sidebar, pane splitters (size kept in `localStorage` `pugleaf.split.*`) |
| `static/js/reader.js` | reader keyboard navigation and pane loading without page reloads (see below); every non-admin page |
| `static/js/favorites.js` | guest favorites in `localStorage`, the import offer after login, drag-and-drop order on `/favorites`; every non-admin page |
| `static/logos/pug.svg` | header logo and page icon |

Every page and form works without JavaScript. New code adds no inline `<script>`; HTML from the server
is inserted by one function only (`swapFragment` in `reader.js`), and only for fragments fetched from
this origin.

**Theme.** `auto` (the default: follows the system's light/dark setting), `light` or `dark`; the header
button cycles through them and stores the choice per browser in `localStorage` (`pugleaf.theme`).
Without JavaScript the light theme is used.

## Reader

| URL | What it shows |
|---|---|
| `/groups/{g}` | the group: list pane and, in the article pane, the group summary |
| `/groups/{g}/threads/{root}` | one thread, expanded in the list pane (the canonical thread URL) |
| `/groups/{g}/articles/{n}` | article `n` in the article pane, the list beside it |
| `/groups/{g}/message/{mid}` | the same article view by message-id, `rel=canonical` to `/groups/{g}/articles/{n}` |
| `/groups/{g}/thread/{root}` | "Read whole thread": every article of the thread with its body, 50 replies per page (`?page=`) |
| `/nav/tree?path=<hierarchy>` | one level of the sidebar tree as a fragment (at most 100 entries each of sub-hierarchies and groups, then a "More" link) |

**List state** (query of the group, thread and article URLs; `ListState` in `threadview.go`; every
value is validated, and parameters at their default are left out of the links):

- `view=threads|flat`: the default is `threads` when the group has a thread index (`thread_cache` rows),
  else `flat` with a note; groups imported with `-no-threading` therefore open in the flat view.
- `sort` and `order`: the threads view sorts the whole group by `activity` (default, newest first) or
  `replies`, the flat view by `date`; `subject`, `from` and `lines` only sort the rows of the current page.
- `page=N`: threads view, 50 threads per page, clamped to page 1001 (`ThreadRootsMaxOffset` 50000).
- `cursor=<n>&cdate=<date key>`: flat view, 100 articles per page by keyset (the last row of the
  previous page); a cursor implies the flat view and is ignored without a valid `cdate`.
- `open=<root>`: threads view, that thread expanded; `expand=all`: every thread of the page expanded.
  One page shows at most 1000 rows (the thread view 2000); a thread that does not fit stays collapsed
  with a note that links to its thread view or the whole-thread page.

An article URL with list state keeps that list in the list pane with row `n` selected. A bare article
URL (a deep link) shows `n`'s thread when its root is visible and has a `thread_cache` row, else the flat
list positioned at `n`. A thread URL whose root is a reply answers 302 (it depends on the viewer) to the
thread the reply belongs to.

**Fragments.** `?pane=list` or `?pane=article` on the group, thread and article URLs returns only that
pane (`writeTemplateSet` without the shell), after the same access and hidden-article checks.
`reader.js` uses them for twisties, sorts, views, pagers and opening articles, and keeps the address bar
in step (`pushState`/`popstate`). Fragments and `/nav/tree` send `X-Robots-Tag: noindex` and
`Cache-Control: private, no-store`. Group pages and article/message-id pages with `open=` or `expand=`
carry `<meta name="robots" content="noindex, follow">`; a thread view with them does not (`renderReader`
gets `noIndex` false there). `reader.html` names the canonical URL (`rel=canonical`) of the group,
thread-view and article/message-id pages; the whole-thread page has none.

**Keyboard** (`reader.js`): the list is a `role="treegrid"` with a roving tabindex: arrow keys, Page
Up/Down, Home/End, Right/Left expand and collapse, Enter opens the article; `n` / `p` open the next or
previous article of the list.

**Article pane.** Subject, author, date and size; message details and full headers in `<details>`;
quote levels and the signature styled in the body. Buttons: previous / next / parent in the thread,
older / newer in the group, "Read whole thread", Reply (`POST /SitePost`) and Spam for logged-in users,
Not spam / Hide / Unhide for admins. The spam and hide forms post to
`/groups/{g}/articles/{n}/{spam|hide|decrement-spam|unhide}` and return to the reader URL of the
`Referer` with its list state (`readerReturnURL` in `webgroupPage.go`).

**Hidden articles** (an article with a hide counter above 0). Hidden thread roots are never listed, and
the flat list leaves hidden articles out. For non-admins a hidden reply shows as "[hidden article]"
without author, date, sizes or link; a hidden article, its fragments and its message-id URL, and the
thread view and whole-thread page of a hidden root answer the same 404 as a missing one; older/newer
skip hidden articles. Admins open hidden articles directly and see them with a badge. The flags are read
from the group database (`GetArticleFlags`), never from a cached article.

**No database writes on GET.** The reader handlers (`web_readerPage.go`, `web_articlePage.go`,
`web_threadPage.go`) only read, with the queries of `internal/database/thread_list.go` and the article
and thread-cache readers; unlike `GetThreadTreeView` (still used by the JSON `/api/thread-tree`), they
store no `cached_trees`/`tree_stats` rows. Every request has fixed bounds (threads per page, row budgets,
batched `IN` queries).

**Legacy URLs.** These answer 301 after the same group (404) and number (400) checks as before:

| Old URL | Redirects to |
|---|---|
| `/groups/{g}/threads[?page=N]` | `/groups/{g}[?page=N]` (the default view of the group) |
| `/groups/{g}/tree/{root}` | `/groups/{g}/threads/{root}` |
| `/{section}/{g}/` | `/groups/{g}` (no query carried over) |
| `/{section}/{g}/articles/{n}` | `/groups/{g}/articles/{n}` |
| `/{section}/{g}/message/{mid}` | `/groups/{g}/message/{mid}` |
| `/{section}/{g}/tree/{root}` | `/groups/{g}/threads/{root}` |

`/{section}` itself stays a page listing the section's groups.

## Favorites

Logged-in users keep their favorite groups in the main database (table `user_favorite_groups`,
migration 0040, `internal/database/user_favorites.go`, at most 200 per user); guests keep them in the
browser (`localStorage` `pugleaf.favorites.v1`, `favorites.js`). The star next to a group's name adds or
removes it: a form for users, a button that `favorites.js` handles for guests (without JavaScript a guest
gets a login link instead). `GET /favorites` manages the list without JavaScript; with JavaScript the
rows can also be dragged.

`web_favorites.go`: `POST /favorites/add`, `/remove`, `/move` (`dir=up|down`), `/reorder` (`order`) and
`/import` (`groups`, at most 500 names). Without a session a POST redirects to the login page and writes
nothing (303 to `/login?redirect=...`); a group must exist and be active (any existing group for
admins). A successful POST answers 303 to its `return` field through `safeRedirect`, with `?fav=full`
when the list is full and `?fav_imported=1` after an import, never a flash. A group the viewer may not
open gets the 404 page, a failed database write the 500 page, and a bad `dir` or too many names 400. After login `favorites.js` offers to import the browser's favorites that are
not on the server yet; the browser list is only cleared when the user chooses "Forget them".

## Server and routing

| File | Responsibility |
|---|---|
| `webserver.go` | `WebServer` lifecycle: `Start`, `serveOn`, `Shutdown` (drains in-flight requests, then cancels their contexts); `rootHandler` (CSRF protection around the router) |
| `webserver_core_routes.go` | `NewWebServer`, route table, middleware order, CSP, trusted proxies and the client-IP header, background goroutine starts, `knownNonSectionPaths` |
| `web_templates.go` | template parsing and the process-wide template cache; `renderPage`, `renderTemplateSet`, `writeTemplateSet`, `publicErrorDetail` |
| `web_shell.go` | `ShellData` for `base.html` (see above) |
| `web_helpers.go` | `checkGroupAccess` / `checkGroupAccessAPI` — the group existence and active checks every group route funnels through |
| `web_utils.go` | `renderError`, `getBaseTemplateData` and other shared render helpers |
| `embedded_static.go` | the embedded `static/*` FS and the `/static/*` handler, which serves it through `http.FileServer` (so Go's own mime table decides content types) |
| `cronjobs.go` | `CronJobManager`: loads jobs from the DB on an interval and starts/stops them |
| `web_session_cleanup.go` | periodic expiry of stale sessions |

Every response carries the headers of `SecureHeaders` (`httprouter.go`): `X-Frame-Options: DENY`,
`X-Content-Type-Options: nosniff`, `Referrer-Policy: strict-origin-when-cross-origin` and the CSP
(`contentSecurityPolicy`). The CSP allows scripts, styles, fonts, images and connections from this site
only (plus `'unsafe-inline'` for scripts and styles, `data:` for images and fonts), no plugins, no
framing, and forms that post only to this site: `style-src 'self' 'unsafe-inline'`, `font-src 'self' data:`,
no other host.

Routes with a literal first segment (`/groups`, `/favorites`, `/nav`, `/admin`, ...) win over the section
routes (`/{section}/...`), which live in the router's fallback mux. A section named like one of these
paths can never be opened: it is not linked, and each load of the sections cache (at start-up and after
every change in Admin > Sections) logs a warning about it.

## Auth, sessions and users

| File | Responsibility |
|---|---|
| `web_auth.go` | session cookie and lookup, `isAdminRequest`, display-name validation, `safeRedirect` |
| `web_login.go` | login and logout, lockout handling |
| `web_registerPage.go` | registration |
| `web_profile.go` | profile form: email, password and display name |

Session tokens are stored hashed (`database.HashSessionToken`); the raw token only ever lives in
the cookie. The login lockout uses `users.login_attempt_at`, not `updated_at`.

## Public pages

| File | Responsibility |
|---|---|
| `web_homePage.go`, `web_newsPage.go`, `web_statsPage.go`, `web_helpPage.go`, `web_ircPage.go`, `web_memorialPage.go` | site pages |
| `web_groupsPage.go`, `web_hierarchiesPage.go`, `web_sectionsPage.go` | group index, hierarchy browsing, sections (and the section redirects) |
| `webgroupPage.go` | `/groups/{g}` (the reader) and the spam/hide POST handlers with their return URL |
| `web_readerPage.go`, `web_readerRoutes.go` | the reader's list pane, thread view, fragments, `/nav/tree` |
| `threadview.go` | `ListState`, thread rows (connector guides, hidden-article placeholder), sorts within a page, article body lines (quote depth, signature) |
| `web_articlePage.go` | article view by number or message-id, `articleHiddenFor` (hidden articles are 404 for non-admins) |
| `web_threadPage.go` | the whole-thread page `/groups/{g}/thread/{root}` |
| `web_groupThreadsPage.go`, `web_threadTreePage.go` | the 301s of the old thread list and tree views; `web_threadTreePage.go` also serves the JSON `/api/thread-tree` |
| `web_favorites.go` | favorites page, forms and star data |
| `web_groupsPage.go`, `group_search_index.go` | groups listing and the top bar group search `/groups?q=` (in-memory name index) |
| `web_searchPage.go` | the 301 of the old `/search` to `/groups?q=` |
| `web_sitePostPage.go` | web posting: validation, the RFC 5536 header block (`buildWebPostHeaders`), reservation and the post queue |
| `web_aichatPage.go` | AI chat proxy and its per-user/model history |

## API and admin

| File | Responsibility |
|---|---|
| `web_apiHandlers.go` | `/api/v1` handlers (groups, overview, article by number or message-id, threads, stats, article preview) and `requireAPIEnabled`; `getArticlePreview` also serves the web route `/groups/{group}/articles/{articleNum}/preview`, which works with the API disabled |
| `web_apitokens.go` | API token auth (`APIAuthRequired`) and buffered usage accounting |
| `web_admin.go`, `web_adminPage.go` | admin page data and dashboard |
| `web_admin_settings_unified.go` | the settings form: one entry per setting, with validator and success message |
| `web_admin_*.go` | per-area admin handlers (users, sections, newsgroups, providers, spam, cron, post queue, NNTP, Ollama, cache, API tokens, site news); `isAdmin` lives in `web_admin_userfuncs.go` |

The settings form (`web_admin_settings_unified.go`) deliberately shows real error text to the admin;
most other admin handlers use a generic message. Visitor-facing pages show `publicErrorDetail` and log
the detail with a `[WEB]` prefix.

## Tests

`testmain_test.go` owns the shared fixtures (`w0Srv`, `w0DB`, `w0Do`, `w0NewUser`, `w0NewGroup`,
`w0Name`, ...) and must not be edited by feature work. Tests never shut down `w0Srv`, never call
`t.Parallel` while mutating a global, and restore anything they change with `t.Cleanup`.
The redesigned UI is covered by `shell_test.go` (the shell), `reader_list_test.go`,
`reader_article_test.go`, `threadview_test.go` and `fav_handlers_test.go`.
End-to-end coverage lives in `scripts/test-web-hardening.sh`, `scripts/test-web-leftovers.sh` and
`scripts/test-web-redesign.sh`. The last one checks the redesigned UI against a real webserver: it builds
`cmd/web`, `cmd/usermgr` and `cmd/mbox-importer` into `$DATA/bin`, creates an admin and a normal user,
imports a threaded and a `-no-threading` group from generated mbox files, starts the webserver and checks
the reader URLs, fragments, legacy redirects, hidden articles, favorites (including a cross-site POST),
the admin tabs, the shell and the removed files over HTTP with curl. Run it on a test host only, never on
the workstation, from the checkout: `bash scripts/test-web-redesign.sh`. `DATA` (default
`./data-test-webui`; it must be `./data-test-<name>`, one level below the checkout) is the scratch root:
the script deletes it at the start (anything already in it is lost) and again on exit unless `KEEP=1`;
`PORT` (default 18970; 11980 is refused, and so is a port where something already answers) is the web
port; `NNTPHOST` overrides the resolvable host name it looks for. It needs `go`, `curl`, `timeout`,
`getent`, `awk`, `sed`, `grep` and `script` (util-linux) or `python3` (`sqlite3` is optional), prints PASS/FAIL per check and a summary, and exits with the number of failures (at most
125; 2 when the setup fails).
