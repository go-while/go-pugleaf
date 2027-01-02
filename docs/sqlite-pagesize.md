# SQLite page size

go-pugleaf creates new group databases with **64 KiB pages** and new history files with
**16 KiB pages**; a new main database (`cfg/pugleaf.sq3`, many small writes) keeps 4 KiB.
Before, every file used SQLite's default of 4 KiB. On ZFS a page smaller
than the dataset's recordsize turns every page write into a read-modify-write of a whole record.

Measured on a ZFS file pool (mbox-mo1 VM, 2026-11-29):

- Articles on recordsize 16K: 4 KiB pages 102 s / 8.2 GB written, 64 KiB pages 48 s / 4.5 GB; db 800 -> 498 MB.
- History: the page size matters little; 16 KiB pages were the fastest on 64K records.

(An earlier test on a 64K dataset: 300k articles, 4 KiB pages 368 s / 23.2 GiB written, 64 KiB
pages 129 s / 12.9 GiB.)

## What changes on its own

- New group databases get the page size of `-sqlite-page-size` (default
  `database.DefaultSQLitePageSize`, 65536), new v2 history files that of `-history-page-size`
  (default `history.DefaultShardPageSize`, 16384; a new v3 index always uses 16 KiB pages,
  `history.V3PageSize`); both a power of two from 4096 to 65536, in
  `mbox-importer`, `nntp-fetcher` (built as `pugleaf-fetcher`) and `history-rebuild` (`recover-db` has
  `-sqlite-page-size`); every other tool uses the defaults. Set 4096 to keep the old size for
  new files. A new main database always gets 4096 (`database.DefaultMainDBPageSize`).
- Existing files keep their page size (SQLite changes it only with `VACUUM`, and never in WAL
  mode). Nothing is converted unless asked for.
- The page caches are set in KiB, so the memory per connection does not grow with the page
  size: group databases `cache_size = -8000` (8000 KiB, the former 2000 pages of 4 KiB), main
  database `-16384` (16 MiB), history `-history-cache-mb` / `_cache_size=-8000`.
- The WAL checkpoint is set in bytes: every connection sets `wal_autocheckpoint` to 8 MiB
  (`history.WALAutoCheckpointBytes`; group databases and history files) or 4,096,000 bytes
  (main database) divided by the page size of the file it opened, so a 4 KiB file checkpoints
  after 2048 (1000) pages and a 64 KiB file after 128 (62) pages.

## Converting existing databases

Stop or update every go-pugleaf process on the data directory before using `-convert-pagesize`.

A conversion is a `VACUUM` with the new page size on a connection of its own (one at a time
per process):

1. switch the file from WAL to DELETE mode. This needs exclusive access: when another
   connection (web, NNTP server, fetcher, another importer) has the file open, the switch fails
   at once and the file is **skipped** as busy, unchanged;
2. `temp_store = FILE` with SQLite's temp directory on the data filesystem (`<data>/db` for
   group databases, `<data>/history` for history files; set once at program start, before the
   first SQLite connection, when `-convert-pagesize` is given): the copy VACUUM builds is never
   held in memory. SQLite deletes its temp file as soon as it opens it, so nothing is left
   behind, even after a crash;
3. `VACUUM` and check the new page size;
4. switch back to WAL mode (on every path once step 1 succeeded), then `PRAGMA quick_check` on
   the WAL-mode file, without the exclusive lock.

While it runs a conversion needs up to about **twice the file size in extra disk space**, on
top of the file itself (temp copy plus rollback journal). VACUUM is atomic: a failure (disk full, I/O error, an interrupt at shutdown) leaves
the old database; a crash leaves a hot `-journal` that the next open rolls back. A process that
opens the group between the switch to DELETE and the VACUUM can switch it back to WAL; the
conversion then fails cleanly and the group is converted on a later run. Every conversion logs
one line, e.g.

    [DATABASE] page size of group 'de.test' converted 4096 -> 65536: 838860800 -> 522190848 bytes in 41.2s

Small group databases are **not** converted by default (`-convert-pagesize-min-mb`, default
64): every table and index takes at least one page, so an empty group database grows from about
151 KB to about 2.2 MB with 64 KiB pages, and most groups are small (arc1-ca: about 76,000
groups under 1,000 articles). They are only counted in the log (`... N under 64 MiB ...`), not
listed. `0` converts every size. A group skipped as too small is checked again only in the
next run.

### Group databases while importing or fetching

    mbox-importer -data DIR -convert-pagesize [-convert-pagesize-min-mb N] [-convert-pagesize-max-mb N] INPUT...
    pugleaf-fetcher -data DIR -convert-pagesize [-convert-pagesize-min-mb N] [-convert-pagesize-max-mb N]

A group database is converted the first time the run opens it, before its writer uses it. The
writer of that group waits meanwhile (other groups go on; while one group converts, another
group's file opens as it is and is converted on a later open). `-convert-pagesize-max-mb N`
(default 1024; `0` = no limit) leaves larger files alone (logged once) so a writer is not held
up for long; convert those offline with `recover-db`. A busy file is logged once per run and
tried again the next time the run opens it; a failed, too large or too small one is not tried
again in that run. At shutdown one line counts the groups left as they were. The batch that
opened the database is not lost: after a skip or a failure the database opens as it is and the
import goes on. A batch writer in another process that opens the group while it is converted
gets a busy error and retries every second until the conversion is done (it drops the batch
only at shutdown); a reader (web, NNTP) gets an error for that request.

### Group databases offline

    recover-db -data DIR -force -convert-pagesize [-group NAME|'prefix.*'|'$all'] [-convert-pagesize-min-mb N] [-convert-pagesize-max-mb N] [-convert-largest-first]

Converts the named groups (default `$all`) one after the other and exits; stop the other
processes first. Exit code 1 when a file was busy or failed, or on SIGINT/SIGTERM (it stops
before the next group; a running VACUUM is interrupted and leaves that file as it was).

### History index (offline only)

    history-rebuild -data DIR -convert-pagesize [-history-page-size N]

Every process opens the history index at start and keeps it open, so it is never converted on
load: stop every go-pugleaf process, then convert the 16 files. A file still open elsewhere is
skipped and the run exits 1.

## Notes

- Small databases grow: every table and index takes at least one page. An empty group database
  is about 2.2 MB with 64 KiB pages instead of about 150 KB; an empty history index (16 files
  with 256 tables and 256 indexes each) is about 35 MB with 4 KiB pages, about 540 MB with 64 KiB
  pages and, computed, about 135 MB with the 16 KiB default (lz4 compresses the empty space on
  ZFS). Use 4096 for small installations on other filesystems.
