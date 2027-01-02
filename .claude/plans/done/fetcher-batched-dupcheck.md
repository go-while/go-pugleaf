# Plan: fetcher dupe check per XHDR range in one batched lookup, next range's XHDR fetched meanwhile

## Context
The user (2026-12-09): the fetcher's XHDR scan checks every listed message-id with its own query; check a whole
XHDR batch at once ("chunks"), in -max-batch size, so a full XHDR batch is checked while the next one is fetched.

Today (testing-001 e4d4ef54):
- cmd/nntp-fetcher/main.go:~978-1115: per group, ranges of -max-batch (processor.MaxBatchSize, clamped 10-10000,
  default 1000) from nextGroupRange (rangework.go); each range is one proc.DownloadArticles(start, end) call that
  commits its progress before the next range starts. DownloadArticlesFromDate (proc_DLArt.go:1537) ends in
  DownloadArticles too.
- internal/processor/proc_DLArt.go DownloadArticles: XHdrFetchRangeStats streams the listing into xhdrChan;
  the feeder goroutine (feedDownloadRun, :509) calls prepare -> prepareItem (:750) per line, which runs
  groupDB.LookupMsgIdInArticlesDB(messageID) (one SELECT per id, nntp_intake.go:48), then reuseStoredArticle /
  MsgIdCache CaseLock and queues the item (GetQ for downloads, ReturnQ for dupes/errors/reused). Downloads start
  while the listing still streams. A failed lookup makes the item fail with errDownloadLocal (retried, never
  counted as stored: A-db-3).
- internal/database/nntp_intake.go:71 LookupMsgIdsInArticlesDB(msgids) already exists (chunks of
  sqliteMaxVariables = 32766, a failed lookup returns (nil, err), never a partial set); used by mbox-importer.
- XHDR continuation limits (XHdrContinuationLimit) can end a range early; the next range then starts after
  limited.Last (main.go). Listing stats (XHdrRangeStats: dropped lines, holes) drive the checkpoint.

## Design
### Wave 1: batched dupe check per range (slice `fetch-dupcheck-batch`)
- The feeder collects the XHDR lines of the range (at most -max-batch, so <= 10000 ids: one query) and runs ONE
  LookupMsgIdsInArticlesDB for all of them when the listing is complete, then prepares and queues the items in
  listing order with the known result (stored -> errIsDuplicateError, as today). Everything after the lookup
  (reuseStoredArticle, MsgIdCache, ReturnQ/GetQ, counters, runDone/shutdown checks, the discard of a stopped
  run, late-msgid reset) behaves exactly as today.
- A failed batch lookup fails the whole range like a failed XHDR (the user: retries in fetch_retries are served
  first, so up to -max-batch local-failure retries would stall the group's forward fetch): DownloadArticles returns
  an error; no item of the range is queued; no progress and no fetch_retries rows are written; MsgIdCache untouched
  (CaseLock only after the lookup); the XHDR reader is drained as on a stopped run; one [FETCHER] line. The group
  loop ends the group for this run; the next run lists the range again. No partial set is used.
- Streaming is kept bounded: if the listing is very large (should not happen above -max-batch, but a provider
  may send more lines than asked; XHdrRangeStats drops out-of-range lines), chunk at -max-batch.
- prepareItem keeps its single-id fallback only if some caller still needs it; otherwise the per-id lookup
  goes away from this path. Same for DownloadArticlesFromDate (it ends in DownloadArticles).
- Tests (internal/processor): a range with stored, unstored and duplicate-listed ids queues exactly the
  unstored ones, in order, and counts the stored ones as dups; a failed batch lookup returns an error, queues nothing,
  records no failures and writes no progress; the group DB sees one lookup query per range, not one
  per id (count through a test hook or a wrapped lookup func, no timing); shutdown/runDone while waiting for the
  listing or between lookup and queueing queues nothing and unblocks the XHDR reader.
### Wave 2: next range's XHDR while the current one is checked and downloaded (slice `fetch-xhdr-prefetch`)
- When range N's listing is complete (its end is final, continuation limit included), the group loop may start
  the XHDR listing of range N+1 (bounds from nextGroupRange with the same rules) while N is dupe-checked and
  downloaded. At most one listing ahead per group. The prefetched listing is held in memory (<= -max-batch
  lines) and handed to range N+1's DownloadArticles instead of a new XHDR.
- The prefetch never writes progress; it is discarded (and its connection returned) when range N fails, the run
  stops (health stop, timeouts, provider down/login expired), the budget (-fetch-articles-per-group) ends, or
  on shutdown. A failed prefetch is not an error of range N: range N+1 then lists again as today.
- Connections: the XHDR uses a pool connection like today; the pool's MaxConns (and provider caps such as
  eternal-september's 3, which stay as they are) are never exceeded; check what the pool does when all
  connections are busy with downloads (wait, not fail) and that the prefetch cannot starve or deadlock the
  download workers of range N (e.g. a prefetch waiting for a connection held by N's workers while N waits for
  something the prefetch holds).
- Goroutine lifecycle: every prefetch goroutine ends with its group run; no unbounded goroutines or channels.
- Tests: the second range's listing is requested before the first range's downloads are finished (ordering via
  channels/fake server, no timing); a prefetched listing is used, not listed twice; a failure or stop in range N
  drops the prefetch, writes no progress for N+1 and leaves no goroutine; a continuation limit in N moves N+1's
  start as today; budget end: no prefetch beyond the budget.

## Waves
- Wave 1: `fetch-dupcheck-batch`, owned: internal/processor/proc_DLArt.go (feeder/prepare), its tests
  (internal/processor/*_test.go new file), internal/database/nntp_intake.go only if the batch lookup needs a
  small change.
- Wave 2 (after wave 1 is reviewed and merged on the integration branch): `fetch-xhdr-prefetch`, owned:
  cmd/nntp-fetcher/main.go (+ rangework.go), internal/processor/proc_DLArt.go (accept a prefetched listing),
  internal/nntp pool only if needed, tests.
Each wave is its own change with round 0 and the council (internal/processor + cmd/nntp-fetcher lifecycles).

## Checks
gofmt -l; go vet ./...; go build ./...; the full go test -race list of CLAUDE.md, on a test host only (nntp-testkit
fake server for fetcher tests). A new test fails on the base and passes on the head, per wave.

## End-to-end
On a test host: build_fetcher.sh, scratch -data ./data-test-dupcheck, a fake/local NNTP source with one group of
a few thousand articles (nntp-testkit or a scratch nntp-server on a non-default port fed by import), fetch with
-max-batch 500, re-run with a reset cursor over the stored range: all dups, one lookup per range in the log/debug
counter, nothing downloaded; then add new articles and check only those are fetched, progress correct.

## Progress
- Wave 1 implemented 2026-12-09 on fetch-dupcheck-batch (bc24ec82, 0e5b968b): collect/check/queue feeder, lookup
  error fails the range, stall check counts listing growth, all-duplicate range counts every duplicate before the
  run ends (pre-existing race made likely by the batch). e2e: re-fetch of 2000 stored = 4 lookups, 0 downloads.
- Wave 1 merged into plan-fetcher-batched-dupcheck as cd89fc54 (2026-12-09); council r0: haiku 8, sonnet 8, luna 9, astra 9; r1: sonnet 8, sol 9; extra: sol 9, astra 9; accepted by master-pugleaf-0. Note: a persistent lookup failure stops that one group from advancing (one [FETCHER] line per run).

## Outcome (audit 2026-12-22)
Done as fetch-pipeline 3fe68588..dd256780, merged ab801043 (2026-12-10), released. Nothing left.
