# Plan: mbox-importer reads .tar.gz news spools by streaming

## Context
User request 2026-11-26 ("Teach the importer to stream"). On arc1-ca, iafetch's DB lists 1,940 `.tar.gz`
files (1.25 TiB compressed) that mbox-importer counts as `unsupported-suffix` today:
- `textusenet-backup_*` (1,914 files, 909 GiB, e.g. textusenet-backup_r/rec.tar.gz 381 GiB, r50.tar.gz,
  textusenet-backup_v/vifa.tar.gz 0.6 MiB),
- `gmane.<hier>.tar.gz.BACKUP.2021-03/gmane.<hier>.tar.gz` (26 files, 344 GiB, gmane.comp 181 GiB,
  gmane.psychology 0.6 MiB).
Both are news spools in the same layout (checked with tar tzvf/xzOf on arc1-ca):
- members `<dir>/<dir>/.../.artN` (one complete article per file, full headers), plus a 64 KiB binary
  `.db` per group directory and directory entries; owner news/news;
- archive order is NOT numeric: `games/advanced-squad-leader/.art10124`, `.art1`, `.art10062`, ...;
- textusenet: the directory path is the full group (`vifa/soc/glbf/.art2`, `Newsgroups: vifa.soc.glbf`);
- gmane: the directory path is the group WITHOUT the leading `gmane.`; the archive's file name gives it:
  `gmane.psychology.tar.gz` holds `psychology/behavior-analysis/.art1` with
  `Newsgroups: gmane.psychology.behavior-analysis`; `gmane.comp.tar.gz` holds `comp/ai/edm/announce/.art1`
  (`gmane.comp.ai.edm.announce`); `gmane.games.tar.gz` holds `games/advanced-squad-leader/...`.
The existing spool reader (cmd/mbox-importer/spool.go, readSpool/spoolWalker over an fs.FS; disc images via
7z, `-spool` dir or .zip) already classifies files by content (article / mbox / A News batch / not an
article) and files articles by rule 2 of README "Target group" (the article file's directory, when the
article lists it), then rule 3 (the input's own group from the file name; a hierarchy name gives the first
listed group below it). It cannot open a .tar.gz (no random access) and `spoolArticleNumber` only treats
all-digit names as numbers, so `.art10` would sort before `.art9`.

## Design (decisions)
1. A `.tar.gz` / `.tgz` input is always a news spool (like a disc image), positional or `-from-iafetch`
   (`iafetchSupported` accepts it). Plain `.tar` too if it costs nothing extra. `inputKind` gets a kind for it;
   a `.tar.gz` is never read as an mbox. Positional inputs are renamed `.done` like disc images; with
   `-from-iafetch` the tracking DB holds the state as for every other input (size/mtime/md5 compare).
2. Streaming, no full unpack: `compress/gzip` + `archive/tar`, one sequential pass. To keep the spool
   walker's per-directory numeric order with bounded resources, collect each directory's member files of the
   current contiguous run in a private directory under `-tmpdir` (or memory under a small cap), and when the
   archive moves to another directory (or ends), walk that directory with the existing walker logic (sorted),
   then delete it. Disk use is bounded by the largest single group directory, not the archive. A directory
   that reappears later in the archive is walked again as its own run (order sorted within each run). Clean up
   the private directory on every path (error, stop signal, panic-free). If a simpler design gives the same
   guarantees (sorted per directory, bounded memory/disk), say why in the report.
3. Sorting: `.artN` counts as article number N in `spoolNameLess`/`spoolArticleNumber` (all-digit names keep
   working as today; disc spools are unchanged).
4. Target group: rule 2 also matches when the archive's file name is a hierarchy prefix: for an input named
   `<prefix>.<top>.tar.gz` whose member path starts with `<top>/`, the directory group is
   `<prefix>.<top>.<rest>` (gmane.psychology + psychology/behavior-analysis -> gmane.psychology.behavior-analysis).
   Otherwise the plain directory group (textusenet). Then rules 3+ as today. Never invent a group the article
   does not list. Document it in README "Target group".
5. Errors: a gzip or tar error (truncated, corrupt) ends the input as an input error (`StoppedEarly`, input
   failed, not done); a member cut short is never stored (readArticleFile already refuses a short read).
   The stop signal is checked between members; a stopped input is "stopped", as for other spools.
   Huge members: -max-article-size applies as for spool files.
6. Logs: the usual spool summary line and progress lines; one line per walked directory run only under -v.
7. Out of scope: Codex's open importer fixes (codex/queued-review-fixes 6334167 touches article.go,
   import.go, track.go; codex/mbox-history-admission fd0eb84 runs on arc1-ca). Touch those files only where
   unavoidable, minimal.

## Waves
### Wave 1
- slice `targz-spool`: owned cmd/mbox-importer/spool.go, disc.go, inputs.go (inputKind only), iasource.go
  (iafetchSupported only), a new cmd/mbox-importer/targz.go, README.md (inputs + spool + target group
  sections), new tests cmd/mbox-importer/targz_test.go (fixtures built in the test with archive/tar+gzip).

## Checks (test host only, via jobq.sh)
gofmt -l cmd/mbox-importer; go vet ./...; go build ./...; go test -race ./cmd/mbox-importer/...
Tests must cover: numeric order (.art9 before .art10, archive order shuffled); gmane naming via file-name
prefix; textusenet naming; .db and directory entries skipped; a directory split into two runs; truncated
gzip -> input failed, no partial article stored; corrupt tar header; stop signal mid-archive -> stopped,
private tmp dir removed; -from-iafetch lists .tar.gz as supported; dry run counts. A test that fails on the
base (testing-001) and passes on the head.

## End-to-end
On a test VM: build with ./build_mbox-importer.sh (or go build), make a small gmane-style and textusenet-style
.tar.gz, run `mbox-importer -data ./data-test-targz -tmpdir ./tmp-targz <file.tar.gz>`, check groups and
article counts in the scratch DB, rerun -> already imported.

Review council applies (cmd/mbox-importer parsers).

## Decision by the user (2026-11-26)
Article order inside a group is not critical for these spools: "does not matter, the overview webview sorts by
date and we can reorder them later". Sorting per directory run (and per chunk under the X2 cap) is enough; no
extra work for a global order.
Later the same day the user simplified it: "this chunks and so you talked about is not needed, just stream them in
as they come out of the tar.gz". Design 2 (runs, sorting, spill file) is dropped: members go to the walker in
archive order, one at a time; no -tmpdir use for .tar.gz.

## Outcome (2026-11-26)
- Worktree /claude/trees/go-pugleaf/agent-a4f50007c21aa7613, branch worktree-agent-a4f50007c21aa7613:
  e217c22 (first design: runs+spill), 0f785e8 (user's redesign: stream in archive order; X1 trailing data, X5 sparse),
  da3dee2 (end-of-archive blocks required), 76b45e4 (sparse stored size from reading; >1 GiB sparse refused),
  d966fd3 + 7a0861e (tests). Merged into testing-001 as e48fd79 (not pushed at merge time).
- Review: round 0 Haiku/Sonnet/Luna/Astra 7 each; council r1 Sol 8 Sonnet 8; r2 Sonnet 9 Sol 8; r3 Sol 9 Sonnet 9;
  extra round Sol 9 Astra 9, nothing found; accepted by the user. Reports: /claude/projects/go-pugleaf/council-targz-2026-11-26/.
- Checks on test hosts at 7a0861e: gofmt clean; go build/vet ./... (10.10.11.107); go test -race ./cmd/mbox-importer/...
  (10.10.30.109, 196 s); base-fails/head-passes for every fixed finding; end-to-end gmane- and textusenet-style archives.
- Issue list (low): misleading "sparse member" message for absurd sizes / unknown GNU.sparse versions; no stop check
  inside one huge member; no resume for a stopped .tar.gz.
- Incident: the implementer's cleanup removed /home/matrix/go and .cache on shared VM 10.10.30.117 (caches only),
  reported to master-pugleaf-0.
