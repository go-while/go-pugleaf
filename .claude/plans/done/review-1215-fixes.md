# Plan: fixes for the 2026-12-15 review findings (issues.md) + mbox long-line stop

## Context
The 2026-12-15 review of testing-001 (v0.6.39, 1fa36de7) listed 31 findings in
`issues.md` (main checkout, section "Findings from the 2026-12-15 review of testing-001";
read it there: /tank0/efs/GO/src/github.com/go-while/go-pugleaf/issues.md, it is not committed).
Done: #1 (a69291aa), #3 for expire-news (2ca05a8b). Closed, no work: #22, #23 (PHP is
abandoned). The user (2026-12-18): fix all the others, in parallel, Opus 5.5 high; plus the
it.sport.calcio stop: the mbox parser stops at a line over 1 MiB ("parser stuck (same error
twice): <offset>:line too long (over 1048576 bytes)", cmd/mbox-importer/import.go:311-315 and
spool.go:398) and the rest of the file is never read (arc1-ca: it.sport.calcio.20141110,
20141112, 20141225, it.sport.calcio.fiorentina.20141121, 20141207).

Base: testing-001 d2513c61 (0.6.40). Integration branch `plan-review-1215` in the worktree
/claude/trees/go-pugleaf/plan-review-1215 (the main checkout stays on testing-001).

## Rules for every slice
- Smallest change that fixes the finding; expected size below (lines added+removed, tests
  included). More than twice that: stop and report before finishing.
- One commit per finding (subject names the issue number, e.g. "cron: reload the job before
  launch (issues.md #2)").
- A regression test per finding where practical, in proportion to the fix: it fails on the
  base and passes on the head (run both on a test host and report it).
- Builds, tests and test programs only on the test hosts, never on this machine.

## Waves
### Wave 1 (all slices in parallel, disjoint files)
- `cron` — #2, #18. Owns internal/web/cronjobs.go, internal/web/web_admin_crons.go (+ their
  _test.go). ~120.
- `fixrefs` — #3 (fix-references part), #14. Owns cmd/fix-references/*. ~100.
- `recoverdb` — #3 (recover-db consistency scan), #7, #8. Owns cmd/recover-db/*,
  internal/database/db_rescan.go. #7: the smallest safe form (refuse the install when spam or
  user_spam_flags rows exist for the group, or remap by Message-ID if that is smaller). ~180.
- `nntpclient` — #4, #9, #25. Owns internal/nntp/nntp-client-commands.go,
  internal/nntp/nntp-article-common.go, internal/processor/bulkcheck.go,
  internal/processor/proc-utils.go, internal/processor/rslight.go, cmd/nntp-fetcher/main.go
  (only if #4 needs it) (+ tests). ~200.
- `importer` — #10, #11, mbox long-line stop. Owns cmd/mbox-importer/article.go, spool.go,
  anews.go, import.go (+ tests). Long line: the importer must skip the message with the
  overlong line and go on reading the rest of the file, not stop. The parser is
  github.com/go-while/go-lib-mbox2nntp (module cache on the test host); never edit or replace
  it: if the fix needs a library change, report exactly what is needed. ~120.
- `track` — #12. Owns cmd/mbox-importer/track.go (+ track_test.go). ~80.
- `backup` — #5, #13. Owns cmd/backup-importer/*. ~150.
- `histdrain` — #6. Owns internal/processor/threading.go, internal/processor/processor.go,
  internal/database/db_batch.go, cmd/rslight-importer/main.go (+ tests). ~100.
- `activefile` — #15, #16, #17. Owns internal/preloader/*, cmd/web/main_functions.go,
  cmd/merge-active/*, internal/processor/intake.go only if needed for shared alias
  validation. ~150.
- `webforms` — #21, #26. Owns internal/web/web_profile.go, web/templates/profile.html,
  internal/web/web_admin_newsgroups.go, web/templates/admin_newsgroups.html. ~80.
- `smallcli` — #19, #24. Owns cmd/tcp2tor/*, cmd/nntpmgr/*. ~80.
- `misc` — #20, #30, #31. Owns internal/database/embedded_migrations.go,
  cmd/import-flat-files/*, scripts/nntp-transfer-loop.sh. ~60.
- `analyze` — #27, #28, #29. Owns internal/processor/analyze.go, cmd/nntp-analyze/*. ~150.

## Review
Per slice one fresh reviewer (approval.md "Review council": Sonnet 5.5 medium), round 2 only
for fixed round-1 findings. Then merge into plan-review-1215, full CLAUDE.md checks on a test
host, then the user OKs the merge into testing-001.

## Checks
CLAUDE.md "Checks" on the merged tree (test host via jobq.sh).

## Progress
2026-12-18: wave 1 done, all 13 slices merged into plan-review-1215 (worktree /claude/trees/go-pugleaf/plan-review-1215), one Sonnet 5.5 medium review each; review record /claude/projects/go-pugleaf/reviews/review-1215-fixes/README.md.
- cron r1 found a hang (background child holding output), fixed with WaitDelay + capped writers, r2 clean.
- backup #5: user chose the smaller fix (per-batch insert count, no marker/-recount); accepted gap: crash between batch commit and count update undercounts.
- importer: long-line stop fixed in the importer (lineReader + resync), no library change.
- lead fix a77f7a9b: admin future-post cleanup UTC cutoff (same bug as #17).
- Pre-existing, for the issue list: mbox-importer sweepInterrupted reads live runs and UPDATEs in two steps (a run opening in the gap can mark a new run's inputs interrupted); overview-only rows with lines=1 are served as a one-blank-line body; analyze GROUP count may be a server estimate.
- Next: full checks on the merged tree (test host), then the user's OK for the merge into testing-001.

## Outcome (2026-12-22)
Merged into testing-001 as aed651a4 (Merge plan-review-1215: fixes for 28 review items, issues.md 2-31) plus 72e3d1d5 (mbox Peek errors); released in v0.6.41 and later. Review: Sonnet 5.5 per slice, Astra 6.3 high r1/r2 on the whole change; record in /claude/projects/go-pugleaf/reviews/review-1215-fixes/.
