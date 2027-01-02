# Plan: audit of open plans and open issues (2026-12-22)

## Context
The user asked (2026-12-22) for the state of open issues and queued plans, then: "write a plan and run a multi
agent workflow with opus 5.6 highs, only where it makes sense". The plan folders and issues.md are behind the code:
the 2026-12-15 review items #1-31 are fixed (v0.6.39-0.6.41) but not marked, review-1215-fixes is merged
(aed651a4) but still in wip/, and seven wip plans have not moved since 2026-12-09.

## Task (rules Rev 4.37, large tasks)
- Owner: pugleaf-1. Deliverable: one status table (every plan in queued/ and wip/, every open entry of issues.md)
  with evidence, then issues.md and the plan folders updated to match.
- Stop condition: table done and the bookkeeping applied; any code fix is proposed to the user, not started.
- Budget: 9 read-only agents, about 1 hour wall clock; checkpoint: the table goes to the user before any plan is
  moved to done/ on an agent's word alone (the lead checks each "done" claim against git first).

## Where agents make sense (Opus, high effort, read-only, in parallel)
Each agent audits one plan or a small group against the code at testing-001 81db0738: which parts exist (file:line,
commit), what is missing, and a recommendation (done, keep, requeue smaller, drop). No edits, no builds or tests
(guard G1), grep only in internal/ cmd/ web/ docs/ scripts/ (never the repo root: ./data is production data).
1. history-v3 (wip)
2. fetcher-batched-dupcheck (wip)
3. admin-bulk-group-settings, group-search-cache, newsgroup-empty-status (wip, web/admin)
4. pugleaf-backup-import (wip) and uat-import-plan (queued)
5. the four codex-*-2026-11-23 plans (queued)
6. transit-memory-feed and lazy-threader (queued)
7. peering-stats-inpaths-nocem and cleanfeed-shadow-compare (queued)
8. issues.md "Earlier entries" and items 10-11: still open or fixed, with evidence
9. issues.md 2026-12-15 items #1-31: the fixing commit of each

## Done by the lead without agents (no audit needed)
- review-1215-fixes: merged in aed651a4 (plus 72e3d1d5) -> done/.
- parked-history-v4-own-format: parked by the user's choice of v3 -> stays queued as parked.
- case-variant-group-merge: waits until the imports are finished (user) -> stays wip.

## Afterwards (lead)
Check every "done" claim in git, apply: mark fixed issues, move finished plans to done/ with an Outcome line,
leave the rest with a one-line status note; report the table and the proposed next fixes to the user.

## Outcome (2026-12-22)
9 Opus high read-only agents (workflow wf_a87cac02-432), lead checked every "done" claim in git. 6 plans moved to done/, 8 got a status note, issues.md has a status block at the top.
