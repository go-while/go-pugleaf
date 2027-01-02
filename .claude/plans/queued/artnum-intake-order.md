# Plan: article numbers in intake order

Status: design 2026-12-24 (agent large-artnum); phase 1 implemented on branch worktree-agent-ae878936a8983cea8,
phase 2 waits for a user decision.

## Context

issues.md, status block "large": "article numbers in intake order (with the Xref work)"; the entry of 2026-11-29
(-workers review). Related: plans done/xref-history.md, xref-batched-lookup.md, xref-leftovers.md (Xref from the
history tokens `groupID:articleNum`, the numbers the batch writer gave), the user decision of 2026-10-16 that the
fetcher stays in bulk mode and files only the fetched group (crossposts are never filed on arrival, so each group
follows the origin's order), and queued/archive-author-and-text-search.md (one pass per group on feed-us-oh:
reorder by date, threads, author key).

## What is wrong today

The number of an article in a group is given by the batch writer (internal/database/db_batch.go
processOverviewBatch: `INSERT ... VALUES ((SELECT MAX(last_num, MAX(article_num)) + 1 ...))`) in the order of the
slice it drained from the group's BATCHchan. From ProcessArticle to that slice:

1. ProcessArticle (internal/processor/threading.go) ends with `go func(...) { BatchCaptureOverviewForLater(...) }`:
   one goroutine per article.
2. BatchCaptureOverviewForLater sends the article into the one `dividerChan`.
3. BatchDivider (one goroutine) moves it into the group's BATCHchan (FIFO).
4. processNewsgroupBatch (one writer per group, BATCHprocessing) drains BATCHchan in order and numbers in order.

Steps 2-4 keep the order. Step 1 does not: the goroutines of consecutive articles race for dividerChan, so the
numbers follow goroutine scheduling, not the order in which ProcessArticle accepted the articles. That is the
reordering seen with mbox-importer -workers 1 (number 28 holding the article read after number 29's), although
the importer hands articles over strictly in file order (cmd/mbox-importer/pipeline.go: one submitter). For a
crosspost filed in several groups (non-bulk intake), two articles can even get opposite relative order in two
groups.

A second, separate source exists only in the fetcher (internal/processor/proc_DLArt.go DownloadArticles): the
ARTICLE fetches of one group run on several connections, and the processing loop hands the articles to
ProcessArticle in completion order (groupBatch.ReturnQ), not in the listing order the feeder handed them out.
Within one run an article can move by up to about the number of fetch connections (plus reused crossposts, which
come back at once). Retries (fetch_retry.go) come back in a later run and are numbered then: that is intake
order and stays.

## Paths that number articles

| Path | Caller of ProcessArticle | Order handed over | Effect of step 1 |
|---|---|---|---|
| nntp-fetcher (bulk) | proc_DLArt.go processing loop, fetch_retry.go | completion order of the fetch connections | yes, plus the completion order |
| nntp-server IHAVE/TAKETHIS/POST (non-bulk) | ProcessIncomingArticle / ProcessPostedArticle, one goroutine per client | order the connections reach the capture point | yes; crossposts in several groups |
| web post queue (bulk, Posted) | PostQueue.go | queue order | yes |
| mbox-importer | ProcessImportedArticle from the one submitter per input | file order (-workers N included) | yes (the reported case) |
| rslight importer | rslight.go (bulk) | its read order | yes |
| import overview only | proc_ImportOV.go -> InsertOverview, sequential | listing order | no (own numbering, sequential) |
| backup-importer, recover-db case merge / reorder | own SQL, sequential | own order | no |

## Options

A. Ordered hand-off of the captures (chosen for phase 1). Every capture takes a turn under a mutex at the point
   where ProcessArticle hands the article over (still under article.Mux, before it returns); its goroutine waits
   until the capture before it finished, then captures as today. Order = the order ProcessArticle calls reached the
   hand-off. A chain of done channels: no new long-lived goroutine, nothing to close at shutdown, no change in
   internal/database. Cost: captures of one Processor become sequential; they were already funnelled through the
   single dividerChan/BatchDivider, so throughput does not change. The goroutines stay bounded by the capture
   limiter (A-tools-1, MaxCaptureInFlight).
B. One ordered capture queue with a single sequencer goroutine per Processor. Same order as A, but a long-lived
   goroutine and a channel that needs a close path at shutdown (producers can still send after the stop): more code
   for the same result.
C. Number at hand-over (ProcessArticle reserves the number, the writer inserts with it). Deterministic even across
   writers, but needs the next number per group in memory or a DB read per article, gaps when a batch is dropped,
   and a change of every insert path (the seq table, INT-5 high-water rules, expire-news, recover-db). Large and
   risky; only worth it if numbers must be known before the commit (they need not: Xref is built from history
   tokens written after the commit).
D. Fetcher reorder buffer (phase 2, separate decision). In the processing loop, hold a completed item until all
   items handed out before it have completed, then ProcessArticle them in handout order. Bounded by the number of
   items in flight (connections + reused crossposts of one listing chunk). Touches the most involved loop of the
   fetcher (health counting in completion order, the record-mode drain, stall timeouts, skipQueued, the break paths
   that must still process or release the held items). Gain: the order of one fetched group matches the origin's
   listing exactly instead of within a window of a few articles.

## Chosen approach

Phase 1 (implemented): option A.
- internal/processor/capture_order.go (new): `captureOrder` (mutex + tail channel) with `next()` returning the
  previous capture's done channel and a new done channel; `waitCaptureTurn(prev)`.
- internal/processor/processor.go: one field `capture captureOrder` in Processor (zero value ready; per Processor,
  so tests with their own database and processor never wait on each other).
- internal/processor/threading.go, capture case of processArticle only: take the turn before the `go func`, and in
  the goroutine wait for the turn after the test hook, capture, then close done (before the slot release).
- Shutdown: BatchCaptureOverviewForLater already drops the capture once the database stopped, so a chain unwinds
  at shutdown as each goroutine returns; a held capture holds the ones behind it, which would have waited on the
  same dividerChan anyway.
- Shared files: threading.go (only the capture block at the end of processArticle and the hook comment) and
  processor.go (one struct field). The lazy-threader work touches the threading phases in internal/database
  (db_batch.go batchProcessThreading ff.); no overlap with the numbering change, which does not touch
  internal/database.

Phase 2 (user decision): option D in proc_DLArt.go, or leave the fetcher's in-window completion order as it is.

## Fit with archive-author-and-text-search (one-pass reorder by date on feed-us-oh)

- The one pass renumbers each archived group by date once; it repairs what was numbered before this change (and
  the fetcher's in-window order). After it, new articles are appended at the end in intake order by phase 1; the
  pass does not need to run again for new intake.
- Phase 1 changes no schema, no insert path, no numbering rule (article_num_seq, INT-5): it only changes which
  article reaches the writer first. A group converted by the pass and copied back keeps working unchanged.
- Intake order is not date order: a live fetch or a peer feed can bring an old article late. The pass sorts by
  date, intake appends by arrival. That is the intended split (numbers after the pass are stable; a later pass
  would renumber again and must then also redo the history tokens and threads).
- The pass must rewrite the history tokens `groupID:articleNum` of the renumbered group (or run a history
  top-up/rebuild for those groups), or Xref in -xref full and the history-based crosspost reuse point at old
  numbers. That is a requirement on the archive plan, not on this one.
- Order of rollout: deploy phase 1 on arc1-ca before the first batch of the pass is copied back, so groups that keep
  fetching (the BWH runs, chmurka) do not add new out-of-order numbers after their reorder.

## Migration and compatibility

None. No schema change, no flag, no setting. Existing numbers stay as they are (recover-db -reorder-by-datesent or
the archive pass for existing data). Behaviour change: captures of one Processor reach the batch writer in hand-off
order instead of in parallel; nothing else.

## Risks

- One capture blocked for long holds the ones behind it. Today it would have blocked in the same place
  (dividerChan, BatchDivider's MaxQueued brake); the per-article article.Mux wait is the only new dependency, and the
  callers hold article.Mux only briefly after ProcessArticle returned (ProcessPostedArticle copies the groups).
- Concurrent producers (several nntp-server connections, mbox-importer -parallel inputs) interleave as they reach
  the hand-off point: deterministic per producer, not across producers (nothing can be across them).
- The capture limiter's waiting producers (acquire with wait) are not FIFO among themselves: irrelevant for one
  producer, and the order is fixed only at the hand-off.

## Tests (internal/processor/capture_order_test.go)

- TestCaptureOrderHeldFirstCaptureKeepsNumbers: the first article's capture is held in its goroutine
  (testBeforeCapture) until the second is either stored (old code) or parked waiting for its turn (seen in a
  goroutine dump); then the numbers must be 1 and 2 in intake order. Fails on testing-001 (310a90be) every time,
  passes with phase 1. Hooks, channels and polls with a hang guard only (no timing asserts).
- TestCaptureOrderManyArticles: 300 bulk articles in a row, numbers must equal the intake order.
- TestCaptureOrderChain: unit test of captureOrder.next.

## Checks

gofmt -l internal/processor; go vet ./...; go build ./...; go test -race ./internal/processor/... and the CLAUDE.md
list (test host only, guard G1). Review council: internal/processor intake path.

## Decisions for the user

1. Phase 2 (fetcher reorder buffer in DownloadArticles): do it, or accept the in-window completion order of the
   fetch connections (the archive pass sorts those groups by date anyway)?
2. Rollout order on arc1-ca: deploy phase 1 before the archive pass copies the first batch back (proposed).
