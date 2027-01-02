# Two-day Pugleaf code review

> Assigned to Codex, reference only. The findings and review notes are in `reports/`.

## Baselines

Review `testing-001` at `02f2a29804bbe80fb126f925812ad30c1c9fefb5`. Cross-check candidates against local Codex commit `6334167f1e9741e224e9d9d301621ba3fac1a1c1`, which implements the six previously queued plans. Use the isolated Codex worktree for source inspection and use Git to compare both snapshots. Continue the audit on Codex-owned work.

Read the prior triage, `BUGS.md`, `issues.md`, queued plans and intentional-behavior tests before calling an issue new. Leave the existing hashdb layout in place. Treat 435 and 438 feed delivery accounting as deliberate.

## Day 1 · November 23 UTC

| Area | Review focus |
| --- | --- |
| `nntp-server`, `nntp-fetcher`, `nntp-transfer`, NNTP client, feed and post manager | Trace authentication and authorization, protocol state, timeouts, partial replies, queue ownership, retry and cursor updates, acknowledgement and restart. |
| `web` and administration | Trace route registration through middleware and handler checks. Review session lifecycle, CSRF and API token handling, storage paths, rendering boundaries, and background posting. |
| SQLite, history, imports and repair | Trace article, history, progress and queue writes. Check transaction and shutdown order, migration failures, duplicate intake, trimmed history, corrupt or missing sources, and partial imports. |
| Integration and triage | Check hazards shared by components. Capture concrete evidence and eliminate duplicates, unreachable paths and intentional behavior. |

## Day 2 · November 24 UTC

| Area | Review focus |
| --- | --- |
| Continued correctness checks | Use scratch fixtures for the highest-impact correctness candidates. Verify persistence, retry and the next successful run. For security, trace source and configuration defaults and document defensive mitigations. |
| Commands that change data or configuration | Review `expire-news`, `history-rebuild`, `recover-db`, `fix-references`, `fix-thread-activity`, `import-flat-files`, `mbox-importer`, `rslight-importer`, `post-queue`, `nntpmgr`, `usermgr` and `tcp2tor`. Check target selection, dry-run parity, atomic updates, rollback, and exit status. |
| Reporting and support commands | Review `audit-web-posts`, `extract_hierarchies`, `merge-active`, `merge-descriptions` and `nntp-analyze` for misleading results or partial output. Survey `benchmark_hash`, `history-demo`, `parsedates` and `test-MsgIdItemCache` for accidental writes and unsafe defaults. |
| Handoff by November 25 UTC | Retest actionable candidates against both pins when relevant. Record coverage, open checks, evidence and suggested changes so Claude can review each finding independently. |

## Evidence and outputs

- The findings report records impact, affected configurations, source lines, evidence, baseline status and a proposed correction. A confirmed issue requires a reachable path and demonstrable incorrect behavior through code tracing or an approved correctness check. Keep hypotheses and intentional behavior out of the actionable list.
- The review notes record nits, duplicate logic, misleading comments, redundant wrappers and other apparent AI noise. Include the concrete code smell and its maintenance cost. Source style alone provides no evidence of authorship.
- Run build and correctness checks as `matrix` on the job-queue test VMs under G1, using explicit scratch data. Production files and live hosts stay outside this audit. Review security defensively through code and configuration inspection and report mitigations.
- Finish with severity order, what changed between the two baselines, what was exercised, and which checks remain open.

## Outcome (audit 2026-12-22)
Done: the review deliverables are in reports/; the fixes continue under codex-two-day-review-2026-11-23-patch-results.md.
