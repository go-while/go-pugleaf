# Plan: fix the findings of the region review (2026-12-25)

## Context

The region review of `testing-001` at `ca8537ca` confirmed 64 findings (3 High, 28 Medium, 33 Low):
`/claude/projects/go-pugleaf/reviews/testing-001-regions-2026-12-25/REPORT.md`. None is fixed by the merge that came after it (82aa73f2).
This plan fixes all of them in 13 lanes that touch different files. Owner of the round: pugleaf-ac57. Merge into testing-001: pugleaf-1.

Decided by the user (2026-12-25):
- J1: the fetcher's size limit is preset to "no limit"; the add form takes 0; old rows with exactly 32768 are reset; rows with 262144 stay.
- Q2: the login lockout (five wrong logins a minute per user) stays as it is.
- The lanes run in parallel.

Not in this plan: push, release, deploy, live hosts, `issues.md` (another session has uncommitted changes there).

## Design

Smallest fix per finding, no new flags, no refactoring. The work orders are in `/claude/projects/go-pugleaf/reviews/region-fixes-2026-12-25/briefs/`
(`RULES.md` and one `lane-NN.md` per lane: findings, fix to take, files, size). Expected in total: about 590 changed code lines without tests.

Integration branch: `region-fixes-1225` in `/claude/trees/go-pugleaf/region-fixes-1225`, base `3d9231ed`. The main checkout stays on testing-001.

## Waves

### Wave 1: 13 lanes at the same time (`pugleaf-implementer`, own worktrees)

| Lane | Findings | Files (main ones) | Size |
|---|---|---|---|
| 1 dates, analyzer | K1 N2 N5 | internal/processor/proc-utils.go, analyze.go, cmd/nntp-analyze | 35 |
| 2 From search | E1 E2 E3 | internal/common/authorkey.go, internal/database/author_bloom.go, internal/web/web_fromSearch.go | 40 |
| 3 nntp-transfer | I1-I6 U2 | cmd/nntp-transfer/main.go, docs/TRANSFER.md | 30 |
| 4 recover, expiry | D1 D3-D6 N1 N4 U1 U4 | cmd/recover-db/main.go, db_rescan.go, cmd/expire-news, preloader.go, cmd/fix-thread-activity | 95 |
| 5 history rebuild | A1 B1 | cmd/history-rebuild | 25 |
| 6 lazy threading | C1 C2 | internal/database/thread_lazy.go | 20 |
| 7 fetcher | J1 J2 H1, interrupted first range (issues.md 14) | internal/config/config.go, admin_providers.html, cmd/nntp-fetcher/main.go, nntp-client-commands.go, migration 0045 | 60 |
| 8 mbox-importer | L1 L2 M1 M2 U4 (its part) | cmd/mbox-importer | 50 |
| 9 web admin | P1-P5 O1-O5 V2 (help text) E3 (second place) | internal/web/web_admin_*.go, cronjobs.go, internal/database/peers.go, admin templates | 100 |
| 10 web pages, API | Q1 Q3 F2 R1 R3 R4 S1 S3 S4 S5 | internal/web/web_apiHandlers.go, web_sitePostPage.go, sanitizing.go, cmd/web/main_functions.go, three templates | 60 |
| 11 queries.go | F3 F4 F5 R2 S2 U3 | internal/database/queries.go, db_spam_flags.go, thread_cache.go, webgroupPage.go | 50 |
| 12 NNTP server | G1 F1 | internal/nntp server files, internal/database/nntp_reads.go | 25 |
| 13 small tools | N3 N6 T1 T2 | cmd/tcp2tor, cmd/merge-active, cfreport.py, worktree-create.sh | 15 |

### Wave 2 (inline, on the integration branch)

- Merge the lanes; D2 in `cmd/recover-db/main.go` with the date check lane 1 exports.

## Checks

All on test hosts through the job queue, one owner (pugleaf-ac57): `go vet ./...` and `go build ./...` on the merged tree; the new tests fail on the base and pass on the merged tree
(`-race`); then the full list of CLAUDE.md on the merged tree. No timing tests.

Review: one reviewer per lane and round, at most two rounds; every finding that survives the owner's check is fixed (G2). Then the final gate, then hand-over to pugleaf-1.

## Limits

- No time limit (the user, 2026-12-25). Stop condition: all lanes merged, tested, reviewed and handed over to pugleaf-1.

## Progress

- 2026-12-25: plan written, integration branch made.
- 2026-12-25: 13 lanes done and merged on region-fixes-1225 (b86d1553). vet and build pass there; new tests of 11 packages run,
  two test-side failures fixed.
- 2026-12-25: follow-ups 204c92d0 (date parser crash, in releases since v0.6.35), 16700fb0 (recover-db), d4a94514 (admin switches),
  35d3e439 (tests, docs). Head 35d3e439; new tests run on head and base (runs c2-head, c2-base). Next: full list, review.
- 2026-12-25: full list green at 8df57eac on CT 100 (36 packages, -race; `full/tests.log`). Review r1 in four areas (Astra 6.3 high):
  database 6 findings fixed (7c211bda), fetcher and importer 6 fixed (6a9fe97b), news server and transfer 4 fixed (7d55aa28),
  web running. Worktree-hook check T2 passes (`runs/t2.log`). Next: web findings, round 2 on the fixes, full list at the final head, gate.
- 2026-12-25: done on the branch. Head 10dee1070f55d872e527723ccda4668c1156af9a: full list green (`final/tests.log`), final gate yes on every
  line, push-check OK. review r1: Astra 6.3 high (three areas) and low (web), 17/17; review r2: Astra 6.3 low, 1/1 (`review/RECORD.md`).
  Handed over to pugleaf-1 (`HANDOVER.md` in the review folder): merge into testing-001, then move this plan to done/.

## Outcome

Merged into testing-001 by pugleaf-1 as 64c537f2 (2026-12-25, in 0.6.52); the merged tree equals the tested one (10dee107).
Integration branch `region-fixes-1225`; lane worktrees `/claude/trees/go-pugleaf/agent-*` and review checkouts
`/claude/trees/go-pugleaf/astra-region-*` stay for the user to clean up. Leftovers: see HANDOVER.md in the review folder.
