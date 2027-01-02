# Plan: nntp-transfer checkpoints only after a complete group

> 2026-11-23: the user assigned these fixes to Codex. Do not run this plan; it stays as reference for reviewing Codex's changes.

## Context
Codex review 2026-11-23, triage reports/codex-review-2026-11-23-triage.md (#3, #4), confirmed by reading at 02f2a29.
- #3: CHECK path, cmd/nntp-transfer/main.go:1735-1772: on a Redis `pipe.Exec` error the whole `else` is skipped,
  `job.MessageIDs` stays empty, the batch reports done with no error, InsertResult (:1501) writes a clean
  progress row and the group is skipped on the next run. Default `-redis-cache=true`; a Redis restart mid-run
  is enough. The TAKETHIS path (:1845) already handles this right.
- #4: producer in internal/database/queries.go:3788-3858: returns before `defer close(resultChan)` on a
  GetGroupDB error (consumer `range` and wgP.Wait() at main.go:621 hang), no `rows.Err()`, and main.go:1527
  drops the producer error, so a partial list counts as complete.

## Design
- #3: always iterate `cmds`; a failed command already falls through to "include in CHECK". On a pipeline
  error with no cmds, include all non-nil IDs.
- #4: `defer close(resultChan)` first; check `rows.Err()`; return the producer error over an error channel;
  the consumer returns it before InsertResult so no progress row is written.

## Waves
### Wave 1
- slice `transfer-checkpoint`: owned cmd/nntp-transfer/main.go, internal/database/queries.go (only the producer
  function), tests in cmd/nntp-transfer/ and internal/database/. Tests: failing Redis client -> IDs still
  offered; producer error -> no progress row, error returned; GetGroupDB error -> no hang.

## Checks
CLAUDE.md checks on a test host via jobq.sh.

## End-to-end
Test VM: transfer from a scratch `-data ./data-test-transfer-checkpoint` to a test nntp-server on a non-default
port with Redis stopped mid-run; group not marked done; rerun completes.

Review council applies (NNTP client side, progress written past unsent articles).

## Outcome (2026-11-29)

Implemented by Codex as part of 6334167 (on v0.6.21), ported onto testing-001 05747ad and split by plan
(branch worktree-agent-a0b7d6c177bd3814a, worktree /claude/trees/go-pugleaf/agent-a0b7d6c177bd3814a), round-0 and
council fixes on top; merged into testing-001 as 5b7b8c9. User decisions 2026-11-29: empty XHDR windows do not
advance progress; bad XHDR records are skipped; fetch retries never park (per provider, retried each run); intake
rejects are not retried; history writer errors stay non-fatal; -trim keeps refs of groups without a readable DB
file; unparseable mbox tails stay failed. Reviews: /claude/projects/go-pugleaf/council-codexport-2026-11-29/
(round 0 Haiku 6, Sonnet 8, Luna 7, Astra 8; council r1 Sonnet 8, Sol 7; council r2 Sol 9, Sonnet 9). Not
deployed yet.
