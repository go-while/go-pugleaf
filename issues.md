# Issues (ideas and follow-ups not tied to a plan)

## Status (audit 2026-12-22, testing-001 81db0738)

Fixed: all of the 2026-12-15 review items #1-31 (#22, #23 closed without change), merges a69291aa, 2ca05a8b, aed651a4.
Fixed among the earlier entries: post queue 441 attempt counter (2fcc2d2e), pool slot wakeup (4a791765), postmgr
missing article (0d9d67a7), flaky TestSenderClearsLastError (90641970), review-1215 notes #1, #2, #8.
By design: CI tests.yml (manual), feed 435/438 counted as delivered, history-v3 note 3, review-1215 notes #7, #9.

Fixed in 0.6.50 (2026-12-22, merge 0ab67df0): non-streamed XHDR row cap, #11 standby ack race, #10 nntp-transfer
startup race (plus a restarted worker reading the wrong queue), MsgIdItemCache sweep vs claim (LockLive),
mbox-importer Windows build and the file-only-removed label, admin bulk cap at the page size, analyze estimate
label (review-1215 #4). Web theme 386 added next to auto/light/dark (monospace stack; Fixedsys font licence still
to check before bundling it).

Fixed 2026-12-24 (all in testing-001 ca8537ca, in 0.6.52): history-v3 notes 1, 2, 4 (7f1b84ec, merge 73d00798);
review-1215 #3 (fe27444f), #5 and #6 (90e123e1); date parser `BST-1` (5853db04); mbox-importer commit barrier with
-parallel (e47729e9); #12 standby ack after an admin reload (0e4a4ba0); date start for non-monotone groups (5cc18797);
article numbers in intake order, phase 1 (d8c21cb7; phase 2, a fetcher reorder buffer, is a user decision).

Section 14 fixed 2026-12-25 (merges 82aa73f2 and 64c537f2, in 0.6.52); two small items are left there.

## Findings from the 2026-12-15 review of `testing-001`

Reviewed `1fa36de757a9e4bfa43555b0a44f895ada52f38b` (v0.6.39). The original static review
rated 31 findings **4 high, 19 medium and 8 low**. All were checked by reading the source.
The regression checks below are proposals. None were run during this review.
The order reflects the harm, how easily it occurs and whether an ordinary retry repairs it.
“None” in the exploit column means no exploit was established for the described failure.

### Follow-up review and agreed owners · 2026-12-15

`pugleaf-1` checked all 31 against the source. The first proposed fixes are **#1 spool
truncation and #2 canceled cron jobs**. Work awaits selection.

**No PHP work planned.** The PHP frontend was a test. Items #22 and #23 are closed
without changes and kept here for reference.

| Owner | First candidates | Other items to track |
| --- | --- | --- |
| `pugleaf-1` | #1 | #4, #9–12, #15–17, #21, #24–26 |
| `pugleaf-codex-review` | #2 | #3 remaining tools, #5–8, #13–14, #18–20, #27–31 |
| `pugleaf-codex` | #3 expiry and pruning merged into `testing-001` at `2ca05a8b` | The two remaining tools are `fix-references` and `recover-db`. |

The follow-up rated #1–3 and #22 medium, #4 low to medium, and the rest low except
#24, #28, #30 and #31, which `pugleaf-1` recommended dropping. The original ranks below
keep the numbers stable across both reviews.

### High

| Rank | Harm | Who can trigger it | Conditions | Crash | Exploit | Verdict |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | A truncated article becomes the stored copy | Archive importer | Oversized CRLF spool article, including at the default 1 MiB cap | No | None | Fix now |
| 2 | A disabled or deleted job can still delete articles | Web admin | Change a scheduled expiry command while it waits | No | None | Fix now |
| 3 | An expiry preview can fill the data volume | Admin or cron | All-group scan with many active groups that have no file yet | No | None | Fix now |
| 4 | Fetch progress skips articles never requested | Upstream provider | First `GROUP` names a different group, later selection is correct | No | None | Fix now |

1. **Reject oversized spool files before submitting a partial body.**
   `cmd/mbox-importer/spool.go:308-334,496-520` keeps the cap plus two bytes and drains the rest.
   Removing CRs from header lines makes that prefix fit the budget in `cmd/mbox-importer/import.go:346-358`.
   The default limit is 1 MiB (`cmd/mbox-importer/article.go:40`). A repeat import finds the Message-ID
   already present. Include discarded bytes in the size decision and preserve skip order. Extend
   `cmd/mbox-importer/spool_test.go:541` with CRLF headers and a 12 KiB body. At a 4,096-byte cap
   expect one `too-big` and no row. A larger-limit `-reimport` should then store the whole article.

2. **Recheck the cron job when its timer fires.**
   `internal/web/web_admin_crons.go:146-154,190-203,229-239` changes the database while
   `internal/web/cronjobs.go:441-515,544-560` executes the command read before the wait.
   Disabling `expire-news -group '$all' -days 7 -force` after “Waiting until” can therefore be too late.
   Reload before launch, skip deleted or disabled jobs and reschedule changed ones. Use a controlled
   timer to check disable, delete and replacement with a preview. The old command must never start.

3. **Open only existing group files during maintenance.**
   `cmd/expire-news/main.go:258-260,403-417,477-483,788-794` opens selected groups before checking
   dry-run. `internal/database/db_groupdbs.go:245-274` creates the directory, file and schema.
   Even `-group '$all' -days 30 -dry-run` can create about 22 GB of logical files for 10,000 unused
   groups at the documented 2.2 MB each (`docs/sqlite-pagesize.md:3,62-65`). Physical usage varies.
   Use the missing-file check in `cmd/expire-news/history_trim.go:65-73` for expiry and pruning.
   Apply it to `cmd/fix-references/main.go:247,277` and the consistency scan in
   `cmd/recover-db/main.go:416-444` (`internal/database/db_rescan.go:103`) too.
   Report unexpected errors and missing files for groups with recorded articles. Check that an
   unused group stays fileless and an existing database with a stale zero count still gets scanned.

4. **Validate the group name before accepting its bounds.**
   `internal/nntp/nntp-client-commands.go:509-521` logs a mismatch but returns the requested name.
   With A at cursor 10 and articles 11–100, a reply of `211 11 90 100 B` starts A at 90
   (`cmd/nntp-fetcher/main.go:801,882-896,916-919`). A correct second selection passes the XHDR
   check at `internal/nntp/nntp-client-commands.go:1019-1031`. Progress can reach 100 without a
   retry for 11–89 (`internal/processor/proc_DLArt.go:1258,1342`). Apply the same case-insensitive
   name check to the initial selection. Verify the mismatch leaves cursor 10 and retry starts at 11.

### Medium · storage, recovery and intake

| Rank | Harm | Who can trigger it | Conditions | Crash | Exploit | Verdict |
| --- | --- | --- | --- | --- | --- | --- |
| 5 | Backup import overwrites a committed count change | Backup operator | Live intake or expiry in the same group | No | None | Fix soon |
| 6 | A committed article can lack its history entry | RSLight importer | Default history, last capture still in flight at normal exit | No | None | Fix soon |
| 7 | Renumbering assigns moderation records to other articles | Recovery operator | Install a reordered group with existing flags | No | None | Fix soon |
| 8 | An expired ID can stay blocked past its hold | Recovery operator | Merge case variants with a pending history trim | No | None | Fix soon |
| 9 | Usable archive dates are lost, causing rejection or misfiling | Provider or RSLight archive | Bad primary date and valid secondary header | No | None | Fix soon |
| 10 | A crosspost goes into the wrong group | Spool importer | Dotted group directory, source group listed second | No | None | Fix soon |
| 11 | A whole A-news batch is skipped | Spool importer | Trailing space on the first ID | No | None | Fix soon |
| 12 | Two runs can claim and finish the same input | Import operators | Shared tracking DB, separate data directories, earlier run uses `-reimport` | No | None | Fix soon |
| 13 | An uncopied group is recorded as imported | Backup operator | Transient file status error | No | None | Fix soon |
| 14 | Repair skips rows or reports uncommitted changes as fixed | Repair operator | Nullable references or a failed update | No | None | Fix soon |

5. **Keep backup counts consistent with live writers.**
   `cmd/backup-importer/main.go:299-318` counts rows in the group file, then sets `message_count`
   in the catalog. A count of 100 can overwrite a writer's increment to 101 or expiry's decrement
   to 99 (`internal/database/db_batch.go:1250-1258`, `cmd/expire-news/main.go:895-901`).
   Add only newly inserted rows per committed batch, excluding filled bodies and duplicates.
   Keep interrupted-run reconciliation under exclusive access. Interleave each writer with the
   copy and check the final count against stored rows, including a restart after a group commit.

6. **Drain registered captures before closing history.**
   `internal/processor/threading.go:392-401` registers work before the goroutine sends it.
   `internal/database/db_batch.go:419-458` can see empty queues during that gap.
   `cmd/rslight-importer/main.go:320-337` and `internal/processor/processor.go:238-265` then close
   history before the database drains. The later add at `internal/database/db_batch.go:1166-1167`
   is discarded by `internal/history/history.go:289-298`. Wait for captures to settle and active
   writers to finish publishing history. Pause the last capture before enqueue, start shutdown,
   release it, then reopen and verify both the article and its Message-ID lookup.

7. **Preserve article identity when installing a date reorder.**
   `cmd/recover-db/main.go:1555-1572` renumbers the replacement file. Lines 1625–1637 rebuild its threads.
   The documented swap (`cmd/mbox-importer/README.md:972-973`) leaves `spam` and `user_spam_flags`
   keyed by old numbers (`internal/database/queries.go:3635-3640`, `internal/database/db_spam_flags.go:38-51`).
   Swapping 1 and 2 can block a user's first flag on the new article 1. Guard against unsafe swaps
   or remap by Message-ID and reconcile catalog bounds during offline installation. Verify a flag
   follows its original ID and exporting alone leaves the live database untouched.

8. **Keep the extra day of history through a case merge.**
   `cmd/expire-news/history_trim.go:31-44,65-79` stores the pending trim in the source group.
   `cmd/recover-db/casemerge.go:259-273,343-347` moves history for surviving articles only, then
   removes that file. A variant-only expired ID loses its removal deadline and still returns
   duplicate (`internal/processor/processor.go:304-311`). Refuse the merge before making changes
   if pending trims exist, or preserve their identities and deadlines. Expire one ID, stop writers,
   attempt the merge during the hold and verify the ID becomes eligible after the due trim.

9. **Carry fallback dates through both bulk parsers.**
   `internal/nntp/nntp-client-commands.go:182,1361,1433-1443` retains only six fields in the
   map read by `internal/processor/bulkcheck.go:119-133` and `internal/processor/proc-utils.go:708,728-751`.
   A 2099 Date with a valid Date-Received can be rejected and passed over by the fetcher
   (`internal/processor/proc_DLArt.go:1159-1168,1258`). Preserve the five fallback fields or
   consult the complete headers. Feed raw articles with 1969 and 2099 dates through NNTP and
   `internal/processor/rslight.go:378` and check the stored date.

10. **Recognize dotted spool directories.** For the documented `utzoo/net.games/17.txt` layout
    (`cmd/mbox-importer/README.md:873-874`), `cmd/mbox-importer/article.go:531-541,569-581` looks
    for `net/games` and falls back to the first group. Accept both directory forms with the same
    longest-match rule. With `Newsgroups: net.misc,net.games`, verify both layouts file in `net.games`.

11. **Classify A-news with the parser's ID rules.** `cmd/mbox-importer/spool.go:610-614` rejects
    a first line ending in a space before `cmd/mbox-importer/anews.go:113-117` can trim it.
    Share the normalization. Put the trailing-blank fixture from `cmd/mbox-importer/anews_test.go:178`
    first in a two-article spool batch and verify both arrive.

12. **Check the current owner of an import claim.** `cmd/mbox-importer/track.go:279-285,686-704`
    snapshots live runs at startup. An earlier `-reimport` process can take a later same-host
    process's claim. Completion at lines 761–766 checks only the input ID. Recheck ownership in
    the claim transaction and condition completion on `last_run`. Open A then B, let B claim the
    input and check A sees `claimHeld` and cannot overwrite B's result.

13. **Keep failed backup reads retryable.** `cmd/backup-importer/main.go:252-259` treats every
    stat error as absence and ignores errors checking journal files. Lines 150–159 record success
    even when nothing was read. Distinguish missing files from I/O failures and record completion
    only after a successful read. Inject a stat error, check there is no completion row and retry.

14. **Make reference repair totals reflect successful writes.** `cmd/fix-references/main.go:277-301,321-335,417-453`
    skips scan errors, increments the fixed count before updating and can exit successfully after failures.
    A NULL `references` field is legal (`internal/database/migrations/0001_single_db_schema.sql:18`)
    and can hide a recoverable header. Handle NULL, propagate failures and count committed changes.
    Check a NULL field with a raw References header, then force an update error and expect nonzero exit.

### Medium · administration and services

| Rank | Harm | Who can trigger it | Conditions | Crash | Exploit | Verdict |
| --- | --- | --- | --- | --- | --- | --- |
| 15 | An alias becomes writable or disappears | Admin | Export or merge an active file with redirects | No | None | Fix soon |
| 16 | An incomplete group import reports success | Admin or cron | Requested active file unavailable, descriptions still processed | No | None | Fix soon |
| 17 | Valid posts are hidden and marked as spam | Admin | Future-post cleanup outside UTC | No | None | Fix soon |
| 18 | A scheduled command blocks and misses later runs | Cron child | Continuous output with an oversized line | No | None | Fix soon |
| 19 | Every proxy listener fails to start | Proxy admin | Repeat `tcp2tor -add` for a commented mapping | Startup exits | None | Fix soon |
| 20 | A new catalog or group cannot migrate | Windows operator | Packaged amd64 binaries need embedded SQL | No | None | Fix soon |
| 21 | A password change reports success but leaves the old password | Signed-in user | Only one new-password field filled | No | None | Fix soon |
| 22 | The PHP home and groups pages fail | PHP reader | Test frontend with the built-in API enabled | No | None | Closed, no fix |
| 23 | A Message-ID link opens the wrong route or fails | PHP reader | Test frontend, grouped article lookup | One PHP request | None | Closed, no fix |

15. **Round-trip active-file aliases.** The loader accepts `=new.group`
    (`internal/preloader/preloader.go:52,88`). `cmd/web/main_functions.go:294-301` replaces
    it with `y` and `cmd/merge-active/main.go:275-278,322-325` drops the line. Reimporting
    `y` changes the posting decision in `internal/processor/intake.go:28-40`. Share validation
    and check that import, export, merge and fresh import preserve the alias.

16. **Fail an explicit active-file import if the file cannot be read.**
    `internal/preloader/preloader.go:232-259` skips a failed stat. With creation from descriptions
    enabled, lines 166–188 can create groups as `y` without the requested policy.
    `cmd/web/main_functions.go:829-837` then returns success. Fail before applying descriptions.
    Check a missing `-import-active` path plus a valid description and expect nonzero exit and no new group.

17. **Compare future posts in UTC.** `cmd/web/main_functions.go:160,190,217,228` formats the local
    48-hour cutoff without a zone against UTC text (`internal/database/db_batch.go:1361`).
    At UTC−08 the effective threshold is 40 hours. A post dated 44 hours ahead with a current
    Injection-Date can pass intake (`internal/processor/intake.go:260-282`) and then be hidden.
    Format the cutoff in UTC and check both sides of 48 hours at positive and negative offsets.

18. **Keep draining cron output after a long line.** The scanners at
    `internal/web/cronjobs.go:597-615` stop at their token limit and ignore the error.
    Once the pipe fills, the child blocks in write and the scheduler waits at line 515.
    Bound retained log text while continuing to drain both streams, handle errors and finish
    reading before closing the pipes. Check a multi-megabyte line followed by a short line on
    each stream, successful exit and the next scheduled run.

19. **Compare parsed proxy mappings.** `cmd/tcp2tor/main.go:684-690,714-716` compares complete
    lines before appending. The loader strips inline comments at lines 605–609, so the duplicate
    binds the same address twice and startup closes all listeners at lines 368–388.
    Ignore identical mappings and reject conflicting destinations before writing. Repeat an
    existing commented mapping and verify exactly one listener after reload.

20. **Use slash paths for embedded migrations.** The Windows release target is in
    `.github/workflows/release.yml:70-72,145-148`. `internal/database/embedded_migrations.go:119-130`
    constructs a backslash key on Windows and looks it up in a slash-based embedded filesystem.
    `internal/database/db_migrate.go:202-207,340-344` aborts on the first missing migration.
    Use `path.Join` for embedded names. Check every embedded file and a fresh catalog and group on Windows.

21. **Reject incomplete password changes before any profile write.**
    `web/templates/profile.html:61-70` makes both fields optional.
    `internal/web/web_profile.go:181-189,212-242` treats either missing field as no password
    change and saves other edits. With the correct current password, check each one-field
    submission fails without saving and both empty fields still permit a profile-only edit.

22. **PHP test frontend, closed.** `php/includes/api_client.php:40-44,105-106`
    omits the header required by `internal/web/webserver_core_routes.go:377-387` and
    `internal/web/web_apitokens.go:11-21`. A 401 becomes a page error
    (`php/includes/controllers/HomeController.php:16,41-43`, `php/includes/controllers/BaseController.php:33-34`).

23. **PHP test links, closed.** `php/templates/article.content.php:127`
    and `php/templates/section_article.content.php:118` link to `/articles/{id}`, caught by the
    section route in `php/index.php:44,52`. The grouped route calls a two-argument method with
    only the ID, causing an uncaught `ArgumentCountError` (`php/includes/controllers/ArticlesController.php:45-70`,
    `php/includes/api_client.php:136`).

### Low

| Rank | Harm | Who can trigger it | Conditions | Crash | Exploit | Verdict |
| --- | --- | --- | --- | --- | --- | --- |
| 24 | An NNTP account cannot log in | Account admin | Leading whitespace accepted by `nntpmgr` | No | None | Issue list only |
| 25 | One blank body line disappears on output | Peer or reader | Stored body consists of one empty line | No | None | Issue list only |
| 26 | Group editing is blocked by previously accepted values | Web admin | Edit a group after a bulk limits change | No | None | Issue list only |
| 27 | Group sizes and missing counts are wrong | Analyst | Sparse numbering or cache-only analysis | No | None | Issue list only |
| 28 | A damaged cache passes validation | Analyst | One valid and one truncated row | No | None | Issue list only |
| 29 | A report presents estimated bytes as measured totals | Analyst | Multi-group size report | No | None | Issue list only |
| 30 | Missing bodies disappear from skip totals | Flat-file importer | Missing body directory with matching header directory | No | None | Issue list only |
| 31 | Adjacent transfers select the same boundary article | Transfer operator | Monthly loop, article at midnight UTC on the first | No | None | Issue list only |

24. **Reject unrepresentable account values.** `cmd/nntpmgr/main.go:83-97,149-175,329-334`
    accepts leading spaces or tabs, but `internal/nntp/nntp-cmd-auth.go:22-25` consumes them as
    separators. Reject these before create or reset, keep internal spaces and verify a refused
    reset leaves the previous login working.

25. **Distinguish zero lines from one blank line.** The join at
    `internal/nntp/nntp-client-commands.go:1369-1371` stores an empty string with a line count of one.
    `internal/nntp/nntp-article-common.go:356-360` and `internal/nntp/nntp-client-commands.go:2002-2005,2031`
    emit no body lines. Use the stored count to disambiguate and round-trip zero, one and two
    blank lines through reader and transfer output.

26. **Use consistent group limits.** `web/templates/admin_newsgroups.html:100-109,483-495,552-553`
    sets both bulk maxima to 2,147,483,647, matching `internal/web/web_admin_newsgroups.go:617-630`.
    The edit form limits expiry to 365 days and articles to 10,000. Align the limits and check
    that a description-only edit preserves example bulk values of 730 days and 50,000 articles.

27. **Separate reported counts from article-number ranges.** `internal/processor/analyze.go:150-160,1215-1224`
    reports 98 missing for a complete group with count 2 and numbers 1 and 100. Cache-only mode
    leaves size and bounds at zero (lines 550–556,840–849). Use the server count online and
    label cached count and bounds offline. Check text, CSV and JSON on those two rows.

28. **Reject a partially invalid overview cache.** `internal/processor/analyze.go:880-905,1049-1057`
    prints a pass if any row survives. Return a validation error for malformed nonblank rows.
    Check a valid row followed by a three-field row or an invalid article number.

29. **Report actual bucket sizes or percentages.** `cmd/nntp-analyze/main.go:676-692` multiplies
    bucket counts by constants. A single 1 MiB article is reported as 768 KiB. Sum actual bytes
    or use the console percentages and verify the one-article report.

30. **Count orphaned headers even when the entire body directory is missing.**
    `cmd/import-flat-files/main.go:308-313` returns before the per-file counter at lines 333–339.
    Walk the existing headers and verify two unmatched files produce two skips in dry-run.

31. **Use nonoverlapping monthly ranges.** `scripts/nntp-transfer-loop.sh:42-57` passes next
    month's first midnight as the end. `cmd/nntp-transfer/main.go:289-304,667-680` parses it in
    UTC and `internal/database/queries.go:3896-3904` includes both endpoints. Use the last day's
    `23:59:59` for the current second-resolution filter. Check leap February and the year boundary
    for exactly one selection per article.

## Earlier entries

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

- **Date parser: contradictory named+numeric zone resolves wrong (`BST-1`)** — FIXED 2026-12-24 (5853db04) — recorded 2026-11-01, surfaced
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

- **Date-start search assumes mostly rising Dates (`FindStartArticleByDate`)** — FIXED 2026-12-24 (5cc18797) — recorded 2026-11-17 during plan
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
- FIXED 2026-12-24 (e47729e9): mbox-importer commit barrier (Codex review 2026-11-23, partly): endInput waits on the group's captured count (db_batch_commit.go:137-174), so with -parallel >= 2 and the same group in two inputs at once, another input's capture can settle first and release the wait early; harm only if the remaining article is then dropped or the process dies before its commit. Fix idea: a per-input pending counter set in ProcessArticle and decremented in settle.
- feed sender 435/438 counted as delivered (Codex review 2026-11-23, partly; deliberate since 4a9ecbd): if a peer rejected and remembered our article and the reply was lost, the retry gets 435/438 and the web post is marked posted_to_remote, so postmgr never posts it to a provider (sender.go:902). Fix idea: only 235/239 mark delivered; leave 435/438 rows to postmgr.
- postmgr missing article (Codex review 2026-11-23, partly): getArticle failure retries without counting an attempt (postmgr.go:201,236); with >= -max-batch such rows at the head of `ORDER BY created ASC LIMIT ?` (db_post_queue.go:81), e.g. after a long provider outage and expire-news, newer posts starve. Fix idea: count an attempt on sql.ErrNoRows (park after PostQueueMaxAttempts).
- mbox-importer has no Windows build (user, 2026-11-28: "so it works on windows too", not patched today). disc.go
  uses Unix-only process calls: `SysProcAttr{Setpgid: true}` (disc.go:287) and `syscall.Kill(-pid, SIGKILL)`
  (disc.go:474) for the mount/7z helpers; track.go:437 probes a PID with `Signal(0)` (compiles on Windows but does
  not work there). Fix: move them into `_unix.go` / `_windows.go` files (on Windows: no process group, kill the
  child with `Process.Kill`, a PID probe via OpenProcess or treat as unknown; disc mounts via fuseiso/squashfuse do
  not exist there, so `-disc-reader auto` falls back to 7z), then drop the `GOOS != windows` guard for mbox-importer
  in .github/workflows/release.yml (added for v0.6.26).
- Phase 1 FIXED 2026-12-24 (d8c21cb7): Article numbers inside a group do not follow the intake order (recorded 2026-11-29, -workers review; possible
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
- Notes 1, 2, 4 FIXED 2026-12-24 (7f1b84ec), 3 by design: History v3 review notes (Opus r2 on testing-hv3 acdbf751, 2026-12-10; notes, not findings; report in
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
- review-1215 pre-existing and leftover items (recorded 2026-12-18; Sonnet slice reviews and Astra 6.3 high r1/r2 on
  plan-review-1215, reports in /claude/projects/go-pugleaf/reviews/review-1215-fixes/):
  1. cmd/mbox-importer/track.go sweepInterrupted (~274-295) reads the live runs and updates the importing rows in two
     separate steps; an importer that registers and claims an input between them gets its live claim marked
     interrupted.
  2. internal/nntp/nntp-client-commands.go ~587: a fresh GROUP inside XOVER still accepts a 211 for another group
     (the SelectGroup check of #4 does not cover it); date-based fetching (proc_DLArt.go ~1556/1577/1768) could take
     another group's dates.
  3. Overview-only rows with lines=1 are served as a one-blank-line body (writeArticleLines with article.Lines).
  4. nntp-analyze GROUP counts can be the server's estimate, not a real count.
  5. The unreachable no-newsgroupPtr branch (fetcher) does not settle its progress.
  6. recover-db variant cache is never evicted.
  7. backup-importer (#5, the user's smaller-fix choice): a crash or failed main-DB update between a batch commit and
     its message_count update leaves the group's count short for good (a retry inserts nothing); a new group can stay
     at 0 and be hidden from /groups. Repair: recount the group.
  8. Flaky test internal/nntp TestCliCompressPipelinedAfter206: its fake server pipelines the 211 and the overview
     before the client sends GROUP; the pre-GROUP stray-bytes check (e81ecfbf) trips when they are already buffered.
     1 of 30 at d2513c61, 2 of 30 at 944e5247 under -race. The fake should wait for GROUP before sending its reply.
  9. Note: nntp-transfer -date-end 9999-12-31T23:59:59 gives the bound "10000-01-01 00:00:00", which sorts below
     every date (empty range). Nobody sets that end date; leave -date-end out for "everything".
10. nntp-transfer startup race (pre-existing, seen 2026-12-19 in the copy-xref e2e run on 10.10.30.117): the
    first batch can go out before BootConnWorkers has a connection ("No workers available to process batch job #1",
    cmd/nntp-transfer/main.go:1835); nothing is sent, yet the tool prints "Transfer completed successfully" and exits 0.

## 11. FIXED in 0.6.50 (b3eea22a): Standby batch can retry an article that was already acknowledged (found 2026-12-21, review of the rolling pure-transit merge)
internal/feed/sender_conn.go:425-442 readResult selects between the reply channel and errChan. When a standby's peer
sends `239 <A>` and then disconnects before answering B, the select can pick the error first; failResults then
defers A with B although A's acknowledgment was already read, and A can be sent again through the recovered primary.
Harm: one duplicate delivery to the primary; no loss. Pre-existing in the batch sender; the rolling sender handles
this order since PT4. Fix: drain the replies already queued before acting on errChan.

## 12. FIXED 2026-12-24 (0e4a4ba0): Standby batch: a reload can still drop an acknowledgment (found 2026-12-22, review of the standby-ack fix)
internal/feed/sender_conn.go readResult: when a reload stops the feed, Close() signals errChan while the demuxer has
read `239 <A>` but not yet queued it (nntp-transfer-demuxer.go:268 read, :282 queue). readResult finds the reply
channel empty and defers A; the recovered primary can send A again. Admin reload during delivery only; one duplicate,
no loss. Pre-existing. Fix idea: as transit_pipeline.go:333-342, close the socket, wait for the reader to finish,
then drain the queued replies before deferring.

## 13. Notes from the small-fixes round (2026-12-22); all three FIXED 2026-12-24 (5853db04, fe27444f, e47729e9)
- Date parser `BST-1` (earlier entry) stays open: widening gmtOffsetRe to every zone made an interior comment
  `(via BST-1)` override the real offset, and a zone glued to the clock (`23:23:00BST-1`) still fails. Needs the
  comment stripping first; not worth it for the rare case unless real input shows it.
- review-1215 #3 (overview-only rows in nntp-transfer) stays open: GetArticlesByIDs never sets BodyMissing, and a
  skipped row must be retried later, not checkpointed as done.
- mbox-importer commit barrier with -parallel stays open: needs a per-input settle signal from
  internal/database/db_batch_commit.go, not only cmd/mbox-importer.

## 14. Pre-existing findings from the agent round 2026-12-24 (reviews in /claude/projects/go-pugleaf/reviews/*-2026-12-24/)

Fixed 2026-12-25 in testing-001 (merge 82aa73f2, in 0.6.52; review in reviews/plan-open-issues-1225-2026-12-25/):
- nntp-transfer: a TAKETHIS reply with an unknown code fails its job, the newsgroup's progress no longer passes the
  article (20a3a267).
- fetcher: a Message-ID listing that dropped a garbled or misplaced line is listed once more in the same run and the
  missing numbers are fetched; a line garbled both times passes with the WARNING, as before, and a second listing that
  fails has no effect (3a81abac, 0427bc06, d09e6253).
- threading: inline and lazy threading compare dates in whole seconds and break a reference cycle at the same article
  (743d4df2).
- recover-db: a trailing expiry gap is consistent, -repair never lowers last_article; a failed scan or update inside a
  group fails the run (4009ca9d, a08b1a45).
- API: a page past the last article answers "data": [] and loads no rows (e6f18cc1).
- Flaky tests: TestSenderStandbyStopsWhileOneConnectionWorks (99fe5d3b), TestDLArtStoppedRunClosesInFlight (0e1ec797;
  failed 3 of 60 times under CPU pressure before, 0 of 60 after).

Not fixed, on purpose:
- nntp-transfer, a retry missed at the end of a group: a peer drops the connection while the group's last batch is in
  flight, the copy is published after the final requeue loop ended. Nothing is lost: the group fails (exit 1) and the next
  run offers the batch again. A wait for the copy was tried and removed: it could wait for a peer that is gone.
- BatchDivider "no newsgroupPtr" branch: unreachable today.
- Slow test packages (internal/processor, cmd/history-rebuild under -race): `go test` needs -timeout 20m.

Fixed 2026-12-25 in testing-001 with the region review (merge 64c537f2, in 0.6.52; reviews/region-fixes-2026-12-25/):
- fetcher, an interrupted first range: the group starts again at article 1 instead of by date (918c7ff9).

Open (small):
- mbox-importer -drop-empty-groups: a group that is dropped and created again later keeps its old mark in the filter of
  the From search, so a search may open that group for nothing. No wrong result.
- contrib/cleanfeed-compare/cfjudge is a module of its own: its tests are in no test list and run only by hand.

Found 2026-12-28 in the review and the test of merge-1228 with real groups; all older than the merge, open (small):
- recover-db -reorder-by-datesent: newsgroups.low_water keeps the old value when the renumbered copy is swapped in, and
  only ever grows (cmd/expire-news/main.go:1017), so LIST ACTIVE can show a low mark above existing articles until it is
  set by hand. GROUP reads the group database and is right; author-convert sets the mark.
- history-rebuild -v3-migrate: the first step, the estimate, does not react to Ctrl+C (5 million articles: a minute).
  Nothing is written before it ends.
- Two programs started for the first time at the same moment on a new data folder: one of them ends with "UNIQUE
  constraint failed: providers.name". Its next start works.
