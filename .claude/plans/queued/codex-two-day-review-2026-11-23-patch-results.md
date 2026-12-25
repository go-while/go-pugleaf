# Pugleaf audit patch results

> Assigned to Codex, reference only. The original audit and plans remain available for Claude.

The expiry sections below describe the first implementation. The
[council follow-up](codex-council-2026-11-23.md) records the later admission
change, temporary peer replies and same-run fetcher retries.

Changes are in the isolated `codex/queued-review-fixes` worktree at
`/claude/trees/go-pugleaf/codex-queued-review-fixes`, starting from `6334167`
over `testing-001` at `02f2a29`. The initial verified staged snapshot is
`4c551b78fc440f66fa10139939ac485ea1e9ac82`.

## Correctness

| Area | Behavior |
| --- | --- |
| Transfer | Each connection settles admitted batches once, including replies already in flight. Partial writes preserve the terminal error until worker handlers have joined. A terminal error cancels blocked submissions. Interrupted work leaves the group eligible for the next invocation. Hard group errors reach the exit status. Normal peer deferrals retain retry semantics. |
| Fetch cursor | A failed local article lookup holds the range cursor. After local storage recovers, the same range can be fetched. |
| History | A rebuild marks a contiguous prefix only after the writer commits it. Old progress markers are replayed because they do not establish durability. Validation opens existing databases read-only. The existing hashdb layout is used. |
| Recovery | Derived thread state and reply counts commit in one group transaction. Recovery propagates failed work. Normal number gaps are informational and bounded in memory. Reorder includes undated articles and publishes only a complete export. An existing export is refused. |
| Expiry | A live pass waits for the group's writers, then locks that group through scanning, deletion and catalog reconciliation. Article batches hold the shared lock until their catalog updates finish. A live pass reconciles committed deletes even after a later batch fails. A no-op retry can repair stale catalog values. A failed catalog update affects exit status. |
| Web | Failed section moves preserve the old assignment. New groups default to status `y`. Web posts check global and group size limits against full wire size before reservation. Fallback uses a newly committed copy and can find another active copy if the original source becomes inactive. API pagination returns consistent page metadata. |
| Supporting tools | Thread activity repair returns failed reads or writes. TCP-to-Tor preserves a valid file whose final line lacks a newline. Migration transactions claim the ledger entry before executing DDL. |

## Additional fixes and hardening

- Established NNTP peers refresh the same peer identity against the cached policy. Changes to credential or address scope can revoke feed access. Existing DNS grace applies and established sessions share bounded in-flight lookups.
- Transfer supports bounded SOCKS4 and SOCKS4a negotiation, chunks SQLite ID lookups, captures all debug batches, and validates named TAKETHIS replies.
- Web logout and renewal match the session token, maintenance logs use a snapshot, and AI model post keys are visibly immutable.
- One-time credential pages use `Cache-Control: no-store`. AI chats have history and outbound request byte limits. The additive `ReverseProxyAddr=off` value disables forwarded header trust.

## Verification

### Initial audit

The initial checks used an archive of the initial staged tree with Go 1.27.4.
They ran as `matrix` on the job-queue test hosts.

| Check | Result |
| --- | --- |
| Repository-wide `go vet ./...` and `go build ./...` | Passed |
| Full command suites | Recovery, expiry, history-rebuild, thread activity repair and TCP-to-Tor passed |
| History and SQLite | Full history suite and focused migration, sparse consistency and thread-rebuild regression checks passed |
| Race detector | Full transfer and post-manager suites passed. Focused web, NNTP, processor and NNTP-server regressions passed. |

The integrated rerun corrected a pagination guard type mismatch and a duplicate seed
row in the rollback fixture. A superseded VM run briefly overlapped the two final jobs.
It was stopped, and the test leases were released after completion.

### Expiry lock

The final staged snapshot is `230c3d39030866afc7cd3f9d37a9d01f99714a7b`.
The expiry and fetcher command suites and the focused database batch regressions
passed under the race detector using Go 1.27.4 as `matrix` on Debian 13.
The cross-process expiry test covered dry-run access during a write, SIGTERM
while expiry waits, and reconciliation after the writer releases the lock.
The batch tests covered the lock after group commit and before catalog update,
progress for a second group with queued work, and database shutdown grace.
The Windows and macOS lock backends passed cross-compilation.

## Remaining behavior decisions

The expiry lock coordinates updated binaries using the same data directory and
service account, or common write permissions on the lock files. A fetcher that
finds a group locked skips it for the rest of that invocation and leaves its
cursor in place. Already queued batches resume when expiry releases the lock.
If the group's queue fills, the shared divider can pause admission to other
groups until space opens again. Dry runs skip the lock.

The group database and catalog still commit separately. If a process exits
between commits, a later expiry pass for the affected group can reconcile its
catalog values. Cross-process history work with `-trim-history` is still
asynchronous.

New web fallback rows select an actual committed copy. Historical rows retain their recorded source, and the group and catalog commits have separate failure windows. Existing blank group statuses keep their NNTP behavior. The admin can set an explicit status on those groups.

## Status (audit 2026-12-22)
Partly done. Rewrite as codex-audit-leftovers from the current code (the staged worktree base is ~1700 commits old); include PostQueue.go:139-146 insert error from the council plan.
