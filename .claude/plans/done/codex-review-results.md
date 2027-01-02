# Codex implementation results

> Reference for the Claude review. The six assigned plans are still in this directory.

The six plans are implemented in local commit `6334167f1e9741e224e9d9d301621ba3fac1a1c1`
on `codex/queued-review-fixes`, based on `testing-001` at
`02f2a29804bbe80fb126f925812ad30c1c9fefb5`. Review the commit from any checkout.

```sh
git -C /claude/trees/go-pugleaf/codex-queued-review-fixes show 6334167f1e9741e224e9d9d301621ba3fac1a1c1
```

## Implemented plans

| Plan | Changes |
| --- | --- |
| `history-safety.md` | `history-rebuild -trim` requires an existing catalog and a readable, nonempty group database directory. SQLite opens the catalog without create permission. An empty catalog aborts before history opens. Permission and I/O errors on group files do not classify their locations as stale. A history writer that cannot acquire a writer or start a transaction now fails the process, consistent with the existing fail-stop policy. |
| `importer-input-integrity.md` | A non-EOF body read error prevents storage. The tracker records early parser stops and unread remainders as failed so a repaired input can be retried. A top-level body read error contributes to the existing article error exit status. Damage to a nested spool file stays a single file error. |
| `transfer-checkpoint.md` | A failed Redis CHECK pipeline treats its batch as uncached. The message-ID producer closes on every exit, observes cancellation and checks row iteration errors. The transfer waits for the scan and worker responses before checkpointing. It rechecks a cached zero against the group database and skips progress writes for dry runs. |
| `web-small-fixes.md` | Create-user checkboxes accept the actual form values and the previous `on` values. Default search renders group matches, including catalog rows with unset article counters. Shutdown seals web posting intake, then drains and joins the post worker before processor and database teardown. |
| `fetcher-progress-followups.md` | Temporary ARTICLE failures and the forward cursor are written in a single SQLite transaction in the fetcher progress DB. A later run handles up to 16 due IDs per group, including groups whose forward cursor is caught up. A failed retry backs off and parks after three failed retries. The parked row and last error stay in `fetch_retries`. Explicit empty XHDR replies advance inside the provider's current bounds. The cursor stays put for incomplete replies and empty replies with ambiguous bounds. If a provider exhausts the continuation budget with complete capped replies, the fetcher checkpoints the covered prefix. |
| `tools-exit-status.md` | Recovery reports scan errors as errors. Reference repair uses the shared thread and cache rebuild. Combined expiry dry runs count surviving articles before applying limits. Merging descriptions requires a readable source and replaces the output atomically. Flat-file import exits nonzero after errors. Analysis includes the full UTC end date. TCP-to-Tor writes and reloads bracketed IPv6 listeners. The post audit reports access errors separately from missing files. |

## Verification

Checks run on the job queue's AlmaLinux test container `10.10.11.102` as
`matrix` with Go 1.27.4. Commands used an archive of the branch plus the implementation
diff and scratch databases.

- `gofmt -l`, `git diff HEAD --check`, `go vet ./...`, and `go build ./...` passed.
- The trim control kept a valid history entry. With the catalog moved aside, trim exited
  1, left the entry intact, and did not create a catalog.
- A truncated gzip stored zero articles and exited 1. The repaired input stored all
  403,999 body bytes. The repaired long-line fixture stored all three articles.
- A corrupt group caused `recover-db` to exit 1. Reference repair left one cached thread
  with two messages. Forced and dry-run retention agreed on one age deletion and zero
  count deletions.
- An empty description merge preserved the existing output and exited 1. A write failure
  in `import-flat-files` exited 1. The inaccessible post audit returned 2.
- The focused race checks for atomic fetch retry recording and inclusive analyze dates passed.

The race detector passed in all 33 packages with tests across the repository-wide run
and final reruns. The initial broad run exposed two compatibility problems in the patch.
The full importer rerun passed after keeping a damaged nested mbox at one file error
and discarding the partial article. The full web rerun passed after handling NULL
catalog counters in search. The database search tests and the full processor package
also passed on recheck. Focused tests covered Redis fallback, producer channel closure,
fatal history writer failure, posting queue drain, account flags, and IPv6 config
round-tripping.

## Follow-up verification

The full transfer, processor and NNTP package suites passed under the race detector
on the job queue's Arch Linux test container `10.10.11.106` as `matrix` with Go 1.27.4.
Vet passed for those packages. Build checks passed for `nntp-transfer` and `nntp-fetcher`.

- A provider that capped XHDR at one record per reply exhausted the continuation
  budget at article 17. The next run started at article 18 and the two runs stored
  all 20 articles exactly once. The cut-off and empty-range controls also passed.
- A populated group with a stale zero catalog count still transferred its article and
  checkpointed after a successful worker response. A late scan error and a failed
  worker response each left the group eligible for rerun. The empty-group dry run
  left the progress database untouched.
- A scratch Redis 8.0.2 smoke test used a real Unix-socket server and the transfer
  worker fixture. The first batch hit the cache. After Redis stopped, the next batch
  reached the worker and a successful response allowed the group to checkpoint.

## Review scope

The four findings listed as issue-only in the triage fall outside these six plans.
The fetch retry state lives in the progress database. History routing and on-disk hashdb
format follow the existing scheme. The retry table starts recording failures on upgrade.
Historical fetch gaps, previously truncated articles and previously saved transfer
checkpoints were outside this verification.
