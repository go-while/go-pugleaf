# Verdict: codex-two-day-review-2026-11-23-patch-results.md

Checked 2026-12-24 against testing-001 at 310a90be (each item in the current code, not the
results file). Slug codex-twoday, two branches from 310a90be: `codex-twoday-misc` (all but
nntp-transfer, and this file) and `codex-twoday-transfer` (nntp-transfer). They re-apply the
commits of the first branch (`worktree-agent-a94954e905e8dfc88`, head b5dd63d1, superseded;
the patches are identical) and add the fixes of the six review r1 findings (section "Review r1
findings"). The Codex staged tree (`/claude/trees/go-pugleaf/codex-queued-review-fixes`, 91
files, +4425/-2247 on 6334167) was read for reference only; nothing was cherry-picked: each
port is the smallest fix written against the current code, with a test that fails on
testing-001 (or on the commit before the fix) and passes on the branch.

Status words: **already** (in testing-001, commit), **ported** (commit on a branch above),
**wrong** (the result as written is not correct), **left** (with the reason). "Note" means it
does not pass the Findings test of approval.md (hardening, invalid configuration, debug option,
environment fault): notes need no fix.

## Correctness

| # | Item (results file) | Status | Commit / reason |
|---|---|---|---|
| 1 | Transfer: each connection settles admitted batches once, incl. replies in flight | ported | transfer branch: d1a9cf55 (pure move into `requeueJob`) + 676c7da7, then the review r1 fixes d200ec99, 45b81be4, 3513fc66, 1c8ce0c2 (section "Review r1 findings"). Still present before: a lost connection with unsent jobs set the group's shared `TakeThisMode.Newsgroup` to nil (next `processBatch` dereferenced it: the run crashed; `processRequeuedJobs` looked the copies up under nil: never resent), and jobs with CHECK/TAKETHIS replies due were never answered (the group waited until shutdown). Smaller than Codex's worker rewrite (~950 lines): the requeue leaves the shared mode alone and answers once through `Response`; `CHTTWorker` keeps the admitted, unanswered jobs (`rs.open`) and answers them with `errConnLost` when its goroutines have returned, then releases the waits for queued TAKETHIS replies. |
| 2 | Transfer: partial writes keep the terminal error until handlers joined | left | testing-001 answers a job with its write error at once and requeues it; replies to articles already written are still counted; the group is not checkpointed either way. No loss or hang; the ordering refinement needs the worker rewrite. |
| 3 | Transfer: a terminal error cancels blocked submissions | already | 891bc303 (`stopRunNoIHave` -> `ForceShutdown`), 4ab8d2ef (`processBatch` queue send selects on `ShutdownChan`). |
| 4 | Transfer: interrupted work leaves the group eligible | already | 2560a89c (checkpoint only after a complete scan and good responses; no row after a shutdown). |
| 5 | Transfer: hard group errors reach the exit status | ported | transfer branch: 4ad48201 (`runTransfer` counts failed groups; main exits 1). |
| 6 | Transfer: normal peer deferrals keep retry semantics | already | 431/436 are counted as retry, never as errors; not touched. |
| 7 | Fetch cursor: a failed local lookup holds the cursor; the range is fetched after recovery | already | bc24ec82 (forward pass: a failed batched dupe check fails the run, no progress, no retry rows; its test refetches after the DB recovers), ffc35907 point J (retry pass: local failures count no attempt). |
| 8 | History: a rebuild marks a contiguous prefix only after the writer commits it | ported | b15a58c7. Still present before: `rebuild.progress` was written right after queueing a group's adds, and a failed group was skipped and passed by the next marker. Now the marker names the last group whose adds left the history queue (`TotalAdds - Pending`, one producer, FIFO writer) and stays before a failed group or a dropped write. No change to internal/history (Codex added `Flush` and `DurableWrites` there). |
| 9 | History: old progress markers are replayed | ported | 925ccc29: markers are written as `committed <group>`; a marker without the tag is ignored once (the run starts with the first group, adds are idempotent). The first verdict ("left": only a crash leaves an unsafe old marker) was wrong (review r1 finding 5): the old loop went on after a failed group and marked the next one, so a clean interrupt also left a marker past the failed group. |
| 10 | History: validation opens existing databases read-only | ported (part) | b4d02067: `-validate-only` needs the catalog (non-empty) and all 16 history files before anything is opened, opens the catalog without create (as `-trim`) and refuses an empty catalog. Left: group DBs still open through `GetGroupDB` (pending migrations, as any tool run); Codex built a separate validate path with read-only openers in internal/history and a second catalog reader. |
| 11 | History: the existing hashdb layout is used | already | 16x256 unchanged; internal/history not touched. |
| 12 | Recovery: thread state and reply counts commit in one group transaction | left | Design: the rebuild clears first and a rerun repairs it (the user's rule). Its failures now reach the exit status and `-repair` no longer calls such a group REPAIRED (03806398). One transaction would hold the write lock over the whole rebuild of a large group. |
| 13 | Recovery propagates failed work | ported | 03806398: `-rebuild-threads` (loop moved unchanged into `rebuildThreadsOf`), `-repair`'s thread rebuild, `-parsedates`/`-rewritedates`, `-reorder-by-datesent` exit 1 after a failed group; `-max-par` < 1 (hang / panic) refused. |
| 14 | Recovery: number gaps are informational and bounded in memory | ported | 55c258b8: every expired group was INCONSISTENT and the check kept and printed one number per gap from 1 up. Now `NumberGaps` (count), the orphan check is one NOT EXISTS query, failed scans are check errors. Net -141 lines. |
| 15 | Recovery: reorder includes undated articles, publishes only a complete export, refuses an existing one | left | An undated article (NULL `date_sent`) still fails the group's reorder and an existing `.new` copy fails on the UNIQUE message-id; both are now reported with exit 1 (03806398), so a partial copy is not taken for finished. Including undated articles changes the reorder's contract: user decision. |
| 16 | Expiry: live pass group lock, shared lock through catalog updates, reconcile after a failed batch, no-op repair, catalog failure in exit status | already (other design) / wrong as first implemented | ea88b7fc (merge codex/expire-news-accounting): each committed batch publishes its own catalog delta, a failed catalog update returns an error (exit 1). The group lock described here was not merged: the council (codex-council-2026-11-23.md) found two High findings in it (acknowledged feed articles lost at shutdown, routing stalled for every group). Left: "a no-op retry repairs stale values"; the README documents a one-time catalog repair for the two-commit window. |
| 17 | Web: failed section moves keep the old assignment | ported | fa3b2439 (`ReplaceNewsgroupSection`: delete and insert in one transaction). |
| 18 | Web: new groups default to status `y` | already | fad600de (handler and `InsertNewsgroup`). |
| 19 | Web: post size limits against the full wire size before reservation | already (part) | ab364a82 (M-06): a group's `max_art_size` is checked before the reservation, against the body. Left (note): the header block (a few hundred bytes) is not counted, and `WebPostMaxArticleSize` is a body limit by its own message; Codex's version depends on the write reservations that were not merged. |
| 20 | Web: fallback uses a committed copy, finds another copy if the source turns inactive | ported (part) | 809bbd99 + 3be7e546: the `post_queue` row names the first newsgroup that took the post and whose copy is confirmed stored (its write committed, its row found; the waits share 10 s); with none confirmed in time the first one that took it (before: always the first named one, so an inactive or failed first group, or one whose write was delayed or dropped while another stored the post, left the post unsent or parked). Left: a source group deactivated after queueing still makes the post manager mark the row posted without sending (`postmgr.go` processEntry): behaviour decision. |
| 21 | API pagination: consistent page metadata | ported | 25fe9606 (a page behind the last article is empty under its own number; a failed cursor query is a 500, not page 1). |
| 22 | Thread activity repair returns failed reads or writes | ported | 4d786a0a. Codex's patch is partly **wrong**: it scanned `date_sent` into `sql.NullTime`, which fails a whole group on a date text the driver cannot parse; the port scans the value and skips such an article as before. |
| 23 | TCP-to-Tor keeps a file whose last line lacks a newline | ported | 870df895 (also checks write/close errors). |
| 24 | Migrations claim the ledger entry before the DDL | ported | 37cc3ce5 (ledger row first with ON CONFLICT DO NOTHING; already there: skip). No retry loop: busy_timeout covers the lock wait. |

## Additional fixes and hardening

| # | Item | Status | Commit / reason |
|---|---|---|---|
| 25 | Established NNTP peers re-checked against changed policy | left (note) | Hardening: a changed peer applies to new sessions; Codex's version is ~150 lines in nntp-peers / cliconns. |
| 26 | Transfer SOCKS4 / SOCKS4a | done 2026-12-29 | ce6849a5, dc0c4572: socks4 is refused by name before any connection, `-socks4` is gone, the provider forms take socks5 only. Before, it spoke SOCKS5 without a login. No SOCKS4 dialer. |
| 27 | Transfer chunks SQLite ID lookups | ported | c69c3d1e (`GetArticlesByIDs` in chunks of `sqliteMaxVariables`, date order restored; before: `-batch-check` > 32766 failed every such batch). |
| 28 | Transfer captures all debug batches | done 2026-12-29 | f979e089, dc0c4572: every batch of a group is captured (only the first was), a dry run writes no progress row, the output stops on a signal. The map lock was restored earlier (add04494). |
| 29 | Transfer validates named TAKETHIS replies | left (note) | Replies are matched by command order (CmdID); counters and cache use the expected id; a mismatching name comes only from a broken peer. |
| 30 | Web logout and renewal match the session token | left (note) | One session per user; the window is inside one logout request; worst case the user's other login is logged out. |
| 31 | Maintenance logs use a snapshot | left (note) | The final log line reads `j.started` and the counters after unlocking (a race with a job started in that instant); harm is one wrong log line. 4-line fix if wanted. |
| 32 | AI model post keys visibly immutable | ported | 51266768 (edit field read-only; `UpdateAIModel` never wrote the key). |
| 33 | One-time credential pages send `Cache-Control: no-store` | left (note) | Hardening. |
| 34 | AI chat history and outbound byte limits | left (note) | Hardening. |
| 35 | `ReverseProxyAddr=off` disables forwarded-header trust | done 2026-12-29 | 01ffbf9f: the single value `off` trusts no peer; empty keeps the default networks, and the admin page no longer calls that "disabled". |

## From the council plan

| # | Item | Status | Reason |
|---|---|---|---|
| 36 | PostQueue.go:139-146 swallows the `post_queue` insert error | left (note) | The insert runs through `RetryableExec`; a failure after its retries is a main-DB fault, already logged twice. Returning it only changes a log line; a real retry path would be new machinery. |

## Remaining behavior decisions (results file)

- Expiry lock coordination, permissions, fetcher skipping locked groups: not applicable (the lock was not merged).
- Group DB and catalog commit separately: documented in cmd/expire-news/README.md (ea88b7fc).
- Blank statuses of existing groups keep their NNTP behaviour; new ones get `y` (fad600de); the admin can set them.

The style notes of the same review (reports/codex-two-day-review-2026-11-23-notes.md: comments,
commented-out alternatives, inert fields) are not part of the patch results and were not ported.

## Seen while checking (pre-existing, not in the results file)

- In TAKETHIS mode `CHTTWorker` never removes jobs from `rs.jobMap`/`rs.jobsQueued` (only the CHECK reader does), so a long streaming connection keeps every message-id pointer it sent until the worker exits.
- `recover-db -repair` (Repair 4) sets `last_article` to the highest stored article, lowering the high mark of a group whose newest articles were deleted; expire-news never lowers it.

## Review r1 findings (six, all fixed)

| # | Finding | Branch, commit | Test (fails on the commit before, passes on it) |
|---|---|---|---|
| 1 | The connection ends while a job's last TAKETHIS reply is due: the job's completion answered it as done, so the newsgroup got a progress row without errors and the next run skipped the article | transfer d200ec99 | TestCHTTWorkerLostTakeThisReplyFailsJob |
| 2 | Jobs an exited worker had admitted but not sent kept their OffsetQueue slots: the producer hung in `Wait` before it could send their copies | transfer 45b81be4 | TestWorkerExitGivesBackUnsentSlots/unsent |
| 3 | The CHECK reader's handoff to a full TAKETHIS queue ignored errChan: after a disconnect the worker never exited (no `failOpenJobs`, slot never freed, newsgroup waiting until shutdown) | transfer 3513fc66 | TestCHTTWorkerHandoffEndsOnLostConnection, TestWorkerExitGivesBackUnsentSlots/queue-full |
| 4 | With the requeue lookup working again, a peer that failed every send kept the final requeue loop of a newsgroup going for ever | transfer 1c8ce0c2 | TestRequeuedBatchIsRequeuedOnce |
| 5 | A marker the old rebuild wrote past a failed group (also before a clean interrupt) made the new code skip that group | misc 925ccc29 | TestRebuildProgressIgnoresLegacyMarker |
| 6 | The post queue named a group whose write had not committed (or was dropped) while another group stored the post: the post manager parked it | misc 3be7e546 | TestPostQueueSourceIsAStoredCopy |

Finding 3: the admission loop of `CHTTWorker` had the same hang in the same scenario (the next job
arrives while the TAKETHIS queue is full and waits for room without errChan); 3513fc66 fixes both.

Review notes, not fixed (no harm by the Findings test, or outside this change): the API's past-end
page still reads page 1 before it answers an empty page (`"data": null`, as for an empty group); a
trailing expiry gap can still make `recover-db` report the catalog high mark as inconsistent (see
"Seen while checking"); `checkGroupDates` still goes on after single scan or update failures inside
a group.

## Review r2 findings

| Branch | Finding | Status, test (fails on the commit before, passes on it) |
|---|---|---|
| misc | The post queue waited for the first group alone; its flush request left the other groups unwritten while that group's write was held, so a held first group was recorded | 4043a91b (`SQ3batch.RequestFlush` of all groups before the wait); TestPostQueueSourceWhileFirstWriteWaits |
| misc | The `committed ` tag could not tell an old marker naming a group "committed z.test" from a new one | d79d7afb (own file `rebuild.committed`, `rebuild.progress` removed unread); TestRebuildProgressIgnoresLegacyMarker |
| misc (note) | `-validate-only` help and README promised no writes | 68e58b58 (docs only) |
| transfer | `failOpenJobs` left the jobs it answered in the slot's TAKETHIS queue: the next worker sent them | f1644aa2; TestCHTTWorkerHandoffEndsOnLostConnection (queue empty) |
| transfer (older) | A TAKETHIS reply queue that stayed full kept the sender blocked after a lost connection: the worker never exited | fef44cb0; TestTakeThisReplyQueueFullEndsOnLostConnection |
| transfer (older) | A TAKETHIS answered 400 let the job end as done: exit 0 | 819a1753; TestCHTTWorkerTakeThis400FailsJob |
| transfer (older) | The final requeue loop of a newsgroup ends before the monitor requeues a batch whose connection ended last | left for issues.md: no loss (the group fails and the next run sends the batch); the fix needs the count of the group's open jobs, not a few lines |

## Sizes (code lines, tests separate)

| Commit | Code +/- | Tests +/- |
|---|---|---|
| **codex-twoday-misc** | | |
| 55c258b8 recover gaps | +26/-167 | +42 |
| 03806398 recover exit status | +77/-41 (move of the rebuild loop) | +68 |
| 4d786a0a fix-thread-activity | +14/-7 | +29 |
| fa3b2439 section move | +40/-59 | +21 |
| 25fe9606 API page | +12/-3 | +21 |
| b4d02067 validate paths | +29/-3 | +38 |
| b15a58c7 rebuild marker | +37/-12 | +88 |
| 870df895 tcp2tor newline | +17/-5 | +17 |
| 37cc3ce5 migration ledger | +21/-8 | +33 |
| c69c3d1e chunked lookup | +22/-1 | +47 |
| 51266768 post key read-only | +1/-1 (template) | - |
| 925ccc29 marker tag (r1 finding 5) | +18/-3 (README +5/-2) | +42 |
| 809bbd99 post queue source | +20/-12 | +58 |
| 3be7e546 post queue stored copy (r1 finding 6) | +38/-5 | +35/-10 |
| 4043a91b post queue flush together (r2) | +24/-2 | +33 |
| d79d7afb marker file (r2) | +14/-17 (README +7/-8) | +10/-5 |
| 68e58b58 validate-only docs (r2 note) | +3/-3 (README +3/-2) | - |
| **codex-twoday-transfer** | | |
| d1a9cf55 move | +45/-38 | - |
| 676c7da7 transfer lost connection | +70/-7 | +119 |
| 4ad48201 transfer exit status | +5 | +24 |
| d200ec99 lost TAKETHIS reply (r1 finding 1) | +9/-3 | +90 |
| 45b81be4 offset slots once (r1 finding 2) | +26/-5 | +89 |
| 3513fc66 waits end on errChan (r1 finding 3) | +15/-2 | +72/-4 |
| 1c8ce0c2 requeue once (r1 finding 4) | +37/-16 | +66/-1 |
| f1644aa2 TAKETHIS queue drained (r2) | +12/-3 | +8 |
| fef44cb0 full reply queue (r2, older) | +9/-1 | +47 |
| 819a1753 TAKETHIS 400 (r2, older) | +2 | +31 |

## Verification (CT 100 on feed-us-oh, user matrix, Go 1.27.5, GOMAXPROCS=16, -p 8)

`gofmt -l` on every touched directory (on nuc, no compiler): clean.

After the split (TMPDIR in the agent's directory):
- misc 3be7e546 (the verdict commit on top changes only this file): `go vet ./...` exit 0,
  `go build ./...` exit 0; `go test -race -count=1` of internal/database/..., internal/web/...,
  cmd/recover-db, cmd/fix-thread-activity, cmd/history-rebuild, cmd/tcp2tor: ok. internal/processor/...
  hit go test's default 10 minute limit in that run (the host was loaded by another benchmark; the
  package needed 496 s in the first round); alone with `-timeout 30m`: ok in 508 s.
- transfer 1c8ce0c2: `go vet ./...` exit 0, `go build ./...` exit 0; `go test -race -count=1` of
  cmd/nntp-transfer/... and internal/nntp/...: ok. `go vet` of cmd/nntp-transfer and internal/nntp
  on d200ec99, 45b81be4 and 3513fc66 (with the head's test file): exit 0.
- Review r1 tests, the head's test file on the code before each fix (PUGLEAF_TEST_DEADLINE=15s):
  - transfer 4ad48201: all fail. TestCHTTWorkerLostTakeThisReplyFailsJob ("Err:<nil>, want
    errConnLost", 5 of 5 runs), TestWorkerExitGivesBackUnsentSlots/unsent ("the producer still
    waits for the slots of the requeued jobs"), /queue-full and TestCHTTWorkerHandoffEndsOnLostConnection
    ("the transfer worker did not exit after its connection ended"), TestRequeuedBatchIsRequeuedOnce
    ("the batch was requeued again after its second send failed (1 copies wait)").
  - d200ec99: the TAKETHIS test passes (5 of 5), the others still fail; 45b81be4: /unsent passes
    too; 3513fc66: /queue-full and the handoff test pass too, TestRequeuedBatchIsRequeuedOnce still
    fails; 1c8ce0c2: all pass in every run (11 per test, 6 of them on the identical
    pre-split tree).
  - misc 51266768: TestRebuildProgressIgnoresLegacyMarker fails ("legacy marker: adds
    [{<b1@hr.test> 2 1}], want both groups again"); the head: passes.
  - misc 809bbd99: TestPostQueueSourceIsAStoredCopy fails ("post queued from "pcw.test.a", want
    "pcw.test.b""); the head: passes.

After review r2: misc 68e58b58 and transfer 819a1753: `go vet ./...` and `go build ./...` exit 0;
`go test -race` of internal/database/..., cmd/history-rebuild, internal/processor/... (`-timeout 30m`,
512 s), cmd/nntp-transfer/... and internal/nntp/...: ok; `go vet` of f1644aa2 and fef44cb0: exit 0.
The new tests with the head's test files: on aa18c98c (its `const postQueueSourceWait` made a var
for the test) TestPostQueueSourceWhileFirstWriteWaits fails ("post queued from "pcw.test.a"") and
TestRebuildProgressIgnoresLegacyMarker fails ("legacy marker: adds [{<b1@hr.test> 2 1}]"); on
1c8ce0c2 the three transfer tests fail ("1 answered jobs are still queued ...", "still blocks on the
full reply queue ...", "Err:<nil>, want an error"); f1644aa2 and fef44cb0 pass one more each, the
400 test fails 5 of 5 on fef44cb0; the heads pass all (3 to 5 runs each).

First round (branch b5dd63d1; its commits are patch-identical to the re-applied ones):
- Head 8802bb0b: `go vet ./...` exit 0, `go build ./...` exit 0.
- Head: `go test -race -count=1` of internal/database/..., internal/web/..., internal/nntp/...,
  internal/processor/..., cmd/nntp-transfer, cmd/recover-db, cmd/fix-thread-activity,
  cmd/history-rebuild, cmd/tcp2tor: all ok.
- The new tests on testing-001 310a90be (new test files copied in, PUGLEAF_TEST_DEADLINE=15s),
  each FAILS there: TestRunTransferFailsOnGroupError ("runTransfer returned nil"),
  TestCHTTWorkerAnswersJobOnLostConnection ("no response for job #1"),
  TestConsistencyNumberGapsAreNotInconsistent, TestRecoverDateCheckFailsOnGroupError,
  TestRecoverReorderFailsOnGroupError, TestFixGroupThreadActivityReturnsWriteFailure,
  TestAdminAssignSectionKeepsOldOnFailure ("assignments ... = []"), TestW1APIOverviewPastLastPage
  (page 5 returned article 1), TestRebuildProgressMarksOnlyCommittedGroups (marker "hr.c" in the
  pending and failed-group cases), TestPostQueueSourceIsAGroupThatTookThePost (queued from the
  inactive group), TestAddAfterLastLineWithoutNewline (joined line), TestGetArticlesByIDsOverParamLimit
  ("too many SQL variables"), TestMigrationAppliedMeanwhileIsSkipped ("table twice already exists").
  TestRequeueJobKeepsGroupMode on the move without the fix (d1a9cf55): "TakeThisMode lost its
  newsgroup: <nil>".
- Not runnable on testing-001 (new functions): TestRecoverRebuildThreadsCountsFailures (the old
  `-rebuild-threads` ends with `recoverExit(db, 0)` whatever failed) and
  TestValidatePathsRequireCatalogAndHistory; for the latter a binary run on an empty history
  directory: testing-001 `history-rebuild -validate-only` exit 0 and created cfg/pugleaf.sq3 plus
  the 16 hashdb files; head exit 1, nothing created.

Logs stay in /srv/pugleaf/agents/codex-twoday/ on CT 100 (sources, binaries and scratch data removed).
