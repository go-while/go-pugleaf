# SQLite page size (64 KiB pages)

go-pugleaf creates new SQLite databases (main database, group databases, history files) with
**64 KiB pages** (`PRAGMA page_size = 65536`). Before, every file used SQLite's default of
4 KiB. On ZFS with `recordsize=64K` 4 KiB pages make every page write a read-modify-write of a
64 KiB record: an import of 300k articles on a 64K dataset took 368 s and wrote 23.2 GiB with
4 KiB pages, and 129 s and 12.9 GiB with 64 KiB pages (INN's ovsqlite recommends the same pairing).

## What changes on its own

- New main and group databases get the page size of `-sqlite-page-size` (default
  `database.DefaultSQLitePageSize`, 65536), new history files that of `-history-page-size`
  (default `history.DefaultShardPageSize`, 65536); both a power of two from 4096 to 65536, in
  `mbox-importer`, `pugleaf-fetcher` and `history-rebuild` (`recover-db` has
  `-sqlite-page-size`); every other tool uses the defaults. Choose the recordsize of the
  dataset the files live in (group databases and history may sit in datasets with different
  recordsizes). Set 4096 to keep the old size for new files.
- Existing files keep their page size (SQLite changes it only with `VACUUM`, and never in WAL
  mode). Nothing is converted unless asked for.
- The page caches are set in KiB, so the memory per connection does not grow with the page
  size: group databases `cache_size = -8000` (8000 KiB, the former 2000 pages of 4 KiB), main
  database `-16384` (16 MiB), history `-history-cache-mb` / `_cache_size=-8000`.

## Converting existing databases

A conversion is a `VACUUM` with the new page size on a connection of its own:

1. switch the file from WAL to DELETE mode. This needs exclusive access: when another
   connection (web, NNTP server, fetcher, another importer) has the file open, the switch fails
   at once and the file is **skipped** as busy, unchanged;
2. `temp_store = FILE` with SQLite's temp directory on the data filesystem (`<data>/db` for
   group databases, `<data>/history` for history files): the copy VACUUM builds is never held in
   memory. SQLite deletes its temp file as soon as it opens it, so nothing is left behind, even
   after a crash;
3. `VACUUM`, check the new page size and `PRAGMA quick_check`;
4. switch back to WAL mode (on every path once step 1 succeeded).

While it runs the file needs up to **twice its size** on disk (temp copy plus rollback
journal). VACUUM is atomic: a failure (disk full, I/O error, an interrupt at shutdown) leaves
the old database; a crash leaves a hot `-journal` that the next open rolls back. Every
conversion logs one line, e.g.

    [DATABASE] page size of group 'de.test' converted 4096 -> 65536: 1209008128 -> 782237696 bytes in 41.2s

### Group databases while importing or fetching

    mbox-importer -data DIR -convert-pagesize [-convert-pagesize-max-mb N] INPUT...
    pugleaf-fetcher -data DIR -convert-pagesize [-convert-pagesize-max-mb N]

A group database is converted the first time the run opens it, before its writer uses it. The
writer of that group waits meanwhile (other groups go on); `-convert-pagesize-max-mb N` leaves
files over N MiB alone (logged once) so a writer is not held up for long. A busy file is logged
once per run and tried again the next time the run opens it; a failed or too large one is not
tried again in that run. The batch that opened the database is never lost: after a skip or a
failure the database opens as it is and the import goes on. While a group is converted, another
process that opens the same group waits up to its busy timeout (30 s) and may fail that open.

### Group databases offline

    recover-db -data DIR -force -convert-pagesize [-group NAME|'prefix.*'|'$all'] [-convert-pagesize-max-mb N] [-convert-largest-first]

Converts the named groups (default `$all`) one after the other and exits; stop the other
processes first. Exit code 1 when a file was busy or failed, or on SIGINT/SIGTERM (it stops
before the next group; a running VACUUM is interrupted and leaves that file as it was).

### History index (offline only)

    history-rebuild -data DIR -convert-pagesize [-history-page-size N]

Every process opens the history index at start and keeps it open, so it is never converted on
load: stop every go-pugleaf process, then convert the 16 files. A file still open elsewhere is
skipped and the run exits 1.

## Notes

- Small databases grow: every table and index takes at least one page, so an empty group
  database is about 2.2 MB with 64 KiB pages instead of about 150 KB, and an empty history index
  (16 files with 256 tables and 256 indexes each) about 540 MB instead of 35 MB (lz4 compresses
  the empty space on ZFS). Use 4096 for small installations on other
  filesystems.
- `wal_autocheckpoint` is still a page count (2000 for group databases and history files, 1000
  for the main database), so a WAL file grows to more bytes before a checkpoint with larger pages.
