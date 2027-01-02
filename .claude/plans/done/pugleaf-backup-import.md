# Plan: import a go-pugleaf data backup (rocksolid-us-2025-09-03) into the installed pugleaf

## Context
The user (2026-12-09): arc1-ca:/tank0/go-pugleaf/bak/rocksolid-us-2025-09-03 is being rsynced from
an old instance (rsync still running at plan time). Write an importer that checks which articles of the backup's
DBs are missing in the installed pugleaf and imports them. Needs the no-threading and no-history flags.

Backup layout (shallow look, 2026-12-09): an older go-pugleaf data folder:
- cfg/pugleaf.sq3 (+ -wal/-shm: open read-only and let SQLite apply the WAL on a COPY, never on the backup),
- db/<md5(group)>/<group_with_underscores>.db, 660 group DBs (e.g. db/0051ae.../comp_compilers.db),
- active.db, progress.db (dir), history/ (empty). Files owned by uid 1051, mode 0700.
The schema is from an older go-pugleaf (2025-09): check its migrations (schema_migrations or similar) against
internal/database/migrations/ and read only the columns needed (message_id + the stored article: headers/body or
the raw article columns of that version); do not migrate the backup in place.
Installed pugleaf on arc1-ca: /tank0/go-pugleaf (data dir there; services pugleaf-web, pugleaf-nntp, and the
mbox-importer in screen 'pugleaf-import' may be running and writing the same group DBs).

## Design
New tool cmd/pugleaf-import-backup (name may differ; follow the cmd/ conventions, build script build_*.sh like the
others, README):
- -backup <dir> (the old data folder; opened strictly read-only: SQLite `mode=ro` + `immutable=1` only if safe, or
  copy each group DB to a temp dir first when a -wal is present; never write into the backup tree).
- -data <dir> (the installed pugleaf data dir; default ./data like every tool, docs say pass it explicitly).
- -check (dry run): per backup group: articles in backup, missing in the installed group DB, group missing in the
  installed main DB; totals; writes nothing. Missing ids found with the batched
  GroupDB.LookupMsgIdsInArticlesDB (chunks of -max-batch, default 1000), never one SELECT per id.
- import mode: stores the missing articles through the same processor path the other importers use (as
  mbox-importer does), with -no-threading (articles stored without threads; recover-db -rebuild-threads later) and
  -history=false / -no-history (no history index use or writes). Both flags must exist; say in the help and README
  which combination is the intended one for this backup (both on).
- Groups not in the installed main DB: skipped and listed by default; -create-missing-groups creates them (status
  "y", active as the importer's convention; check what mbox-importer/rslight do).
- -groups <glob/list> to limit, -parallel N groups at once (default 1: arc1-ca is HDD-bound), progress lines with
  the [BACKUP-IMPORT] prefix, resumable (re-running skips what is stored: the dedupe IS the resume), clean stop on
  SIGINT/SIGTERM (finish the current batch, close DBs).
- Article data: keep the original Message-ID, Date, headers and body bytes; Xref/Path handling as the processor
  does for imports; articles that fail to parse are counted and logged (message-id + group), never abort the run.
- Safety alongside running services: WAL + the Retryable* helpers; never truncate or rewrite existing rows; never
  touch progress (fetch progress) tables of the installed instance.

## Waves
- Wave 1 (one slice `backup-import`): the new cmd, its tests (fixtures: a small old-schema group DB built in the test
  from the backup's real schema statements, plus the current schema), README, build script.

## Checks
gofmt, go vet ./..., go build ./..., full go test -race list (add ./cmd/<new tool>/... to the list in CLAUDE.md and
.github/workflows/tests.yml), on test hosts only. Tests: check mode counts; import stores only missing ones; re-run
stores nothing; -no-threading leaves no thread rows; -history=false writes no history; read-only backup is
unchanged (checksum before/after); a parse failure is counted, not fatal; missing group skipped vs created.

## End-to-end (test host, scratch data only)
Copy a FEW small group DBs + cfg/pugleaf.sq3 of the backup from arc1-ca to a test host (read-only scp, files under
a few hundred MB, no tree walks on arc1-ca), build a scratch installed data dir (-data ./data-test-backupimport)
with some of the same articles already present, run -check, then import, then -check again (0 missing).
The real run on arc1-ca is the user's decision after this (arc1-ca actions are per event).

## Outcome (audit 2026-12-22)
Done: backup-importer reworked as a plain database copy (58560003). The rocksolid import itself is an operator run, not a code task.
