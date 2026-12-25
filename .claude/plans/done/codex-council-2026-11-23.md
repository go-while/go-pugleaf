# Pugleaf council review

> Assigned to Codex, reference only. The original queued plans stay in place.

The initial reviewed integration was the staged tree
`230c3d39030866afc7cd3f9d37a9d01f99714a7b` from
`codex/queued-review-fixes`, based on `testing-001` at
`02f2a29804bbe80fb126f925812ad30c1c9fefb5`.
The expiry-lock review uses `4c551b78fc440f66fa10139939ac485ea1e9ac82`
as its immediate base. Follow-up trees are recorded below.

## Initial expiry lock

Round 0 first pass on the frozen head. Haiku 5.5 scored 4, Sonnet 5.5
scored 6, Luna high scored 8, and Astra low scored 7.
After the cross-check, the scores were 4, 6, 5 and 6 respectively.
This original head had open findings and stopped before a numbered round.

| Priority | Head evidence | Who and conditions | Harm and crash scope | Evidence and verdict |
| --- | --- | --- | --- | --- |
| High | `internal/database/db_batch.go:856-868`, `:2334-2375` | Admin or cron runs live expiry while a group receives enough articles to fill its queue, or to keep the shared queue above the brake's low-water threshold | New article routing can stall for every group in that process. Already routed work for unlocked groups can finish. No crash. | Confirmed by reading. Fix before accepting the live lock. |
| High | `internal/database/db_batch.go:906-911`, `internal/processor/processor.go:412-446`, `internal/nntp/nntp-cmd-posting.go:427-438` | A peer sends articles to the expiring group and an operator restarts the server while expiry still holds the lock at the end of shutdown grace | Graceful shutdown can discard already acknowledged feed articles. POST can also acknowledge after its commit wait times out. No crash. | Confirmed by reading. Fix before accepting the live lock. |

The lock covers the catalog recount and the writer's catalog increment. The
original defect can leave incorrect counts. The introduction of acknowledged
article loss is more serious. Review of this head is at Round 0 with both
intake findings open.

The fetcher skips a locked group for that invocation and preserves its cursor
(`cmd/nntp-fetcher/main.go:593-601`). Overlapping schedules can repeatedly defer
the group. No lost progress was established. Revisit this behavior with the
intake design since the original request specified waiting.

The initially reported root-owned directory scenario was refuted.
`OpenDatabase` refuses Unix effective UIDs below 1000 before expiry reaches
any lock code (`internal/database/db_init.go:139-163`). Different ordinary
service users can still create lock files with incompatible permissions.
Document the shared writability requirement if this deployment is supported.

The two-commit crash window and operational use of `-trim-history` remain
outside the lock correction. Unix file modes and the cross-process queue
findings above were assessed from the frozen source.

## Expiry admission correction

The user chose temporary retries for peers. The staged correction is
`63b489b717d293d61afee81ef5aae0018bc09493`.
It reserves destination groups before acknowledging an article. Already
admitted writes keep their shared group reservations through catalog
updates, so they can drain after expiry acquires intent. A crosspost
that cannot reserve all its eligible groups releases any partial reservations.

IHAVE uses the existing temporary reply `436`. TAKETHIS uses `400` and
closes the session, so the peer can reconnect and retry. The fetcher
revisits deferred groups in the same run and preserves the selected range
or date when expiry interrupts an active download. A date scan commits
progress only after the download, without writing a provisional cursor.
Web posts reserve their destinations before charging or queueing, and
transfer the reservations to the group copies.

The before-and-after feed test received `235` and `239` on the prior
head while expiry held the group lock. It received the expected retry
replies on the corrected head under the race detector. A separate group
committed while the lock was held, and the original articles committed
after unlock. Focused database, processor and web checks and the full
expiry and fetcher command suites also passed under the race detector.
Repository-wide vet and build passed on this exact tree on the Rocky 9.4
fallback host. An earlier Ubuntu guest killed the Go compiler while it
compiled the Redis dependency for vet.

Bulk imports are a separate operational case. An mbox import targeting an
expiring group can report a temporary failure and leave the input eligible
for a rerun after expiry. The review found no loss on that path. The lock
documentation covers shared access by different service users.

Round 0 on the correction had completed reviews from Astra, Luna and Sonnet.
They found no remaining blocker. The initial scores were 9, 8 and 8.
Astra and Luna cross-checked at 9. Sonnet confirmed the operational
importer change, refuted the root-owned-lock trigger and found no normal
reservation leak. Haiku timed out twice. A supplemental Opus run also
timed out. Council approval remains pending.

## Fetch retry accounting

The fetcher scope review found that a local article lookup failure consumed
an ARTICLE retry (`internal/processor/fetch_retry.go:39-49`, `:65-68`).
Repeated failures can park the retry while the forward cursor has already
passed that article. The patch in the Codex worktree now leaves the retry due
when the local lookup fails. Provider retry limits still apply to provider
failures. An isolated regression test checks that the local failure leaves
both the cursor and the retry attempt count intact.

The verified follow-up tree is `697c0d8fdb80e61e6a1f55baa9c79c4132ba0757`.
The four reviewers cross-checked the isolated patch. A hypothetical
single-key corruption was not established in normal operation. Existing
accounting for commit-wait and other storage errors remains a separate issue.
The regression checks the pre-fetch lookup. Both lookup sites use the same
error classification.

Council r1 for the isolated lookup fix: GPT-6.1 Sol 9, Claude Opus 5.5 8.
Both reported no demonstrated new defect. The scores leave council approval
pending.

## Verification

The same cross-process expiry test failed on the pre-lock tree because expiry
proceeded while a writer held the shared lock. It passed on the locked tree.
This establishes the original exclusion fix and leaves the two new intake
findings open.

The same fetcher retry regression failed on `230c3d3` and passed on the
follow-up tree under the race detector. The existing interrupted-ARTICLE
retry test passed with it. Both comparisons used Go 1.27.4 and scratch data
as `matrix` on leased Ubuntu guests in the mbox-mo1 pool.
Repository-wide vet and build passed on `697c0d8` after lowering the
compiler memory target to fit the guest.

## Integration screening

Each scope below had one initial read-only review on the pre-lock tree.
The diffs are path-scoped review material. Separate council rounds are still
required for those changes.

| Scope | First reviewer | Result |
| --- | --- | --- |
| Fetcher | Astra, 8 | Confirmed retry-accounting defect. A follow-up patch was prepared and reviewed separately. |
| Transfer | Astra, 8 | No demonstrated defect. Checkpoint safety addresses permanent replication gaps. The worker rewrite carries moderate regression risk. |
| History | Luna, 7 | The queued plan deliberately chose process exit on failed history writer setup in place of silently dropping operations. Treat this as the recorded availability tradeoff. |
| mbox importer | Luna, 8 | No newly introduced defect. The pre-existing A-news path can flush a partial article on a file read error (`cmd/mbox-importer/anews.go:235-237`). The changed README describes retry eligibility and makes no A-news discard guarantee. |
| NNTP peer policy | Luna, 8 | No demonstrated defect. |
| Expiry catalog | Astra, 7 | The no-op repair adds a catalog-write race to groups whose expiry deletes nothing. The later lock closes the race, with the intake defects tracked above. |
| Migration ledger | Astra, 8 | No demonstrated defect. |
| Recovery and threading | Astra, 8 | No demonstrated defect. |
| Web posts | Luna, 8 | No demonstrated defect in the scoped review. |
| Web authentication | Astra, 9 | No demonstrated defect. |
| Web administration | Luna, 9 | No demonstrated defect. |
| Web reads and AI | Luna, 8 | No demonstrated defect. |
| Command exit behavior | Astra, 8 | No demonstrated defect. |
| Shared paths | Luna, 7 | A failed fallback queue insertion can leave a locally stored post without fallback delivery. The base already logs and swallows this insertion error (`internal/processor/PostQueue.go:127-132` at `02f2a29`). Track the existing delivery gap alongside the separate-commit behavior in the patch results. |

## Review evidence

The private run directory contains the frozen diffs, first-pass reviews,
cross-checks and job-queue verification logs.

[/claude/projects/go-pugleaf/codex-council-2026-11-23-PupDWv](/claude/projects/go-pugleaf/codex-council-2026-11-23-PupDWv)

## Outcome (audit 2026-12-22)
Obsolete: replaced by codex/expire-news-accounting (ea88b7fc), the fetcher council fixes (ffc35907) and 109109fa (A-news). One live item moves to the patch-results plan: PostQueue.go:139-146 swallows an insert error.
