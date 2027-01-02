# Deploying the go-pugleaf web server

Operational notes for `cmd/web`. Everything here reflects the `web-sqlite-hardening`,
`web-sqlite-leftovers` and `web-redesign` plans; behaviour that changed is called out so an upgrade is
not a surprise. The page layout and the reader's URLs are described in
[`internal/web/README.md`](../internal/web/README.md).

## Reverse proxy

`cmd/web` speaks plain HTTP and expects a proxy in front of it.

**Trusted proxies.** `ReverseProxyAddr` (admin settings) lists the peers whose forwarded headers are
believed, as IPs or CIDRs separated by commas (semicolons and whitespace are accepted and stored as
commas). When it is empty the defaults are used:

```
127.0.0.0/8   ::1   10.0.0.0/8   172.16.0.0/12   192.168.0.0/16   fc00::/7
```

The single value `off` trusts no peer. It is for a server without a proxy in front: behind a proxy that
ends TLS, the server would take every request as plain HTTP from the proxy's own address.

A proxy that is not covered makes every visitor appear to come from the proxy's own address. An
entry that is not an IP or CIDR is never skipped: the admin form refuses to save the list, and a bad
value already in the config table makes the webserver refuse to start, with a log line naming the
entry (fix the row and restart). The effective list and the header in use are logged once at startup:

```
[WEB]: Trusted reverse proxies: [127.0.0.0/8 ::1/128 10.0.0.0/8 ...] | client IP header: [X-Forwarded-For]
```

**Which header.** Only **one** header is consulted, chosen by the `ReverseProxyIPHeader` setting:
`X-Forwarded-For` (default) or `X-Real-IP`. Trusting both is unsafe — a proxy that sets only one of
them lets a client supply the other, and the spoofed address would reach the BadIPs block and
`last_login_ip`. Set it to whatever your proxy actually writes. **The change takes effect after a
restart.** An unsupported value is logged and falls back to `X-Forwarded-For`:

```
[WEB]: Unknown ReverseProxyIPHeader 'X-Client-Ip', using X-Forwarded-For (valid: X-Forwarded-For, X-Real-IP)
```

nginx, for the default setting:

```nginx
proxy_set_header Host              $http_host;
proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
proxy_set_header X-Forwarded-Proto $scheme;
```

If you prefer `X-Real-IP`, set `ReverseProxyIPHeader=X-Real-IP` and send
`proxy_set_header X-Real-IP $remote_addr;`. Do not rely on both.

**`Host` must be passed through unchanged** (`$http_host`, not `$host`). The CSRF check compares
`Origin` against `Host` (`internal/web/webserver.go:59-74`), so a proxy that rewrites `Host` makes
**every browser POST fail with `403 cross-origin request rejected`** — logins, posting and every
admin form. This is the single most common way to break a working install with a proxy config change.

**Request body size.** The web server caps every request body at 1 MiB. Only the site-post form
(`POST /SitePostSubmit`) may be larger: six times the configured `WebPostMaxArticleSize` plus 64 KiB when
that exceeds 1 MiB (the admin settings page moves the cap with the size, 32 KiB by default and at most 1 MiB;
`-webpostmaxsize` stores up to 16 MiB). Without a login nothing of its body is read. A form past the cap gets `413`,
a multipart body `415`: there is no upload feature. A proxy's own limit (`client_max_body_size`) only
needs to allow that much.

**Untrusted forwarders.** When a loopback or private peer that is *not* in the trusted list sends
`X-Forwarded-For` or `X-Real-IP`, its headers are ignored and logged once per IP:

```
[WEB]: ignoring forwarded client IP headers from untrusted proxy 172.17.0.1: add it to ReverseProxyAddr
```

That is the line to look for when every visitor shares one IP, or when cookies unexpectedly lose
`Secure`. At most 256 addresses are remembered; past that a single suppression line is logged and
further notices stop.

## Sessions

- Tokens are **hashed at rest**: `users.session_id` holds `hex(sha256(token))` and the raw token
  only exists in the cookie, so a database copy does not yield working sessions.
- **Migration 0028 clears every session**, so all users log in once after the upgrade. Expected.
- The idle timeout is **55–60 minutes**. The server-side expiry slides at most once every 5 minutes
  (one write per user per 5 minutes rather than one per page view), and the cookie's `Max-Age`
  follows the server-side expiry, so a browser no longer holds a valid-looking cookie for a session
  the server has already dropped.
- **Lockout**: `MaxLoginAttempts` within `LoginLockoutTime`, tracked in `users.login_attempt_at`.
  Logging out and the 15-minute session cleanup no longer restart a running lockout window.

## CSRF

State-changing requests are rejected when `Sec-Fetch-Site` or `Origin` says the request is
cross-site; same-origin and direct navigations are allowed. Browsers that send neither header are not
blocked by this check. Rejections are logged with `[WEB]`, but **sampled to at most one line per
second** — when diagnosing "all forms suddenly 403", the log undercounts, so do not judge the scale
from the line count. The usual cause is a rewritten `Host` (see above).

## SQLite

- **Foreign keys are enforced.** Before deploying onto an existing data directory, run
  `PRAGMA foreign_key_check;` on a **copy** of `data/cfg/pugleaf.sq3` and the group DBs; rows that
  violate a constraint will start failing writes rather than being silently accepted.
- Group databases use WAL. **Migration 0009 drops indexes on first open of each group DB**, which is
  a one-time cost proportional to group size — expect a slow first open on large groups after an
  upgrade, not a hang.
- Busy errors are retried; the retry budget measures **time spent busy**, not total elapsed time, so
  a long-running batch that hits contention at the end is still retried.
- The main DB connection pool (`MaxOpenConns 100`, `MaxIdleConns 25`) was measured and left
  unchanged — see [`perf/main-db-pool.md`](perf/main-db-pool.md). The memory ceiling is
  `open connections × CacheSize` (16 MiB per connection), so `CacheSize` is the lever if that matters,
  not the pool size. Both are hardcoded in `internal/database/db_init.go` (`DefaultDBConfig`): changing
  either is a code change, not a setting.

## Templates and static files

Templates, static files and the favicon are embedded in the binary, parsed once and cached for the
process lifetime; no `web/` directory is needed next to the binary (an optional `web/robots.txt` is
still read from disk, see below). Set `PUGLEAF_DEV_TEMPLATES=1` to re-parse `web/templates/` from disk
on every request while editing templates.

- **Versioned assets.** Files under `/static/` are answered with `Cache-Control: public, max-age=3600`.
  The UI's own stylesheets and scripts (`css/pugleaf.css`, `css/reader.css`, `css/admin.css`,
  `js/theme-init.js`, `js/pugleaf.js`, `js/reader.js`, `js/favorites.js`) are linked with
  `?v=<version>` (the binary's `AppVersion`), so browsers fetch the new files right after an upgrade
  instead of keeping the old ones for up to an hour; Bootstrap 5.3.7 and Bootstrap Icons 1.13.1 carry
  their version in the path. A caching proxy in front must keep the query string in its cache key
  (nginx's default `proxy_cache_key`, `$scheme$proxy_host$request_uri`, does).
- **No external CDN.** Every stylesheet, font, script and image a page uses comes from `/static/` on
  this server; browsers need no access to other hosts.
- **Removed files.** The old themes and the old tree view are gone from the binary:
  `/static/theme-rocksolid.css`, `/static/theme-switcher.js`, `/static/theme-bootstrap.css`,
  `/static/js/thread-tree.js`, `/static/css/thread-tree.css`, `/static/icons.html`, everything under
  `/static/fonts/`, and the `/demo/thread-tree` page. The static files answer 404; `/demo/thread-tree`
  answers 301 to `/demo/thread-tree/`, which answers 404. A custom page or proxy rule that links to
  them must be changed.
- **CSP.** The webserver sends `Content-Security-Policy` on every response
  (`contentSecurityPolicy` in `internal/web/webserver_core_routes.go`), together with
  `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff` and
  `Referrer-Policy: strict-origin-when-cross-origin`. The policy is:

  ```
  default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline';
  font-src 'self' data:; img-src 'self' data:; connect-src 'self'; object-src 'none';
  base-uri 'self'; frame-ancestors 'none'; form-action 'self'
  ```

  It names no other host: a page (or a custom template) that tried to load a stylesheet, font or
  script from a CDN would be blocked by the browser. Do not add a second CSP in the proxy: a browser
  enforces every policy it receives, so the stricter one wins and can break pages.

## Search engines and robots

- **`/robots.txt`** is the file `web/robots.txt` below the **working directory**, when it exists at
  start-up (a restart is needed after creating or removing it; edits to an existing file apply at
  once, it is read on every request). Without it the answer is `User-agent: *` / `Disallow:`, which
  allows everything. The webserver serves no sitemap: `/sitemap.xml` always answers 404 and reads no
  file.
- **`web/robots.template.txt`** is a starting point: copy it to `web/robots.txt`. It shuts out a list
  of AI and scraper bots completely. Every other crawler is asked to skip URLs whose query has one of
  the keys `pane`, `open`, `expand`, `sort`, `order`, `cdate` or `cursor`, and everything under
  `/nav/`. Everything else stays crawlable, among it group pages and their threads-view pages
  (`?page=N`, the way to older threads), thread views, article and message-id pages and the
  whole-thread pages. The `sort` rule also covers the sort buttons of `/hierarchies`,
  `/hierarchy/...` and the section pages `/{section}`; their default-sort pages and `?page=` links
  stay crawlable (the `/hierarchy/...` pager appends `&sort=<key>` for a non-default sort, so those
  pages are skipped too). The rules use the `*` wildcard of RFC 9309, which Google, Bing and Yandex
  honour; a crawler without wildcard support reads those rules as plain path prefixes that match
  nothing, and still sees the noindex markers below.
- **Groups without a thread index.** The template skips the flat list's cursor pages
  (`?cdate=...&cursor=...`). In a group imported with `-no-threading`, whose reader shows only the flat
  list, a crawler therefore reaches the articles past the newest 100 only through the older/newer links
  of the article pages, one hop per article. Remove the `cdate`/`cursor` lines if that is too slow for
  you.
- Independently of robots.txt, the reader marks what should not be indexed: fragments (`?pane=list`,
  `?pane=article`) and `/nav/tree` send `X-Robots-Tag: noindex` and `Cache-Control: private,
  no-store` (their content depends on the viewer, so no proxy may store them); group pages
  (`/groups/{g}`) and article and message-id pages with `?open=` or `?expand=` carry
  `<meta name="robots" content="noindex, follow">` (a thread view `/groups/{g}/threads/{root}` with
  those parameters does not). The group, thread-view, article and message-id pages name their
  canonical URL (`rel=canonical`): an article's is `/groups/{g}/articles/{n}` without list state, also
  on its message-id URL; a thread view's is `/groups/{g}/threads/{root}`. The whole-thread page
  `/groups/{g}/thread/{root}` has no canonical link.

## Old links (301)

The reader replaced the old thread list, tree view and section group pages. Their URLs answer
**301 Moved Permanently** after the same group (404) and number (400) checks as before; whether the
article or thread exists, or is hidden, is decided at the target, so a redirect tells nothing about it.

| Old URL | Redirects to |
|---|---|
| `/groups/{g}/threads[?page=N]` | `/groups/{g}[?page=N]` (only the page is kept; the group opens in its default view) |
| `/groups/{g}/tree/{root}` | `/groups/{g}/threads/{root}` |
| `/{section}/{g}/` | `/groups/{g}` |
| `/{section}/{g}/articles/{n}` | `/groups/{g}/articles/{n}` |
| `/{section}/{g}/message/{mid}` | `/groups/{g}/message/{mid}` |
| `/{section}/{g}/tree/{root}` | `/groups/{g}/threads/{root}` |

The 301s carry no `Cache-Control`, so browsers and caching proxies may keep them indefinitely, which is
intended: the targets do not change. The one redirect that depends on the viewer, a thread URL whose
number is a reply (`/groups/{g}/threads/{reply}` to the thread it belongs to), is a **302**, which
caches do not keep. `/{section}` stays a page listing the section's groups.

Two old URL forms still answer 200 but mean something else now: `/groups/{g}?page=N` is page N of
the threads view (50 threads per page) on a group with a thread index, no longer page N of 128
articles; and `/groups/{g}?cursor=N` without the `cdate=` key that the reader's own links carry starts
the flat list at the newest article.

The paths `/favorites` and `/nav` are built in now. A section with one of these names cannot be opened
any more: it is no longer linked, and the webserver logs this at start-up and again whenever the
sections are changed in Admin > Sections (each reload of the sections cache):

```
[WEB]: Warning: section 'nav' is shadowed by the built-in path /nav and cannot be opened: rename it in Admin > Sections
```

## Favorites (migration 0040)

Logged-in users keep favorite newsgroups on the server; guests keep them in their browser
(`localStorage`) and are offered an import after logging in. The first start of the new binary applies
main-database migration `0040_main_user_favorite_groups.sql` automatically, like every main migration:
it creates the empty table `user_favorite_groups` (rows deleted with their user or newsgroup by
`ON DELETE CASCADE`) and two indexes, and changes no existing table, so it is quick on any install.
Back up `<data>/cfg/pugleaf.sq3` before the upgrade as usual; afterwards that file also holds the
favorites. A user keeps at most 200 favorites; one import posts at most 500 names.

## Data directory

Both `cmd/web` and `cmd/nntp-fetcher` honour `-data`; nothing falls back to a `./data` relative to
the working directory any more. The fetcher's progress database lives at
`<data>/progress.db/progress.db`, provider list caches at `<data>/cache/`, and group databases at
`<data>/db/<md5(group)>/<sanitized-group>.db`.

The fetcher exits with a clear error when no provider is **enabled**, instead of panicking:

```
[FETCHER]: No enabled provider backend available (23 providers, none enabled)
```

## Known limitations

- The API article listing `/api/v1/groups/{group}/overview` clamps `?page=` to **101**
  (`maxOffsetArticles/pageSize + 1` = 12800/128 + 1, `clampOffsetPage` in
  `internal/web/web_apiHandlers.go`) and then sets `X-Page-Clamped: 1`; deeper articles are reachable
  with `?cursor=<article_num>`. The web reader has no such limit on articles: its flat view pages by
  keyset (`?cursor=` with `cdate=`). Its threads view clamps `?page=` to **1001** (50 threads per page,
  `ThreadRootsMaxOffset` 50000 in `internal/database/thread_list.go`) silently; the pager shows no
  Next link past that page; the rest of a very large group is reached with the reversed order
  (`order=asc`) or in the flat view.
- The bad-bots and blocked-IP lists both apply immediately when saved from the admin settings form.
- `MaxCrossPosts` (admin settings, default 9, range 1-99) is the most newsgroups one article may list;
  the web post form, the NNTP intake and the fetcher reject articles above it. The webserver applies a
  change at once, the other processes within the config cache refresh interval (5 minutes), no restart.
  The `ReverseProxyIPHeader` and `ReverseProxyAddr` settings need a web server restart.

## Auditing old web posts

`build/audit-web-posts` is read-only and reports web posts whose stored headers contain injected
lines (CR/LF smuggled into a display name, subject or reply message-id) — possible for posts
accepted before the header validation landed.

```
./build_audit-web-posts.sh
./build/audit-web-posts -strict -data ./data   # -strict: refuse rather than risk touching the dir
./build/audit-web-posts -data ./data           # add -all to scan every article of those groups
```

Exit codes: `0` clean, `1` something flagged, `2` error. Output is one TSV line per finding plus a
`checked=/flagged=/missing=` summary. **Remediation is manual** — the tool never writes.

It opens every database with `immutable=1` where it safely can, so it creates nothing next to your
data. If a database has a pending `-wal` (a writer is running, or one exited without checkpointing)
it warns and falls back to a plain read-only open, which *can* let SQLite create `-shm`/`-wal` files.
Use `-strict` to refuse those databases instead, or audit a copy. For a guaranteed-zero-touch run,
stop the writers first.
