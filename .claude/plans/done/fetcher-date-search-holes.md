# Plan: fetcher-date-search-holes (start-by-date search must never skip articles)

## Context
Read-only report from uarc-py-28cb (usenet_archiver lead), 2026-11-16:
/tank0/efs/GO/src/github.com/go-while/usenet_archiver/reports/go-pugleaf-fetcher-check-uarc-py-28cb.md.
Confirmed by pugleaf-1 by reading `internal/processor/proc_DLArt.go` `FindStartArticleByDate` (testing-001 1f5db36):
in the binary search, an XOVER error, an empty reply (423, a hole: cancelled or expired number) or a Date that
does not parse at the probe point `mid` always sets `FetchStart = mid` ("try moving up"). When the target date
is below `mid`, every article between the target and `mid` is skipped: `DownloadArticlesFromDate` writes progress
`startArticle-1`, so those numbers are never fetched from that provider. Reached with `-download-start-date` and
on a first run with ExpiryDays. A transient failure (timeout, dropped connection, 400/503, no pool connection)
has the same effect. The first/last probes also ignore errors silently.

## Design
- XOVER error at any probe (not ErrNoArticlesInRange): return the error; the caller writes no progress and the
  group is retried on the next run.
- Hole at `mid` (423 / no rows / unparsable Date): probe `XOVER mid-min(mid+K, FetchEnd)` (K = 64) and decide by the
  first row with a parsable Date (its number replaces `mid` for the comparison). If the window has none, move
  down (`FetchEnd = mid`): unknown means start lower, which fetches more but never skips.
- First/last probe errors (not 423): return the error as well.
- Optional slice (report item 2, not a bug): cap XOVER rows at `end-start+1` like XHDR does
  (`internal/nntp/nntp-client-commands.go` XOver, `readMultilineResponse`), so a broken server can't make
  `XOVER 5-5` hold up to the 512 MiB list budget per connection.

## Waves
### Wave 1
- slice `date-search`: owned files `internal/processor/proc_DLArt.go`, new
  `internal/processor/proc_DLArt_datesearch_test.go`. Tests with the nntp-testkit fake server: a hole at the
  first probe point with the target date below it; a 503 at a probe (error returned, no progress written);
  unparsable Date at `mid`; an all-hole window (moves down).
- slice `xover-row-cap` (optional): owned files `internal/nntp/nntp-client-commands.go`, a test in
  `internal/nntp/nntp-client-hostile_test.go` or a new file.

## Checks
CLAUDE.md list, on the test hosts only through jobq.sh (guard G1: nothing builds or runs on this machine).
No timing asserts (user decision).

## End-to-end
None beyond the fake-server tests.

## Outcome (2026-11-17)
- Branch date-search (worktree /tank0/claude/trees/go-pugleaf/date-search), commits 51db4ab..ad73804, merged into
  testing-001 (not pushed). Only internal/processor/proc_DLArt.go and the new proc_DLArt_datesearch_test.go.
- FindStartArticleByDate: no first/last shortcuts; bisects First-1..Last; each step reads an XOVER window (64, then a
  wide one capped at nntp.MaxReadLinesXover) and decides by the median of readable Dates, moving the lower bound only
  over a leading run of >= 2 before-target articles; holes crossed only as far as a narrow window showed them empty;
  probeDateFind (doubling + bisection, overflow-safe, shutdown checks) finds articles above wide holes; XOVER errors
  other than 423 end the search with the error (no progress written).
- 21 tests (fake provider: holes, bad/misdated/future dates, errors, stale low water, truncating provider, huge Last,
  cap 1000); 12 fail on 42dba6e; the later guards fail on the round they guard. Full processor package + vet green.
- Round 0: Haiku, Sonnet, Luna (two passes + cross-checks), all findings fixed or decided. Council r1: claude-sonnet 8,
  gpt-6.1-sol (3 Med: provider truncation, old outlier above boundary, overflow loop) fixed; r2: gpt-6.1-sol 9,
  claude-sonnet 8 (2 Low, one fixed). Merge decided by master-pugleaf-0 (stuck-decision rule).
- Follow-up (issues.md "Date-start search assumes mostly rising Dates"): backfill majority, outlier noise, sparse
  groups, providers truncating XOVER below one narrow window, a leading undated/forged article over-fetches.
- The optional slice xover-row-cap was done separately (branch xover-row-cap 8d92639..19520a9, merged into testing-001
  2026-11-17): XOVER rows capped at end-start+1, reader accepts exactly its line limit; 8 tests (7 fail on the base);
  no finding in round 0, council r1/r2 or the extra Sol+Astra round; merge decided by master-pugleaf-0.
