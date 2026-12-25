# Plan: history safety (trim guard, flush fail-stop)

> 2026-11-23: the user assigned these fixes to Codex. Do not run this plan; it stays as reference for reviewing Codex's changes.

## Context
Codex review 2026-11-23, triage reports/codex-review-2026-11-23-triage.md (#5, #6), confirmed by reading at 02f2a29.
- #5: `history-rebuild -trim` checks only `<data>/history` (cmd/history-rebuild/main.go:162). `OpenDatabase`
  (:169, db_init.go:336,345) creates a missing cfg/pugleaf.sq3 empty and migrates it; resolveTrimGroup
  (:655-666) then treats every group as absent ("removing its history refs"), RemoveArticleAt (:618-622)
  counts them as Removed, exit 0. Same when `<data>/db/` is missing or not mounted. Group DBs stay; a full
  history-rebuild restores the index.
- #6: internal/history/history.go:737-749 logs "dropping N ops" when executeDBTransaction fails with a writer
  connection error (:786-789) or a non-busy BEGIN error (:867-871), and still does `pending.Add(-n)`.
  Busy BEGIN (:845) and in-transaction errors (:879) already fail-stop. Only environment faults reach it.

## Design
- #5: in trim mode, before OpenDatabase: refuse when cfg/pugleaf.sq3 or `<data>/db` is missing; after opening,
  refuse when the newsgroups table is empty. Optional ratio guard: abort if more than N% of referenced groups
  are unusable unless `-trim-force`.
- #6: make the drop path fail-stop like :845/:879 (log.Fatalf), matching the author's stated policy.
  (Retry-with-order is the alternative; not chosen unless the user prefers it.)

## Waves
### Wave 1
- slice `history-safety`: owned cmd/history-rebuild/main.go, internal/history/history.go (flushBatch only),
  tests in cmd/history-rebuild/. Test: trim against a data root with a history dir but no catalog / no db dir
  -> refuses, history untouched (fails on base).

## Checks
CLAUDE.md checks on a test host via jobq.sh.

## End-to-end
Test VM: `history-rebuild -data ./data-test-history-safety -trim` with cfg/pugleaf.sq3 moved away -> exit != 0,
no catalog file created, history row count unchanged.

Review council applies (history index).

## Outcome (2026-11-29)

Implemented by Codex as part of 6334167 (on v0.6.21), ported onto testing-001 05747ad and split by plan
(branch worktree-agent-a0b7d6c177bd3814a, worktree /claude/trees/go-pugleaf/agent-a0b7d6c177bd3814a), round-0 and
council fixes on top; merged into testing-001 as 5b7b8c9. User decisions 2026-11-29: empty XHDR windows do not
advance progress; bad XHDR records are skipped; fetch retries never park (per provider, retried each run); intake
rejects are not retried; history writer errors stay non-fatal; -trim keeps refs of groups without a readable DB
file; unparseable mbox tails stay failed. Reviews: /claude/projects/go-pugleaf/council-codexport-2026-11-29/
(round 0 Haiku 6, Sonnet 8, Luna 7, Astra 8; council r1 Sonnet 8, Sol 7; council r2 Sol 9, Sonnet 9). Not
deployed yet.
