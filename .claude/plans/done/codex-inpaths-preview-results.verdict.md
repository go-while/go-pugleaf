# Verdict: codex-inpaths-preview-results.md (Codex staged tree 2dbaa78b)

Checked 2026-12-24 against testing-001 310a90be. Codex base 02f2a298 is 6e92ab3d after the
history rewrite (same tree a3d2e08b); testing-001 is 517 commits further.

Branch `worktree-agent-a71d4f0a930652cd3`
(/claude/trees/go-pugleaf/agent-a71d4f0a930652cd3):

- 54325c64 port of the staged tree, conflicts resolved by hand;
- 3d815711 docs: what -inpaths does not count, README pointer;
- 6a8d2d67 golden test from INN's ninpaths;
- this file.

How it was checked:

- Every hunk was read against the current code. INN's backends/ninpaths.c and
  backends/sendinpaths.in (../inn) were the reference.
- Runs on CT 100 (feed-us-oh, Debian 13.6, Go 1.27.5, user matrix):
  - vet, build and race tests;
  - a throwaway differential test against INN's ninpaths built from that source (not
    committed);
  - fix-revert runs: each Codex correction reverted on the port, its regression test run.

Verdicts: **verified** = true for the current code; **wrong** = not true as stated;
**ported** = in the branch; **left** = not done, with the reason.

## Implemented behaviour

| # | Claim | Verdict |
|---|---|---|
| C1 | `-inpaths` on nntp-server and nntp-fetcher counts Path records after the commit; off by default | Verified and ported. db_batch.go hook in PHASE 3, after the commit. processNewsgroupBatch is the only live commit path. Both orchestrators wait for !BATCHprocessing, so db.WG.Wait() returns after the last hook call and closing the recorder after it is right. Gaps that came later or were never covered: `-pure-transit` (added after the Codex base) stores nothing and records nothing, and web posts are filed by cmd/web, which has no hook. Documented in 3d815711. |
| C2 | a shared crosspost records its first committed copy | Verified and ported. `!FeedStored` is read under article.Mux before the flag is set. TestCommittedPathObservesFirstGroupCopy. |
| C3 | fetcher copies reused from local storage are excluded | Verified and ported. reuseStoredArticle is still called only in proc_DLArt.go, where PathFromLocalCopy is set. |
| C4 | bulk crossposts dedup in a rolling cache of 262,144 IDs per process; a late copy after eviction or a restart may count again | Verified and ported. Fix-revert runs R1/R4 below. |
| C5 | the fetcher processes every fetch in bulk mode | Verified. `bulkmode := true` in DownloadArticles. The newer retry path (fetch_retry.go) is bulk too and goes through the same hook. |
| C6 | nonempty ninpaths 3.1.1 dumps under `<data>/logs/path` at UTC rollover and at shutdown | Verified and ported. Temp file, fsync, rename. Empty buckets write nothing. |
| C7 | long write outages can combine several days in one bucket | Verified. Rotation waits while a dump is pending. |
| C8 | site, relation and crosspost-ID memory is bounded | Verified: 16,384 sites and 65,536 links per bucket (the active one plus at most one pending), 262,144 IDs. |
| C9 | `sendinpaths -n -data -host` previews the last 24 h by mtime; `-r` sets days | Verified and ported. Note: INN's sendinpaths defaults to 32 days with `int(-M) <= r` and deletes the dumps it mailed. The Go preview uses an exact 24 h window and deletes nothing. |
| C10 | merges one dump at a time and validates all input before writing | Verified. iter.Seq2, and output starts only after the loop. |
| C11 | operator directory symlinks work; symlinked dump entries are ignored | Verified. os.OpenRoot on the resolved path, Lstat for regular files. |
| C12 | the report's Path identity is given explicitly | Verified (`-host` is required). |
| C13 | built from source with `go build ./cmd/sendinpaths` | Verified. There is no build_sendinpaths.sh and the release job's app list lacks it: left for the lead. |

## Review corrections

Each fix was reverted on the port; its regression test must fail then. The unmodified port passes
them all.

| # | Correction | Verdict |
|---|---|---|
| R1 | dedup of independently downloaded crossposts | Verified and ported. Reverted in the recorder (ID cache ignored): TestRecorderDeduplicatesFetchedCrossposts fails (3 articles, want 2). Reverted in db_batch (ID never passed): TestCommittedPathObservesFirstGroupCopy fails. |
| R2 | symlinked log directory, and a missing one reads as empty | Verified and ported. Missing dir read as an error: TestPreviewEmptyDataDirectory fails (no such file). Root opened at the data dir: TestPreviewFollowsConfiguredLogDirectory fails (path escapes from parent). `-host` is checked in run() before any file is read. |
| R3 | final flush also tries the active bucket after a pending error | Verified and ported. Reverted: TestFinalFlushAttemptsActiveBucketAfterPendingError fails (no dump published). |
| R4 | ID cache evicts in arrival order | Verified and ported. Reverted to "no new IDs once full": TestRecorderCountsNewCrosspostsAtCapacity fails (262,144 counted, want 262,146), the same failure as in the Codex log. |
| R5 | release.yml runs the new race tests too | Ported into both workflow lists. Not ported: the Codex tree's removal of the "Same package list" comments. Note: release.yml already lacked ./internal/feed, ./internal/peerstats and ./cmd/backup-importer before this branch. |
| R6 | folded Path: hops trimmed at the `!` boundaries | Verified and ported. Trim removed: TestCounterAcceptsPathFolding fails (nothing counted), and the folded-Path IHAVE e2e test fails (no dump). This is on purpose not INN behaviour: innd's WP output keeps the folding blank and ninpaths cuts at the first blank, so INN loses the relays of a folded Path. |
| R7 | external-server mode: skip guard before any setup | Verified and ported. Guard removed: with PUGLEAF_E2E_ADDR set the test panics (nil e2eDB); unmodified, it skips. |
| R8 | a week of 5-minute fetch dumps fits the preview limits | Verified and ported. maxDumpFiles back to 1024: TestPreviewWeekOfScheduledFetchRuns fails ("exceeds 1024 dumps"). The aggregate-record half is covered by TestPreviewMergesRepeatedGraphRecords; not reverted, the old cap is not in the tree. |

## Verification claims

| Claim | Verdict |
|---|---|
| INN's ninpaths accepts Go dumps and renders the same report; the Go preview matches INN byte for byte | **Verified as worded** (their fixtures); **not true in general**. Differential run, 600 random cases: INN read every Go dump and Go read every INN dump. On well-formed Paths the counter matched INN `-p` in every case (sites, links, article total). The reports differ in exactly two INN quirks; a variant that mimics both matched INN in all 600 cases. **A:** ninpaths prints a `<site> H ` line with no relays when all of a site's links above the threshold go to our own site; Go prints nothing. **B:** ninpaths' report loop stops at `i < HASH_TBL - 1`, so a site in hash bucket 65535 (about 1 name in 65,536) is never reported; Go reports it. Neither does harm (notes); left unchanged. The mimic diff is +10/-6 lines in format.go if the lead wants byte identity. |
| the plan's "golden test against a dump/report pair produced by the real ninpaths" | **Missing** in the Codex tree; its INN check ran outside the repository. Added: 6a8d2d67 internal/inpaths/golden_test.go plus testdata from ninpaths.c built on CT 100. |
| vet, build and the race suite pass | Verified on the port and on the head 6a8d2d67 (full tests.yml list); see "Runs". |
| builds for 386 | Verified: `GOARCH=386 go build ./internal/inpaths/ ./cmd/sendinpaths/` passes on 6a8d2d67. |
| scores and review rounds | Not checked: process history, not code. |

## New against testing-001

| Item | Kind | What was done |
|---|---|---|
| `-pure-transit` records no Path statistics; web posts are not counted | Gap; it was silent (an empty dump directory) | 3d815711: docs/inpaths.md and the flag help say so. Counting at transitRelay.Accept would be about 6 lines in the transit hot path: left for the lead. |
| a Path hop with an inner blank (or non-ASCII, or over 127 bytes) drops the whole article | Note | INN counts the hops before such a hop and the article; Go counts neither. Only the article total differs, in rare cases. |
| nothing deletes dumps; a 5-minute cron fetcher writes about 288 files a day | Note | The docs say to remove them by your own retention. The queued send slice should delete like INN's keep-days. |

## Open for the lead

1. **Flag or admin setting.** `-inpaths` is a CLI flag. The plan says "flags (`-inpaths`,
   default from config)" with a config key `InpathsEnabled`. The user said on 2026-12-12 that
   operator settings belong in the DB and the web admin, not in new flags (memory note; the
   pure-transit flags are the named exception). The DB key and admin field belong to the
   queued web-settings slice and are not done here.
2. **Size.** The port is +1,941/-7 lines: 1,097 Go code, 802 tests, 42 docs/CI. New code:
   counter 125, format 495, recorder 209, sendinpaths 194. Defensive parts that could go
   (about 80 lines): the sameDump and size re-checks in sendinpaths readDump, the 3.0 dump
   reader, and the report count-overflow guard.
3. CLAUDE.md's race test list lacks ./internal/inpaths/... and ./cmd/sendinpaths/... (the
   lead's file).
4. INN quirks A and B: keep (notes) or mimic for byte identity.
5. Count pure-transit articles at transitRelay.Accept (about 6 lines), or keep the documented gap.

## Runs

All on CT 100 (feed-us-oh), user matrix, Go 1.27.5, GOMAXPROCS=16, `-p 8`. Logs and scripts:
reports/codex-inpaths/ in this worktree (git-ignored).

| Tree | What | Result |
|---|---|---|
| port 54325c64 | gofmt, `go vet ./...`, `go build ./...`, `go test -race` of inpaths, sendinpaths, database, models, processor, nntp-server, nntp-fetcher | all PASS |
| port + INN ninpaths.c | differential test zz_inn_diff_test.go (not committed): 400 random multi-dump reports, 200 random Path sets | port: 253/400 and 164/200 differ, all explained by quirks A and B; mimic variant: 0 differences |
| port | each Codex fix reverted (mutations.sh) | each regression test FAILS, unmodified PASSES |
| testing-001 310a90be + the new test files | go test | all FAIL (undefined symbols, no package) |
| head 6a8d2d67 | gofmt, `go vet ./...`, `go build ./...`, the full race list of tests.yml (34 patterns, golden test included), `GOARCH=386 go build` of the new packages | all PASS |

## Outcome (2026-12-24)
See codex-inpaths-preview-results.md: merged as 889b7d4a.
