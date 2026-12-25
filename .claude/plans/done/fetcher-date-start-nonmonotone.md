# Plan: fetcher-date-start-nonmonotone (date start must not skip articles in groups whose Dates are not in number order)

## Problem
A date start (`-download-start-date`, a group with local articles and no progress on this provider
(progress 0: newest local article date), the first run of a group with `expiry_days`) picks one start
article; `processor.DownloadArticlesFromDate` writes progress `start-1` and fetches from `start` on.
`FindStartArticleByDate` (plan fetcher-date-search-holes) bisects the numbers by the median Date of
XOVER windows. That is right only when Dates mostly rise with the numbers. In archives and backfills
(old articles numbered late, a renumbered or re-imported group) a block of before-target Dates steers
the bisection above articles dated on/after the target: they lie below `start`, the progress passes
them and they are never fetched from that provider (issues.md "Date-start search assumes mostly
rising Dates"). No bisection can find the lowest such article: every article below the start has to
be looked at once.

## Options
1. Keep the bisection, verify below it: a scan of First..start-1 anyway, so no cheaper than 2.
2. Linear scan (chosen): `XHDR Date` from First upward, start at the first article whose Date is
   on/after the target or cannot be read. Exact on the "never skip" side; one-time cost per date start.
3. Date mode: list every range by XOVER and fetch only articles dated on/after the target. Also
   avoids fetching the old articles between the start and the end, but needs a filtered listing in
   the download path (internal/processor) and per-group state that survives runs. Too big for now.
4. XOVER scan instead of XHDR Date: same result, about 5x the bytes per article.

## Chosen approach
- `nntp.Pool.XHdrListRange(group, header, ...)`: the fetcher's robust range listing
  (`XHdrFetchRangeStats`: 423 = empty, capped replies continued, records outside the request
  dropped and counted, GROUP check after an empty end) for any header field.
- cmd/nntp-fetcher `findDateStart`: lists `Date` over First..Last in chunks of 10000 numbers (each
  read to its end); returns the lowest number with a Date on/after the target, an unreadable Date
  or `(none)`. A chunk that dropped a reply line returns the chunk's first number (the line may stand
  for any article there). Every XHDR error ends the search with the error: no progress is written.
  No hit at all: the last article (all of First..Last is before the target).
- cmd/nntp-fetcher `downloadFromDate` replaces the two `proc.DownloadArticlesFromDate` calls: the same
  progress steps (temporary cursor start-1 or -1, `DownloadArticles` of one range, "not passed"
  check, restore of a higher cursor), with the start from `findDateStart`. The 2-day margin stays.
- processor's `DownloadArticlesFromDate`, `FindStartArticleByDate` and the probe helpers are no longer
  called by the fetcher (their only caller); removing them is left to the lead (internal/processor is
  another agent's area in this round).

## Cost in NNTP commands
- Before: about 2-3 XOVER windows (64 to 1000 numbers) per bisection step, ~20-40 commands for any
  group size.
- Now: one `XHDR Date` per 1000 numbers from First to the end of the 10000-number chunk that holds
  the start, plus at most one GROUP per chunk whose last request ended empty. About 40 bytes per
  existing article (a 1M-article group whose start is near the top: ~1000 commands, ~40 MB). Paid
  once per date start: per run with `-download-start-date`, once per group with progress 0 or a first
  `expiry_days` run. A stale low water mark far below the first article costs one empty XHDR per 1000
  numbers of the gap.
- Accepted trade-off: the start is exact on the low side; everything from it up is fetched, also the
  old articles between it and the newest ones (as before for any article above the start). One
  forged-future or undated article low in a group pulls the start down to it (more is fetched, nothing
  skipped).

## Tests
- cmd/nntp-fetcher `datestart_test.go`: `findDateStart` against the kit's fake server (Store mode):
  backfill block, rising Dates, unreadable Date, dropped reply line, a gap over 1000 numbers, more
  than one chunk, nothing after the target, XHDR unsupported (error).
- cmd/nntp-fetcher `e2e_datestart_test.go`: the fetcher binary with `-download-start-date` and with
  `expiry_days` on a group whose recent articles are numbered below a backfill block: every recent
  article is fetched and the progress ends at Last. Fails on testing-001 (the recent block is skipped).
- `e2e_groupsel_test.go` date-start case: counts the `XHDR Date` windows instead of XOVER windows.

## Open questions for the user
1. Cost: a full `XHDR Date` scan per date start instead of ~30 XOVERs. Keep the bisection as an opt-in
   for huge groups that are known to be in date order?
2. Outliers: should Dates far in the future (forged) or unreadable Dates pull the start down
   (now: yes, never skip), or be ignored (skips those articles, fetches less)?
3. Date mode (option 3) later, so old articles above the start are not fetched either?

## Outcome (2026-12-24)
Merged into testing-001 as 5cc18797 (large-datestart; the user: "Merge"): the date start lists the Dates upward with
XHDR Date and starts at the first article on or after the date, also in archives that are not in date order.
Reviews: /claude/projects/go-pugleaf/reviews/large-datestart-2026-12-24/, large-datestart-merged-2026-12-24/, large-datestart-merged2-2026-12-24/.
