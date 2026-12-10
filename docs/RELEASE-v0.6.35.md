# go-pugleaf v0.6.35

Changes since v0.6.26: a redesigned web frontend and admin, a faster and sturdier fetcher, a parallel mbox importer,
a 64 KiB SQLite page size for group databases, expire-news for transit servers, and two new tools for merging old
data: `backup-importer` (copies the articles of an old go-pugleaf data folder) and `recover-db -merge-case-variants`.
One database migration (0040, main database).

## Upgrading

1. **Build with Go 1.27.4 or newer**, as for v0.6.26. go-sqlite3 still needs cgo and a C compiler.
2. **Stop the services, the fetcher and any running import, install the new binaries, start again.** Migration 0040
   runs on the first start and adds the table `user_favorite_groups` (favorite groups of logged-in web users).
3. The default maximum article size is now 256 KiB instead of 32 KiB (default providers, the add-provider form, the
   NNTP server's fallback, the admin setting "Article Size Limit" of new installations). Existing databases keep
   their values.
4. New group databases use a 64 KiB page size, the history index 16 KiB, the main database 4 KiB. Existing group
   databases keep theirs until converted: `-convert-pagesize` (fetcher, mbox importer) converts them when they are
   opened; `recover-db` and `history-rebuild` can convert too (see their READMEs).

## Changes since v0.6.26

### Web
- Redesigned frontend and admin pages; favorite groups in the sidebar (stored per user, guests in the browser).
- Group search in the top bar from an in-memory name index; `/search` redirects (301) to it.
- Article date, size and number on one bar with the actions.
- Admin: settings for many newsgroups at once; groups created by an admin get status `y`.

### Fetcher
- The next XHDR range is listed while the current one downloads; the duplicate check runs batched per range.
- One GROUP per group: a worker keeps its connection on its group until the group is done
  (`-fetch-articles-per-group`); goroutines end cleanly on a database stop.
- Hung or dripping ARTICLE replies, connection failures and setup timeouts are handled; failed articles are retried
  in batches with backoff.
- `progress.db` uses WAL with a per-provider cache and lock; a range the provider lists completely as empty is passed.
- Each group is written on its own; new flags `-batch-wait` and `-no-threading`.
- No connection cap for BlueWorldHosting any more (eternal-september keeps its cap of 3).

### mbox importer
- `-workers N` parses one input in parallel; presence lookups are batched and run in parallel.
- `-skip-uat` leaves UAT archives out of every scan.

### Storage and maintenance
- SQLite page size setting with cache and WAL sizes in bytes; group databases are converted on load with
  `-convert-pagesize`.
- `expire-news`: per-batch catalog counts, a delayed history trim, and `-peer-cutoff` for transit servers.
- `recover-db -merge-case-variants` merges newsgroups whose names differ only in case into the lowercase group
  (dry run without `-force`; stop every writer first). See `cmd/recover-db/README.md`.
- New tool `backup-importer`: copies the articles an installed data directory does not have (by message-id) from an
  old go-pugleaf data folder, group by group. `-groups` takes patterns like the fetcher (`!` excludes, the last match
  decides), `-max-batch` sets the batch size; copied groups are listed in `DATA/backup-import.db` and skipped by
  later runs. Run `recover-db -group G -rebuild-threads` for the copied groups afterwards. Not in the release
  archives: build it with `go build ./cmd/backup-importer`.
