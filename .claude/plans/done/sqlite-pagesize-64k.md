# Plan: SQLite 64 KiB pages, cache in KiB, convert group DBs on load

## Context

The user (2026-11-29): "leave the gmane process running and update page [size] to 64K, and rewrite dbs on load".
arc1-ca: ZFS `tank0/go-pugleaf` recordsize 64K, lz4; all SQLite files use 4 KiB pages in WAL mode. zpool iostat:
265-354 MB/s physical writes (about 90-120 MB/s logical) for a few MB/s of article data. Test on a ZFS file pool
(mbox-mo1 VM 10.10.30.117, recordsize 64K, 300k articles): 4 KiB pages 368 s and 23.2 GiB written, 64 KiB pages
129 s and 12.9 GiB written (2.9x faster, 44% less written; db file 1.2 GB vs 746 MB). INN's ovsqlite recommends
64 KiB pages with 64K recordsize (Jesse). arc1-ca has 109,987 groups (1.15 billion articles; 3,466 groups >= 100k
articles hold 58%); the first import round is done, so new-DB defaults alone would rarely apply: existing group DBs
must be converted, gradually, when a writer opens them.

## Design

1. Page size for new databases: a setting (DBConfig field + flag where the tools already expose DB flags, e.g.
   `-sqlite-page-size`, default 65536; valid: powers of two 4096-65536). Applied with `PRAGMA page_size` before the
   first table is created, for new group DBs, new history shards and a new main DB. Existing files are untouched by
   this part.
2. Cache size in KiB: today group DB connections use `PRAGMA cache_size = 2000` (pages: 8 MB at 4 KiB, 125 MB at
   64 KiB). Switch every place that sets a positive page count (internal/database db_init.go SQLITE_cache_size and
   any other) to a negative KiB value with the same memory as today (e.g. -8000 = 8000 KiB), so the page size does
   not change the memory per connection. Check the history index cache settings (history_config.go,
   -history-cache-mb) for the same issue.
3. Convert on load: flag `-convert-pagesize` (mbox-importer and nntp-fetcher; off by default). When such a process
   opens a group DB for the first time and the file's page size differs from the setting:
   - use a separate, single connection (not the pooled *sql.DB with the WAL connect hook), before the pool opens;
   - `PRAGMA journal_mode=DELETE`; if the result is not "delete" (another process has the file open in WAL mode),
     skip: log once per group per run, open normally, try again on a later open;
   - set `temp_store=FILE` (the normal pragmas use MEMORY: a VACUUM of a multi-GB DB must not build its copy in RAM)
     and make SQLite put its temp file in the data directory's filesystem, not /tmp (SQLITE_TMPDIR or a temp_store
     directory setting; check what go-sqlite3 supports);
   - `PRAGMA page_size=<setting>`, `VACUUM`, `PRAGMA journal_mode=WAL`, verify the page size, `PRAGMA quick_check`
     (or integrity check of the new page size), close;
   - log group, old and new page size, file size before/after, duration;
   - optional `-convert-pagesize-max-mb N` (0 = no limit): larger files are skipped (logged) so a writer is not held
     up for a very long time.
   A failure (disk full, I/O error) must leave a usable database (SQLite's VACUUM is atomic on its own; the WAL
   mode must be restored on every path) and must not lose the batch that triggered the open: log, open normally,
   continue.
4. History index: not converted on load in this change (every process opens it at start; the running gmane
   importer holds it). Add a way to convert the history shards with all processes stopped (e.g. history-rebuild or
   recover-db option `-convert-pagesize`), same steps per shard, run only by the operator.
5. recover-db: `-convert-pagesize` with `-group` / `$all` (largest first optional) for converting groups offline.

## Waves
### Wave 1 (one slice)
- slice `pagesize`: internal/database (db_init.go pragmas, group DB open path, new convert helper + tests),
  internal/history (page size for new shards, cache setting check, convert helper for shards), cmd/mbox-importer
  and cmd/nntp-fetcher (flags), cmd/recover-db or cmd/history-rebuild (offline convert), READMEs/docs.

## Checks
gofmt -l on touched dirs; go vet ./...; go build ./...; full race test list (.claude/CLAUDE.md). Builds and tests only
on test hosts via jobq.sh (guard G1).

## Tests
- New group DB gets the configured page size; cache_size is in KiB (memory independent of page size).
- Convert on load: a 4 KiB group DB with articles, threads, indexes is converted to 64 KiB; all rows and indexes
  intact (quick_check ok, counts and a lookup by message-id equal), journal mode WAL afterwards.
- Busy: a second connection/process holding the DB in WAL mode makes the conversion skip without error; the
  normal open still works; a later open converts.
- Failure path (e.g. read-only temp dir or simulated error): DB stays usable in WAL mode, the import continues.
- Max size option skips larger files.
- History shard offline conversion keeps every entry (lookups before/after equal).

## End-to-end
On a mbox-mo1 pool VM: import an mbox.gz with 4 KiB group DBs (old binary or setting 4096), then run the new importer
with -convert-pagesize on a second input touching the same groups; check page_size of the group DBs, counts, and the
log lines.

## Outcome (2026-11-29)

- Branch worktree-agent-aa366bf148382c22d (worktree /claude/trees/go-pugleaf/agent-aa366bf148382c22d): 20a29e8,
  c5611e2, fca4cba, 858f05f, 592adc6, 984d8cd (measurement defaults), bcde767 (round 0), c1a7b20 (council r1),
  cdc6fde (council r2). Merged into testing-001 as 473d8ce. Not deployed.
- Defaults: group DBs 65536, history shards 16384, main DB 4096; cache_size -8000 KiB; wal_autocheckpoint from
  8 MiB per file page size (main ~4 MiB). Conversion: -convert-pagesize, -convert-pagesize-min-mb 64,
  -convert-pagesize-max-mb 1024 (recover-db 0), one at a time per process, temp dir set once at start.
- Measurements (mbox-mo1 VM 10.10.30.117, ZFS file pool): articles on recordsize 16K: 4 KiB 102 s / 8.2 GB written,
  16 KiB 58 s / 7.2 GB, 64 KiB 48 s / 4.5 GB; history-like rows: write amplification 140-200x at every page size,
  16 KiB pages fastest on 64K records (the real fix is the history v3 plan).
- Reviews: /claude/projects/go-pugleaf/council-pagesize-2026-11-29/ (round 0 6/6/6/6; council r1 Sol 6, Sonnet 7;
  council r2 Sonnet 8, Sol 7; last fix checked by the lead). Target 9.5 not reached; no Med/High open.
- User decisions: keep it simple; no signal cancellation of a running conversion; no free-space check; old binaries
  stopped before any conversion (one doc sentence).
- Known: flaky internal/feed TestSenderClearsLastError also at base (issues.md).
