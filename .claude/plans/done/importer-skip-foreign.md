# Plan: mbox-importer skips foreign articles in one-group inputs

## Context
User, 2026-11-28 ("it should not process cross posts when importing from mbox ... yes"). On arc1-ca the importer, while
reading /tank0/archive.org/usenet-alt.global-warming/alt.global-warming.20141010.mbox.gz, commits batches for
de.rec.fotografie and alt.sports.soccer.manchester.united. Checked: those articles are inside the alt.global-warming
file (zgrep: <31j1i1F3can30U1@individual.net> at line 25145115) but list only their own group
(Newsgroups: de.rec.fotografie). archive.org's Giganews dumps sometimes hold foreign articles. targetGroup
(cmd/mbox-importer/article.go:503) files an article that does not list the input's group by rule 4 (first group of
Newsgroups), so each foreign article becomes a one-article batch in another group (each a separate SQLite commit on the
HDD pool, 0.5-1.5 s), and 99.7% of them are already present from their own group's file.
Bulk mode itself never multi-files (internal/processor/threading.go:153 files into legacyNewsgroup only); the fetcher
always files into the fetched group. Only the importer's rule 4 is involved.

## Design
- New flag `-foreign` with values `skip` (default) and `file` (today's behaviour: rule 4).
- With `skip`: when an input names a group (opts.sourceGroup from the file name, incl. archive date/count suffixes) or a
  hierarchy (a hierarchy-named file such as free.pt.mbox.7z) and the article lists neither that group nor (for a
  hierarchy name) any group below it, the article is skipped with a new skip reason `foreign` (counted in skipped and in
  skipped_detail like the other reasons; summary/progress lines show it). Spool/disc/.tar.gz directory groups (rule 2):
  an article file whose directory group is not listed falls back to rule 3/4 as today unless the input itself names a
  group — keep spools unchanged except where a file-name group exists (say exactly what you chose and why).
- -group / -group-from-name (rule 1) unchanged (they force the group).
- Inputs without a group in the name (rule 4 only) unchanged.
- Dry run counts foreign skips the same way. README "Target group" section and flag table updated.
- No change to the processor, the fetcher, or the database.

## Waves
### Wave 1
- slice `skip-foreign`: owned cmd/mbox-importer/article.go (targetGroup + skip reason), cmd/mbox-importer/main.go (flag),
  cmd/mbox-importer/import.go / spool.go only where the skip reason is counted/plumbed, cmd/mbox-importer/README.md,
  tests in cmd/mbox-importer. Tests: one-group mbox with a foreign article -> skipped (reason foreign), own and
  crossposted-including-own articles stored in the own group; -foreign file -> old behaviour; hierarchy-named file;
  -group forces; input without group name unchanged; dry-run counts; a test failing on the base.

## Checks (test hosts only, guard G1)
gofmt -l cmd/mbox-importer; go vet ./...; go build ./...; go test -race -count=1 ./cmd/mbox-importer/...

## End-to-end
Test VM: mbox-importer -data ./data-test-foreign on a generated alt.test.20141010.mbox.gz with 3 own, 1 crossposted
(alt.test,comp.x) and 2 foreign (de.foo only) articles: stored 4 in alt.test, skipped 2 foreign, no de.foo group created;
with -foreign file: de.foo gets 2.

Review council applies (cmd/mbox-importer parsers).

## Outcome (2026-11-28)
- Worktree /claude/trees/go-pugleaf/agent-a698d83b53cf0e46e, branch worktree-agent-a698d83b53cf0e46e: 17a9eb0 (feature),
  99d99ef (all-foreign fails), 3a91246 + f454b32 (routed/own counting, spool names only for mbox files), fdd2bb2 (unread
  messages block the failure). Merged into testing-001.
- Review: round 0 Haiku 7 / Sonnet 7 / Luna 9 / Astra 8; council r1 Sol 7 / Sonnet 7; r2 Sonnet 8 / Sol 8; check 9.
  Reports: /claude/projects/go-pugleaf/council-foreign-2026-11-28/. Two classifier warnings on the implementer runs were
  checked: only cmd/mbox-importer changed; host actions were own dirs and two mistaken Alpine locks (released).
- Issue list (low): an all-foreign failure is re-read on every -follow scan; foreign skips not logged per message-id;
  invalid first group counted as foreign not bad-group; groupOfSource keeps the file-name case; hierarchy rule files a
  subgroup article from a group file (document); tracking reason names only all-foreign when an unrelated input error
  coexists.
