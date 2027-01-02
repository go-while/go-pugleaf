# Plan: mbox-importer input integrity (truncated bodies, unread inputs marked done)

> 2026-11-23: the user assigned these fixes to Codex. Do not run this plan; it stays as reference for reviewing Codex's changes.

## Context
Codex review 2026-11-23, triage in reports/codex-review-2026-11-23-triage.md (#1, #2), confirmed by reading at 02f2a29.
- #1: `readBody` (cmd/mbox-importer/article.go:118-124) treats any read error like EOF and keeps the partial body.
  A truncated .gz (io.ErrUnexpectedEOF from gzip via go-lib-mbox2nntp) stores half an article; the input fails at
  Close (inputs.go:372), but a retry with a repaired file finds the Message-ID present (import.go:255, 1016-1023)
  and keeps the short body. A body line > mbox.MaxLineLength (1 MiB, ErrLineTooLong) ends the body the same way.
- #2: `finishInput` (track.go:726-742) has no case for `c.StoppedEarly || c.Unread`, so a sticky ErrLineTooLong
  (import.go:222-226) or a stuck spool parser (spool.go:303-309) records "done" and the next run skips the rest.
  The rename path already excludes these (import.go:828), so the DB state contradicts the documented rule.
Production (arc1-ca, `-from-iafetch -parallel 4 -group-from-name`) uses the tracking DB as the state.

## Design
- `readBody` returns its last non-EOF error; `handleMessage` counts it as `c.Errors++` and does not hand the
  article to the sink (covers spool.go, which calls handleMessage).
- `finishInput`: `case c.StoppedEarly || c.Unread: trackFailed, "parser stopped early / unread rest"`.
  Exit status: keep README:289 semantics (exit 0) unless the user decides otherwise; the row is failed so the
  next run retries.
- Out of scope (notes): a plain mbox cut mid-article ends with clean EOF (would need holding the last article
  until Close); commit-barrier race (#21, issue list).

## Waves
### Wave 1
- slice `importer-integrity`: both changes plus tests. Owned: cmd/mbox-importer/article.go, import.go, track.go,
  README.md (one sentence), new/extended tests in cmd/mbox-importer/*_test.go.
  Tests: truncated gzip fixture -> article not stored, input failed; repaired retry stores the full body.
  Line > 1 MiB -> row failed (not done), rest retried on rerun. Test fails on base, passes on head.

## Checks
CLAUDE.md checks on a test host via jobq.sh (gofmt, vet, build, go test -race ./cmd/mbox-importer/...).

## End-to-end
On a test VM: `mbox-importer -data ./data-test-importer-integrity` with a truncated .gz and a long-line mbox;
check the tracking rows (failed) and article bodies; rerun with fixed inputs -> full bodies, rows done.

Review council applies (cmd/mbox-importer parsers).

## Outcome (2026-11-29)

Implemented by Codex as part of 6334167 (on v0.6.21), ported onto testing-001 05747ad and split by plan
(branch worktree-agent-a0b7d6c177bd3814a, worktree /claude/trees/go-pugleaf/agent-a0b7d6c177bd3814a), round-0 and
council fixes on top; merged into testing-001 as 5b7b8c9. User decisions 2026-11-29: empty XHDR windows do not
advance progress; bad XHDR records are skipped; fetch retries never park (per provider, retried each run); intake
rejects are not retried; history writer errors stay non-fatal; -trim keeps refs of groups without a readable DB
file; unparseable mbox tails stay failed. Reviews: /claude/projects/go-pugleaf/council-codexport-2026-11-29/
(round 0 Haiku 6, Sonnet 8, Luna 7, Astra 8; council r1 Sonnet 8, Sol 7; council r2 Sol 9, Sonnet 9). Not
deployed yet.
