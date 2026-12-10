# Issues (ideas and follow-ups not tied to a plan)

- **CI on push/PR (`.github/workflows/tests.yml`)** — recorded 2026-10-15 during `audit-delta-fixes` (plan Q2, OPS-4g).
  RESOLVED 2026-10-15: `tests.yml` exists (plan `followup-leftovers`) but runs on `workflow_dispatch` only, by user
  decision after the first push run; trigger it with `gh workflow run tests.yml` when wanted. The original proposal:
  Today the only workflow, `release.yml`, runs on a `v*` tag or a manual dispatch; pushes to `testing-001` and pull
  requests get no check from GitHub. Proposed: `tests.yml` on `push` (branches `testing-001`, `main`) and
  `pull_request` with the same `test` job the release workflow gets from D12 (`go vet ./...`, `go test -race` over the
  CLAUDE.md package list, `go-version-file: go.mod`) plus a `known-bugs` job (`continue-on-error: true`) running
  `PUGLEAF_KNOWN_BUGS=1 go test -count=1 ./internal/nntp/... ./cmd/nntp-server/...`. Known costs: the race run takes
  ~7 min locally (10–15 min on a free runner); a few NNTP tests are load sensitive (`AUTHINFO PASS` i/o timeouts seen
  when five suites ran at once), so expect an occasional red check until those timeouts are looked at.

- **Post queue: attempt counter for upstream 441 (`post_queue` table)** — recorded 2026-10-15 during the optional
  wave O1 of `audit-delta-fixes` (A-intake-10). A web post that the upstream server rejects with 441 is retried every
  10 s forever; the queue has no attempt column, so nothing ever parks it. Proposed: migration `0030_main_post_queue_attempts.sql`
  adding `attempts INTEGER NOT NULL DEFAULT 0` (and `last_error TEXT`), `ProcessPendingPosts` increments it on each
  441 and stops retrying after N (config key, default 5), the admin post-queue page shows the count and keeps the
  manual retry. Left out of slice `adf-opt-postqueue` because a migration has no owner inside that wave.

- **Date parser: contradictory named+numeric zone resolves wrong (`BST-1`)** — recorded 2026-11-01, surfaced
  while building diablo-nntp's INN-style RFC-5322-lax date parser (the datemode offer superseding diablo PR #208).
  go-pugleaf's Date parsing (the `parseDateString` adapter in `internal/database/queries.go`, and the NNTP side in
  `internal/nntp/nntp-cmd-newgroups.go parseNNTPDateTime`) interprets a Date whose zone carries BOTH a named zone and a
  trailing numeric offset — e.g. `Fri, 5 May 95 13:23 BST-1` — as BST=+1 (yielding 12:23 UTC), ignoring the `-1`.
  INN (and diablo's new parser, by deliberate decision 2026-11-01) use **last-zone-wins**: the trailing numeric offset
  takes precedence, so `BST-1` means offset −1 and the time is 14:23 UTC. go-pugleaf's +1 result is a bug, not a
  deliberate choice. Low practical impact (contradictory zones are near-never seen in real traffic, and go-pugleaf
  only uses the parsed Date for view-sort/expiry, not acceptance), but worth fixing for correctness / parity with the
  INN reference. Fix: when a named zone is followed by an explicit numeric offset, use the numeric offset.

- **Web theme "386" in the newsdeef.eu terminal style** — recorded 2026-11-14, user request ("can we get the
  newsdeef.eu 386 terminal style into go-pugleaf?"). newsdeef.eu (INN status site of srv/srl) uses a DOS/Bootstrap-386
  look: blue background `#000084`, gray panels `#bbbbbb` with hard black drop shadows (`box-shadow: 10px 10px 0 #000`,
  buttons that shift 3px when pressed), the CGA palette (yellow `#fefe54`, green `#33ff00`, cyan, light red/magenta),
  the Fixedsys Excelsior web font (`Fixedsys500c.woff/.ttf`, monospace fallbacks), blinking `■`/cursor
  (`steps(1)` animation), `█░` text bars and a `R Refresh` style key bar. go-pugleaf already loads
  `/static/theme-<name>.css` from the `preferred-theme` picker in `web/templates/base.html` (options bootstrap,
  rocksolid; `base_chat.html` has the same loader). Proposed: new `internal/web/static/theme-386.css` plus a
  `<option value="386">` in the picker; serve the font from `/static/fonts/` (no external fetch); keep it CSS-only
  over the existing Bootstrap markup; honor `prefers-reduced-motion` for the blink. Write our own CSS from the
  palette/idea (the original Bootstrap-386 is MIT); ask the newsdeef.eu operator before copying their stylesheet,
  and check the Fixedsys Excelsior font license before bundling it. Check it on the article, thread and group pages
  and the admin pages (tables, forms, modals), and at phone width.

- **Date-start search assumes mostly rising Dates (`FindStartArticleByDate`)** — recorded 2026-11-17 during plan
  `fetcher-date-search-holes` (round-0 reviews, Luna and Sonnet). The search for where a `-download-start-date` (or a
  first ExpiryDays) run starts bisects the article numbers by Date. It now decides by the median Date of each window,
  so misdated articles steer it only when they are the majority of a window. A large block of articles numbered late
  but dated old (an archive backfill or a peer catch-up appended to a group, e.g. 1000 articles dated 2005 between
  2026 ones) can still make it start above some articles dated on/after the target, and they are not fetched from
  that provider (progress is set to start-1). No bisection can find the lowest such article in non-monotone data;
  options: scan the whole range by XOVER (costly on big groups) and start at the lowest article dated on/after the
  target, or a per-provider "date mode" that fetches by range and filters by Date. Also: groups sparser than about
  2 readable articles per probe window (100 numbers with the default -max-batch) fall back to starting at the first
  article (over-fetch, no skip). A minority of misdated or undated articles in a probe window
  never moves the search up and is not guaranteed to be fetched; one among the first articles of a window moves it
  down (over-fetch; council r2, Low). A provider
  that silently serves fewer XOVER numbers than one narrow probe window (64, or -max-batch if lower) can still make
  a hole look verified; set -max-batch at or below such a provider's range limit.

- **Non-streamed XHDR has no row cap (`BackendConn.XHdr`)** — recorded 2026-11-17 during the XOVER row cap
  (round-0 review, Haiku). XOver and XHdrStreamed now refuse more rows than numbers asked for; the non-streamed
  XHdr (used by internal/processor/analyze.go and proc_DLXHDR.go via Pool.XHdr) still reads up to the 1M-line /
  512 MiB list budget, so a broken server answering a small range with endless rows holds that much per call.
  Fix: the same cap (end-start+1) through readMultilineResponseMax. Also decided with the XOVER cap: a provider that
  sends even one row more than asked for (out-of-range or duplicate) is refused like an attack, as XHDR already does.

- **Pool: a closed connection does not wake callers waiting for a slot (`Pool.GetContext`, `closeConn`)** —
  recorded 2026-11-17 during the XOVER row cap (council r1, Sol; confirmed by reading). A caller in `GetContext`
  that waits for capacity blocks on `pool.connections`; `closeConn` (and `failSlot`) only decrement `activeConns`,
  so the waiter is not told that a slot is free and waits until its timeout (default 30 s) although it could dial.
  Visible with a small MaxConns when connections get force-closed (a broken upstream, the new XOVER/XHDR caps).
  Fix idea: a slot-freed signal (a buffered channel or sync.Cond) that GetContext also selects on and then rechecks
  `activeConns < maxConns`. Pre-existing, not part of the cap change.

- mbox-importer -drop-empty-groups: the summary field `files-removed` counts only file-only cleanups; the files of normally deleted groups are removed too but not counted there (misleading label; 2026-11-22, arc1-ca run showed deleted=410 files-removed=0).

- history MsgIdItemCache sweep vs claim (Codex review 2026-11-23, confirmed by reading): the sweep reads state/expiry without the shard lock (history_MsgIdItemCache.go:180-182) and deletes on pointer match only (:213-215); a peer can claim the same item in between, a second peer then gets a fresh item and claims it before the first commits. Duplicate intake is absorbed by INSERT OR IGNORE / message_id UNIQUE; worst case a second "accepted" reply. Fix idea: recheck state and expiry under item.Mux while holding the shard lock.
- mbox-importer commit barrier (Codex review 2026-11-23, partly): endInput waits on the group's captured count (db_batch_commit.go:137-174), so with -parallel >= 2 and the same group in two inputs at once, another input's capture can settle first and release the wait early; harm only if the remaining article is then dropped or the process dies before its commit. Fix idea: a per-input pending counter set in ProcessArticle and decremented in settle.
- feed sender 435/438 counted as delivered (Codex review 2026-11-23, partly; deliberate since 4a9ecbd): if a peer rejected and remembered our article and the reply was lost, the retry gets 435/438 and the web post is marked posted_to_remote, so postmgr never posts it to a provider (sender.go:902). Fix idea: only 235/239 mark delivered; leave 435/438 rows to postmgr.
- postmgr missing article (Codex review 2026-11-23, partly): getArticle failure retries without counting an attempt (postmgr.go:201,236); with >= -max-batch such rows at the head of `ORDER BY created ASC LIMIT ?` (db_post_queue.go:81), e.g. after a long provider outage and expire-news, newer posts starve. Fix idea: count an attempt on sql.ErrNoRows (park after PostQueueMaxAttempts).
- mbox-importer has no Windows build (user, 2026-11-28: "so it works on windows too", not patched today). disc.go
  uses Unix-only process calls: `SysProcAttr{Setpgid: true}` (disc.go:287) and `syscall.Kill(-pid, SIGKILL)`
  (disc.go:474) for the mount/7z helpers; track.go:437 probes a PID with `Signal(0)` (compiles on Windows but does
  not work there). Fix: move them into `_unix.go` / `_windows.go` files (on Windows: no process group, kill the
  child with `Process.Kill`, a PID probe via OpenProcess or treat as unknown; disc mounts via fuseiso/squashfuse do
  not exist there, so `-disc-reader auto` falls back to 7z), then drop the `GOOS != windows` guard for mbox-importer
  in .github/workflows/release.yml (added for v0.6.26).
- Article numbers inside a group do not follow the intake order (recorded 2026-11-29, -workers review; possible
  Xref candidate). internal/processor/threading.go hands every stored article to its own capture goroutine
  (`go func(...)` that calls BatchCaptureOverviewForLater per target group), so BatchDivider receives a group's
  articles in goroutine scheduling order and the batch writer numbers them in that order. Seen with the mbox-importer
  even with -workers 1 (e.g. number 28 holding the article read after number 29's). It was the same in Nov 2025
  (`go proc.DB.Batch.BatchCaptureOverviewForLater(...)` per group). Effects: the flat group list (newest article
  number first) and the overview are not in arrival/file order; a crossposted article can get numbers in its groups
  that do not correspond to the same position. Candidate for the Xref work (when pugleaf assigns numbers that peers
  or an Xref-based mirror must reproduce, numbering has to be deterministic per group): e.g. one ordered capture
  queue per producer, or numbering at hand-over instead of in the batch writer. Workaround for archives:
  recover-db -reorder-by-datesent.
- Flaky test internal/feed TestSenderClearsLastError (recorded 2026-11-29, pagesize branch checks): `sender_test.go:437:
  timed out after 1m0s waiting for both articles to be sent`; fails about 2 in 40 runs also at testing-001 5b7b8c9
  under -race in the full list (passes alone and with -count=10/15). Uses only fakes (clock, queue, transport); likely
  a scheduling race in the test or the sender's retry timing. Not caused by the pagesize change.
- History v3 review notes (Opus r2 on testing-hv3 acdbf751, 2026-12-10; notes, not findings; report in
  /claude/projects/go-pugleaf/reviews/history-v3-2026-12-10/r2-opus.md):
  1. cmd/history-rebuild v3ReadVersion/v3ReadManifest (v3maint.go) and scanState (migrate_v3.go) wrap the V3Parse*
     errors without the v3SafeErr filter of internal/history/v3_open.go; a corrupted VERSION/MANIFEST with the salt
     under a misspelled key can print the hex salt in the error. Fix: wrap with v3SafeErr.
  2. cmd/history-rebuild/migrate_v3.go v3WriteFileAtomic writes, then chmods (internal/history's copy chmods first);
     a leftover VERSION.tmp/MANIFEST.tmp can briefly hold the salt with a wider mode. Fix: chmod 0600 before write.
  3. V3DecodeLocs (internal/history/v3_format.go:94) checks duplicate groups in O(n^2) per row, V3ApplyAdd copies the
     list per op. Bounded by the local group count; real crossposts (1-20 groups) are cheaper this way than with a map.
     Linear option if ever needed: keep the loop below 32 entries, a lazy map[int64]struct{} above.
  4. A v2 rebuild.progress left by an interrupted v2 rebuild survives -v3-migrate; the first v3 top-up skips groups up
     to that name. Harmless (the migration merged every group DB row); could delete it at publish.
