# Plan: maintenance tools report failures (exit status, dry-run counts, small fixes)

> 2026-11-23: the user assigned these fixes to Codex. Do not run this plan; it stays as reference for reviewing Codex's changes.

## Context
Codex review 2026-11-23, triage reports/codex-review-2026-11-23-triage.md #12-#19, all confirmed by reading
at 02f2a29. Offline admin CLIs; no remote trigger. Each fix is small and independent.

| # | Tool | Fix | File |
|---|---|---|---|
| 12 | recover-db | at main.go:381 check `len(report.Errors) > 0` before the EMPTY branch -> ERROR, errorGroups++, exit != 0; same in the post-repair re-check (:431) | cmd/recover-db/main.go |
| 13 | fix-references -rebuild-threads | use `db.RebuildThreadsFromScratch` (clears threads, thread_cache, cached_trees, tree_stats) instead of the local rebuild (main.go:296,472) | cmd/fix-references/main.go |
| 14 | expire-news dry-run | pass expectedAgeRemoved into pruneArticlesInGroup; dry-run base = total - age victims (main.go:266,805-866) | cmd/expire-news/main.go |
| 15 | merge-descriptions | exit 1 when no input was read; write .tmp then os.Rename (main.go:69,151) | cmd/merge-descriptions/main.go |
| 16 | import-flat-files | exit 1 when totalErrors > 0, after closing the DB manager (main.go:646-662) | cmd/import-flat-files/main.go |
| 17 | nntp-analyze | date-only -end-date is inclusive: end of that day (analyze.go:1084); help text says so | internal/processor/analyze.go, cmd/nntp-analyze/main.go |
| 18 | tcp2tor -add | write IPv6 hosts as `[v6]:port:host:port` and teach the loader to parse brackets; add/load round-trip test (main.go:656, ~558) | cmd/tcp2tor/main.go |
| 19 | audit-web-posts | only `fs.ErrNotExist` counts as missing; other stat errors -> errs++ (exit 2) (main.go:197) | cmd/audit-web-posts/main.go |

## Waves
### Wave 1 (disjoint files)
- slice `tools-db`: #12, #13, #14 + tests.
- slice `tools-files`: #15, #16, #19 + tests.
- slice `tools-misc`: #17, #18 + tests.

## Checks
CLAUDE.md checks on a test host via jobq.sh.

## End-to-end
Per tool on a test VM with `-data ./data-test-tools-exit-status`: corrupt group file -> recover-db exit != 0;
merge-descriptions with an empty dir -> exit 1, output unchanged; tcp2tor -add -listen-host ::1 then -config loads.

Not in the review council list (docs/tools): one reviewer plus test-host run.

## Outcome (2026-11-29)

Implemented by Codex as part of 6334167 (on v0.6.21), ported onto testing-001 05747ad and split by plan
(branch worktree-agent-a0b7d6c177bd3814a, worktree /claude/trees/go-pugleaf/agent-a0b7d6c177bd3814a), round-0 and
council fixes on top; merged into testing-001 as 5b7b8c9. User decisions 2026-11-29: empty XHDR windows do not
advance progress; bad XHDR records are skipped; fetch retries never park (per provider, retried each run); intake
rejects are not retried; history writer errors stay non-fatal; -trim keeps refs of groups without a readable DB
file; unparseable mbox tails stay failed. Reviews: /claude/projects/go-pugleaf/council-codexport-2026-11-29/
(round 0 Haiku 6, Sonnet 8, Luna 7, Astra 8; council r1 Sonnet 8, Sol 7; council r2 Sol 9, Sonnet 9). Not
deployed yet.
