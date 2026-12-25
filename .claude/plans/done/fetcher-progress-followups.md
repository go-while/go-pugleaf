# Plan: fetcher progress follow-ups (FU-progress-cut, FU-progress-empty)

> 2026-11-23: the user assigned these fixes to Codex. Do not run this plan; it stays as reference for reviewing Codex's changes.

## Context
Both were found in e2e-gap-tests (.claude/plans/done/e2e-gap-tests.md:196-203) and pinned by tests as
"decide in a follow-up"; the follow-up was never queued. Codex review 2026-11-23 raised them again (triage
reports/codex-review-2026-11-23-triage.md #10, #11), confirmed by reading at 02f2a29.
- FU-progress-cut: an ARTICLE transport error / cut reply / pool.Get failure only does `errs++`
  (internal/processor/proc_DLArt.go:417-421); `gotQueued` counts errored items, so progress passes the hole
  (:483, :522). Pinned at proc_DLArt_upstream_test.go:314-319 as an accepted trade-off. No rescan exists.
- FU-progress-empty: a provider window >= max-batch (1000) with no articles: the first-ask 423 is an error
  (internal/nntp/nntp-client-commands.go:610-616) and an empty complete listing gives gotQueued=-1
  (proc_DLArt.go:470-475, 521), so the same range is asked forever. Pinned in TestDLArtUpLowWater/emptied-group.

## Decisions needed (ask the user before running)
1. Cut: retry transport errors once in the batch, or progress = highest contiguous completed number (carry the
   article number in BatchItem), or keep a per-group retry list. Old reason to keep: one unreadable article
   must not block a group -> needs a cap (e.g. give up after N runs).
2. Empty: treat a complete XHDR listing (224 with no records, or 423 on the first ask inside [First,Last]) as
   success and advance to `end`; transport errors keep the error path.

## Waves
### Wave 1
- slice `fetcher-progress`: owned internal/processor/proc_DLArt.go, internal/nntp/nntp-client-commands.go,
  the two pinned tests (flip them to the decided behaviour).

## Checks
CLAUDE.md checks on a test host via jobq.sh.

## End-to-end
Loopback fake provider on a test VM (nntp-testkit) with an empty window 101-1100 and articles at 2000-2500,
and one ARTICLE that fails once; scratch `-data ./data-test-fetcher-progress`.

Review council applies (fetch progress written past unfetched articles).

## Outcome (2026-11-29)

Implemented by Codex as part of 6334167 (on v0.6.21), ported onto testing-001 05747ad and split by plan
(branch worktree-agent-a0b7d6c177bd3814a, worktree /claude/trees/go-pugleaf/agent-a0b7d6c177bd3814a), round-0 and
council fixes on top; merged into testing-001 as 5b7b8c9. User decisions 2026-11-29: empty XHDR windows do not
advance progress; bad XHDR records are skipped; fetch retries never park (per provider, retried each run); intake
rejects are not retried; history writer errors stay non-fatal; -trim keeps refs of groups without a readable DB
file; unparseable mbox tails stay failed. Reviews: /claude/projects/go-pugleaf/council-codexport-2026-11-29/
(round 0 Haiku 6, Sonnet 8, Luna 7, Astra 8; council r1 Sonnet 8, Sol 7; council r2 Sol 9, Sonnet 9). Not
deployed yet.
