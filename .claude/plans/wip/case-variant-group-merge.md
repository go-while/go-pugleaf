# Plan: merge case-variant newsgroups (after all imports are done)

## Context
The user (2026-12-09): "we allow uppercase groups for the old importers/articles but we should merge them later.
when everything is imported." So: no change to the importers, fetcher or intake now; mixed-case group names keep
being created as written in Newsgroups:. This plan runs only after the arc1-ca imports (archive.org mbox import,
backup imports) are finished, on the user's word.

State on arc1-ca 2026-12-09 (read-only count): 145,101 groups, 145,059 distinct lower(name); 41 lowercase names have
2-3 spellings (42 extra groups, 205 articles in them, max 76: NET.general). In every pair the lowercase group exists
and holds as many or more articles (near-ties: net.v7bugs 26 / NET.v7bugs 22; 1/1 for alt.binaries.mac.games and
net.v7-bugs). 33 other mixed-case names have no twin (digitalmars.D 340k, D.gnu, gmane.comp.gnome.apps.Eog): keep.

## Design (to confirm when it is due)
- Home: cmd/recover-db, new mode -merge-case-variants (recover-db already does per-group DB maintenance, -group
  selection, -rebuild-threads, and its write modes need -force + an explicit -data; without -force: dry run).
  Reuse the copy core of the backup importer (plan pugleaf-backup-import: read a group DB, batched dupe check
  against the target, store missing articles), moved to a shared package if needed.
- Dry run by default: list every lowercase name with >1 spelling, the
  target (the lowercase spelling if it exists, else the spelling with the most articles), counts.
- Merge: copy each variant's articles into the target group DB through the normal store path, skipping message-ids
  already there (batched lookup), keep original headers; then threads for the target (recover-db -rebuild-threads),
  then delete the variant's newsgroups row, section links and its group DB (backup the variant DBs first).
- History index: message-id -> group mapping of moved articles updated or rebuilt (check the v3 history design).
- Then decide whether intake/importers should file into an existing case-twin from then on.

## Checks
Full test list on a test host; tests for target choice, dedupe, re-run idempotent, dry-run writes nothing.
