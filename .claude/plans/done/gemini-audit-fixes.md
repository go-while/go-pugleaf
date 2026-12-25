# Plan: fixes from the Gemini audit (fact-checked)

## Context
The outside report (Gemini Antigravity, 27 findings) is fact-checked against testing-001 9bd3f819:
/claude/projects/go-pugleaf/reviews/gemini-audit-2026-12-11/factcheck.md (report copy: gemini-report.md there; v2 report and factcheck-v2.md for the second pass).
Verdicts: 5 confirmed, 18 partly, 4 refuted (H-01, M-08, L-01, L-02). Only the parts that hold are fixed here, each
with the smallest change named in factcheck.md (section per ID has file:line evidence). Simple and stupid: no new
machinery, one finding = a few lines.

## Fixes (severity = our own, not the report's)
### NNTP intake / server
- H-06 (High): `buildIncomingArticle`: refuse when `len(newsgroups) > MaxCrossPosts()` before any `GetNewsgroupPointer`.
- H-07 (Med): `injectProtoArticle`: refuse POST with an `Approved:` header (no moderator role exists). Closes BUGS.md:24.
- H-08 (Low): no `rememberReject` on TAKETHIS/IHAVE parse failure or Message-ID mismatch (nntp-cmd-posting.go:193, :202, :366, :374).
- H-09 (Low-Med): `initGroupDB`: run `cleanupIdleGroups` when `openDBsNum >= MaxOpenDatabases`.
- M-02 (Med): `batchThreadPlacements` (db_batch.go:1677): look up only the nearest 64 references.
- M-04 (Low-Med): unauth TAKETHIS reads with limit 1 (discard); wildmat split once before the group loop; ArticleCmdDelay in `xhdrByMessageID`.
- M-03 (Low): muted web user (`users.no_posting`) refused on NNTP POST.
- Per-peer inbound limit (the user's question 2026-12-11): count inbound connections per peer, refuse above `peers.max_conns`.
### Fetcher (report v2)
- H-09 (Med, confirmed partly in factcheck-v2.md: no byte cap, msgid check commented out at proc_DLArt.go:838): fetcher's Message-ID XHDR read caps a line at 4 KiB (msgid max
  250 octets). Too long: log it, drop the reply, close the connection, reopen after 10 s; the same range hitting it
  again doubles the pause (10, 20, 40, 80, 160 s); when the next pause would pass 5 min the range is skipped (logged).
  No retry counter: about 310 s in total, then skip. Also re-enable the msgid check (ValidMessageID) before caching. Simple; one small test at most (the user,
  2026-12-11).
- H-10 (Low, optional): GROUP first/last not range-checked, `batchEnd+1` wraps (nntp-client-commands.go:822, 839,
  892); needs a hostile server or a bit flip. One range check in `selectGroupLocked`.
- H-08+ (Low): abort on any greeting error (nntp-client.go:520).

### Outbound client
- H-11 (Low): nntp-transfer-demuxer.go:248 `if err != nil {` (multi-line reply = error, connection closed).
- H-12 (Low-Med): delete `c.dconn.setMaxLine(0)` at nntp-client-compress.go:117.
### Web
- H-02 (Med): drop the `user.ID == 1` admin shortcut (isAdmin, usermgr); migration grants admin to user 1 where it exists; README step 3 `usermgr -create ... -admin`.
- H-10 (Med): one bcrypt semaphore (NumCPU) for web login/register and NNTP AUTHINFO.
- H-05 (Low): httpclientip.go:34 join all `X-Forwarded-For` lines.
- H-13 (Low-Med): `/` and `/stats` use the cached active-group count, not `GetActiveNewsgroups()`.
- H-03/H-04 (Low, /api/thread-tree only, off by default): `CacheTreeStructure` no insert for a missing root; `BuildThreadTree` refuses above `ThreadChildListDefaultMaxLen`.
- M-01 (Low-Med): both article caches also evict by byte size.
- M-05 (Med disk): `validateEmail` caps 254 bytes and runs in `profileUpdate`.
- M-06 (Low): web posts refuse reserved names, honour `max_art_size`, refuse control chars in Subject.
- M-07 (Low): `SearchUserByComputedHash` also searches `nntp_users.username`.
- M-09 (Low): logout POST-only; `generateRandomHex(32)` for the NNTP reset; new session after a password change.
- M-10 (Low): `groupsPage` uses `clampOffsetPage`.
### Web (report v2)
- H-12 (Low): delete the unused `/api/thread-tree` route (also covers H-03/H-04 above).
- M-10 (Low): escape `\ % _` in the /hierarchy-groups LIKE (queries.go:3090, 3125).
- L-01 (Low-Med): drop the `[TREE:CROSSPOST]` log line and skip the unused `calculateTreeStats`.
- L-02 (Low): `url.PathEscape` in fallback redirects and breadcrumbs; call the search index `invalidate()` from admin group updates.

### Tools
- M-11 (Low): backup-importer checked type assertion (main.go:339) and `IsValidGroupName` before `EnsureNewsgroup`.
- L-03 (Low): fetcher `.list` scanner buffer 1 MiB; `mountDisc` absolute image path.

## Decisions for the user (not in the fixes until answered)
- H-02: default `registration_enabled` false for new databases?
- H-05: default trusted proxies loopback only (arc1-ca/web-mo1 flags to check first)?
- H-10: login lockout per (ip, user) instead of per user?
- M-03: `peers.in_enabled` column (existing rows 1)?
- L-04: delete the unwired bridges (internal/matrix, internal/fediverse, processor/bridges.go)?
- Extra (not in the report): `nntp-analyze -compress` defaults to true (cmd/nntp-analyze/main.go:190).

## Waves
Integration branch `plan-gemini-audit-fixes` in /claude/trees/go-pugleaf/plan-gemini-audit-fixes, from origin/testing-001 9bd3f819
(the main checkout stays on plan-history-v3 with its local edits).

### Wave 0 (inline)
- internal/common/bcryptlimit.go: `BcryptCompare` / `BcryptHash` behind one NumCPU semaphore (H-10).

### Wave 1 (parallel, disjoint files)
- slice `nntp-server`: H-06, H-07, H-08, M-03 mute, M-04, per-peer inbound limit. Owns internal/nntp server-side
  files (nntp-cmd-*.go, nntp-server*.go, nntp-peers.go, nntp-server-lineio.go) and their tests.
- slice `nntp-client`: H-09 (v2), H-10, H-08+, H-11 (v1), H-12 (v1 COMPRESS), L-03 `.list` scanner. Owns
  internal/nntp client-side files (nntp-client*.go, nntp-transfer-demuxer.go, nntp-backend-pool.go), internal/processor/,
  cmd/nntp-fetcher/ and their tests.
- slice `database`: H-09 (v1, initGroupDB), M-02, M-01 both caches, M-07 hash search, M-10 LIKE escape, L-01 tree log +
  stats, bcrypt calls -> common.Bcrypt* in db_nntp_users.go and peers.go. Owns internal/database/ (no migrations),
  internal/cache/ and their tests.
- slice `web`: H-02 (isAdmin, usermgr, new migration, README step 3), H-05, H-13, H-12 (v2: delete /api/thread-tree
  route and handler), M-05, M-06, M-09, M-10 groupsPage clamp, L-02, bcrypt calls -> common.Bcrypt* in web_auth.go and
  web_login.go. Owns internal/web/, web/templates/, cmd/usermgr/, internal/database/migrations/ (new file only), README.md.
- slice `tools`: M-11 backup-importer, L-03 mountDisc absolute path. Owns cmd/backup-importer/, cmd/mbox-importer/disc.go.

## Checks
CLAUDE.md checks on a test host through jobq.sh; one test per fix where practical (H-06, H-07, H-08, H-11, H-12, per-peer limit).

## Progress (2026-12-11)
- Wave 0: 6ed2c68b (bcrypt limiter). Wave 1 slices merged into plan-gemini-audit-fixes: tools ab0107f5, database
  09421dab, web 2164d9d6, nntp-client c9fdd4c5, nntp-server (merge after the user's decision: every established
  connection from a peer counts against max_conns); follow-ups 0519d13a (admin count), 3f1bbca7 (post430 test peer).
- Review r1: Opus 7/10, F1 (Med, too-many-groups not remembered) and F2 (Low, peer TAKETHIS drain bound) fixed in
  c78185bd with a test; report /claude/projects/go-pugleaf/reviews/gemini-audit-2026-12-11/r1-opus.md.
- Checks: full list green on 10.10.10.44 at 3f1bbca7 (34 packages, three binaries built); nntp + nntp-server green at c78185bd.
- Rollout note: peers.max_conns is now also the inbound total per peer.

## Outcome
- Integration branch plan-gemini-audit-fixes (head c78185bd), merged into testing-001 as b5324642 on 2026-12-11 (not pushed).
- Worktrees (left for the user): /claude/trees/go-pugleaf/plan-gemini-audit-fixes, gaf-nntp-server, gaf-nntp-client,
  gaf-database, gaf-web, gaf-tools (branches worktree-gaf-*); harness-made empty ones agent-a* are unused.
- Checks green on a test host (full list at 3f1bbca7, nntp + nntp-server at c78185bd); review r1 Opus 7/10, F1/F2 fixed.
- Open, by the user's choice: registration default, trusted-proxy default, login lockout key, peers.in_enabled,
  unwired bridges, nntp-analyze -compress default. Notes from r1 (not findings): late slot release can give one 400 on
  an immediate reconnect; hash search checks web names before NNTP names; skip path bypasses commitThenProgress.
- Deploy note: peers.max_conns is now also each peer's inbound total (go.pugleaf.net peers have 2-3).
