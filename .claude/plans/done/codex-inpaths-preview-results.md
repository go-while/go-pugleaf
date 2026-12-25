# Inpaths counting and report preview

> Assigned to Codex, reference only.

Branch `codex/inpaths-preview` in
`/claude/trees/go-pugleaf/codex-inpaths-preview` starts from `testing-001` at
`02f2a29804bbe80fb126f925812ad30c1c9fefb5`. The feature plan stays queued for
the SMTP delivery, web settings and NoCeM slices.

## Implemented behavior

- `nntp-server -inpaths` and `nntp-fetcher -inpaths` count Path records
  after article commit. Collection defaults to off.
- A shared crosspost records its first committed copy. Fetcher copies reused
  from local storage are excluded. Independently processed bulk crossposts
  use a rolling cache of 262,144 Message-IDs per process. A late copy after
  eviction or restart may count again. The fetcher's current download loop
  uses bulk processing for live fetches, including the normal fetch mode
  described in the older plan.
- Each process publishes nonempty ninpaths 3.1.1 files under
  `<data>/logs/path` at UTC rollover and at shutdown. Long write outages can
  combine several days in a bucket. The collector bounds site, relation and
  crosspost ID memory.
- `sendinpaths -n -data <root> -host <pathhost>` previews the last 24 hours
  of dumps by modification time. `-r` sets the window. It merges one dump
  at a time and validates the inputs before writing a report. Directory symlinks configured by the
  operator work for collection and preview. Symlinked dump entries are ignored.
  The operator supplies the report's Path identity explicitly for this slice.
  Build the preview from source with `go build ./cmd/sendinpaths`.

## Review corrections

The original frozen tree was `1661d50a94ac2c1bd181e5f82bb5ac1fd49699b0`.
Round 0 first-pass scores were Haiku 6, Sonnet 8, Luna 8 and Astra 8.

| Priority | Finding | Correction |
| --- | --- | --- |
| Medium | Independently downloaded crossposts could count twice when local reuse was disabled or missed. | Pass the Message-ID for bulk crossposts to the recorder and deduplicate with a bounded per-process cache. |
| Low | Preview refused a symlinked log directory that the recorder could use. A missing log directory produced a different result from an empty one. | Resolve the configured log directory for both tools. Give an empty preview for an existing data root with no log directory, and validate the Path identity before loading files. |
| Low | An older pending dump that failed publication on shutdown prevented the active bucket from being attempted. | Attempt the active bucket separately and report any errors from both publications. |
| Medium | The first deduplication fix stopped counting new bulk crossposts once the ID cache filled. | Evict IDs in arrival order. New crossposts keep counting and recent copies still deduplicate. |
| Low | The new packages had a race gate in the branch-test workflow only. | Run the collector and preview package race tests in the release test job too. |
| Medium | Folding whitespace could truncate a valid Path and drop relay counts. | Trim unfolded whitespace at hop boundaries and exercise a folded Path through IHAVE. |
| Low | With an external NNTP server configured, the new test touched the in-process database before its skip guard. | Run the existing skip guard before setting up the recorder or its cleanup. |
| Medium | A week of dumps from ordinary scheduled fetches could exceed the preview's limit on dump files or repeated graph records. | Merge each checked dump in order, keep distinct-graph and byte limits, increase the file limit and test a week at five-minute intervals. |

The latest staged tree is `2dbaa78b72c452add47a6f415808dd723d8e36c8`.
Round 0 cross-check scores on `c6f58991` were Haiku 7, Sonnet 9, Luna 9
and Astra 9. Council r1 on `f5888474` scored Opus 8 and Sol 8 and found
the folded Path, test guard and scheduled preview issues. Council r2 on
`44e18630` scored Sonnet 8 and Sol 9. Both confirmed the first two fixes.
The supplemental council r2 on `c46410d4` scored Sonnet 8 and Sol 9.
Both confirmed the streaming correction and identified the missing
aggregate-record regression, now included in the staged tree. The council
scores remain below the 9.5 acceptance target.

A persistent write error at shutdown can leave a bucket unpublished.
Both binaries log the error and the docs describe the shutdown limit.

## Branch assessment

- Severity is medium for the telemetry defects. The defects affect the
  accuracy or availability of opt-in Path reports.
- Introduced runtime risk is low with collection off. When enabled, bounded
  memory, per-process deduplication and disk publication affect only the
  quality and availability of the report.
- Review scope is one feature slice with a new format implementation and
  preview command. Runtime changes outside that package are limited to
  connection and fetcher startup and shutdown, article metadata and a
  database commit observer.

## Verification

- `1661d50a` failed the independently downloaded crosspost regression with
  two counts for the same ID. The corrected collector passed it.
- `a9305783` failed the final active-bucket flush, linked log directory
  and missing log directory regression controls. `c6f58991` passed
  those controls and the INN interoperability check on a leased Ubuntu
  guest on mbox-mo1, using Go 1.27.4 as `matrix`. Race checks passed for
  the collector, preview, database and processor cases and the full
  server and fetcher command packages. `go vet ./...` and
  `go build ./...` passed on that tree.
- Native INN 2.7.2 `ninpaths` accepted a Go recorder dump and rendered
  the same report. The Go preview matched the native report byte for
  byte for an INN-generated dump fixture.
- The limit, folding and external-test-mode controls reproduced their
  respective failures on the previous trees. On `44e18630`, the
  collector and preview passed their race suites. The external-server
  mode skipped the in-process test, and an in-process IHAVE with a
  folded Path preserved the expected relay link in the dump.
- One full-suite attempt on an Ubuntu guest ran out of memory while
  compiling and later ran out of space on its temporary filesystem.
  The successful follow-up used serial compilation and a scratch directory on
  the guest disk.
- The scheduled-fetch test triggered the old 1,024-file limit. A separate
  test stayed below that file limit and triggered the old one-million-record
  cap using repeated sites and links. Both regressions pass as part of the
  collector and preview race suites on the staged tree.
- The staged preview builds for Linux amd64 and 386. It also produced a
  byte-identical report to native INN 2.7.2 using two INN-generated dumps
  read in the same order.
- On the staged tree, repository-wide `go vet ./...` and
  `go build ./...` passed on the leased Ubuntu guest. The full race test
  package list from `.github/workflows/tests.yml` also passed.
  [Exact-tree run log](/claude/projects/go-pugleaf/codex-inpaths-2026-11-23-GWUjiT/ci-exact.log)

[Verification logs and reviewer reports](/claude/projects/go-pugleaf/codex-inpaths-2026-11-23-GWUjiT)

## Outcome (2026-12-24)
Verdict in codex-inpaths-preview-results.verdict.md. Ported and merged into testing-001 as 889b7d4a (inpaths-setting):
INN-style inpaths statistics (admin setting or -inpaths) and the cmd/sendinpaths preview. The rest of the feature plan
(NoCeM) stays in queued/peering-stats-inpaths-nocem.md. Review: /claude/projects/go-pugleaf/reviews/inpaths-setting-merged3-2026-12-24/.
