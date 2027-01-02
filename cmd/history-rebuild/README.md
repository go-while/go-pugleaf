# history-rebuild

Maintenance tool for the go-pugleaf message-id history index.

## What the history index is

A global lookup table `message-id -> (newsgroup ID, article number)` (IDs of the `newsgroups`
table in `<data>/cfg/pugleaf.sq3`). It is used for duplicate checks (posting, IHAVE, TAKETHIS),
the local `Xref:` header and to find an article by message-id without searching every group
database. It also remembers rejected message-ids for a while (remembertrash).

The per-group databases (`<data>/db/...`) are the source of truth for the locations. The index
mirrors them, so it can always be rebuilt from the group databases; only the remembered rejects
and the "seen" entries of articles expired without `-trim-history` exist in the index alone.

There are three local formats. A configured HistoryServer selects [network history](../../README.md#network-history-v5) first.
For a local index, **a `VERSION` file
means v3 or v4** (its first line says which); without it the directory is v2 (or empty). A new
index is v3; v4 is used only after you built it with `-v4-build` (see [v4](#v4-smaller-and-faster-opt-in)).
What this page says about v3 holds for v4, too, unless the v4 section says otherwise.
A `VERSION` file that cannot be read stops the tool (it is never taken for a v2 directory).

## v3 layout (current)

```
<data>/history/VERSION                                  "pugleaf-history v3", format, files, salt, created (mode 0600)
<data>/history/hist3_0.sqlite3 ... hist3_f.sqlite3      16 SQLite files (page size 16 KiB, WAL)
    loc(k INTEGER PRIMARY KEY, v BLOB)                  one row per message-id with locations
    rej(k INTEGER PRIMARY KEY, day INTEGER)             remembered rejects (+ index rej_day)
<data>/history/history.init.lock                        lock of the first start, of every open (shared) and of a rebuild (exclusive)
<data>/history/v2-pre-migration/hashdb_X.sqlite3        the v2 files after -v3-migrate (until you delete them)
<data>/history/hashdb_X.sqlite3/                        16 empty placeholder directories (see below)
```

`k` is the first 64 bits of MD5(salt || message-id), the file is the top 4 bits of `k`; `v` is the
list of (group ID, article number) pairs as varints (number 0 = unknown). The **salt** is 16
random bytes chosen at the migration or the first start, kept in `VERSION`; it stops peers from
forging message-ids that collide with ones the server has not seen yet. Two different message-ids
share a key with a tiny chance (about 4% that it happens once at all among 1.2 billion ids); they
then share one location list: each id is reported as present wherever the other one is stored
(ARTICLE by message-id still checks the exact message-id in the group DB), and a removal of one
id's location (expiry with `-trim-history`, `-trim`) also drops the other id's location in that
same group, so the other id can be accepted again there. The migration logs every shared key it
finds.

**Back up `VERSION` with the hist3 files.** Without it the index is unusable (the keys cannot be
computed); a copy of the index (e.g. to a test VM) must carry its `VERSION`. A lost salt can only
be replaced by a new one: `-v3-rebuild -new-salt` or a build from the group DBs (below), which
loses every remembered reject and every expired-not-trimmed "seen" entry.

**Open and job lock:** a service opens an existing v3 index under a shared lock on
`history.init.lock` (several services start together without waiting for each other);
`-v3-rebuild` holds it exclusively for its whole run, so a service that starts meanwhile refuses
with "a history job is running" instead of opening files that are about to be replaced. Start it
again when the job is done.

## v2 layout (before the migration)

```
<data>/history/hashdb_0.sqlite3 ... hashdb_f.sqlite3   16 SQLite files
    tables _00 ... _ff                                 256 tables per file
        message_id TEXT PRIMARY KEY, newsgroups TEXT   newsgroups = "12:4711,345:88" or "r<day>"
<data>/history/rebuild.committed                       last fully rebuilt group (resume)
```

Each token is `groupID:articleNum`; rows written before the numbers were recorded hold a plain
`groupID` (number unknown). Routing: `md5(message-id)` as hex; the 1st char selects the file,
chars 2-3 select the table. `-useshorthashlen` is still accepted but has no effect.

## v4: smaller and faster, opt-in

```
<data>/history/VERSION                                  "pugleaf-history v4", format, files, bucket-size, salt, created (mode 0600)
<data>/history/hist4_0.dat ... hist4_f.dat              16 tables of 16 KiB buckets, 12 bytes per slot
<data>/history/hist4.jnl                                journal of the writes since the last checkpoint
<data>/history/VERSION.v3, hist3_X.sqlite3              the v3 index it was built from (until you delete it)
```

The file size before compression is 16 × (buckets per file + 1) × bucket size for
a new build. The target occupancy is below 65%, rounded down by the power-of-two bucket
count. The minimum is 1,024 buckets per file. Use the actual file sizes after a grow.

- **Article numbers.** Format 2 adds an unsigned 32-bit number to each 8-byte key and
  group slot. Zero means unknown. Higher numbers than 4,294,967,295 fail the write or
  conversion. Build afresh from v3 if starting with an unnumbered format 1 prototype.
  A numbered removal leaves a different known number in place.
- **A new message-id is taken for a known one** about once in a billion (v3: once in 15 billion). Every doubling
  (below) that fills up again doubles this; `-analyze-only` prints it.
- **The size is fixed** when the index is built. Every start logs how full it is and warns above 85%; then
  run `-v4-build` again. When a bucket and the next one are full, new locations are refused, counted as
  errors and logged. A new reject is already left out when its own bucket is full.
- **On ZFS set `recordsize=16K`** on the history dataset before the build. With larger records every
  lookup unpacks a whole record. The build warns when it does not match.
- Not on Windows, and not on a network filesystem: v4 needs file locks (flock) that all processes see.
- Group IDs above 4,194,303 are refused.

**Building:** stop every go-pugleaf process (services, cron jobs, importers), then

```bash
history-rebuild -data /path/to/data -v4-build        # reads the v3 files; minutes, no -tmp, little memory
history-rebuild -data /path/to/data -analyze-only    # checks every bucket, says how full the index is
```

A v2 index goes through `-v3-migrate` first, a lost one through `-v3-migrate -v3-migrate-from-groupdbs`.
Until its last step, the new `VERSION`, the build changes nothing: when it stops, the v3 index is still in
use and you run it again.

**Growing:** `-v4-build` on a v4 index that is at least half full doubles the buckets of every file (`-force`:
also when it is emptier). Rejects and "seen" entries stay. When it stops half-way, the index works and the next
run does the other files. An index can be doubled at most 8 times, and up
to 2^20 buckets per file.

**Back to v3:** stop everything, `mv VERSION.v3 VERSION` in `<data>/history`, then run
`history-rebuild -data /path/to/data -restart` to add what came in meanwhile. Rejects of that time, and ids that came
and expired in it, are lost. To stay with v4, delete `hist3_*` and `VERSION.v3`.

**Damage:** every bucket has a checksum. Lookups in a damaged bucket fail with an error, the others work, and
`-analyze-only` exits 1. Build a new index: go back to v3 as above, then `-v4-build`; without the v3 files
move the history directory's files away and build from the group databases.

After a crash or power loss the next program that opens the index runs journal recovery.
This includes `-analyze-only`. Recovery discards an unfinished tail. If a valid journal
record follows a damaged one, opening fails before replay or truncation. Stop all users
of the index, preserve the entire directory and rebuild as described above.

## Modes

Only one mode flag per run. Without a mode flag the tool rebuilds (v2) or tops up (v3).

| Command | v2 directory | v3 directory | Writes |
|---------|--------------|--------------|--------|
| `history-rebuild [-restart]` | Rebuild: scan all groups (sorted by name) and add every article with its article number | **Top-up** (live): scan all groups the same way, look each range up in one batch and add only the locations the index lacks (group missing, number 0 or another number) with key-level adds | yes |
| `-validate-only [-verbose]` | Check every article of every group (missing, group not in the entry, without number, wrong number) | **By key sets** (spill in `-tmp`): missing, not in the entry, without number, wrong number, plus stale locations (article gone from the group DB) and locations of groups gone from the main DB | no |
| `-trim` | Sweep all rows, remove group IDs whose group is gone or no longer has the article | **By key sets** (spill in `-tmp`), see below | yes |
| `-analyze-only [-verbose]` | Rows per file/table, groups-per-message-id histogram | loc and rej rows, locations (and how many without number), size and -wal per file, load per file (share of the rows, 6.25% each when even), page counts with `-verbose`, locations-per-message-id histogram | no |
| `-convert-pagesize [-history-page-size N]` | Rewrite the 16 files with another page size | Rewrite the hist3 files back to 16384 (the v3 page size; `-history-page-size` does not apply) | yes |
| `-v3-migrate -tmp DIR` | Migrate to v3 (offline, below) | Only finishes a migration's cleanup | yes |
| `-v3-rebuild -tmp DIR [-new-salt]` | refused (migrate first) | **Full offline rebuild** (below) | yes |
| `-v4-build` | refused (migrate first) | Build the v4 index (offline, above) | yes |

On a **v4** directory the default mode, `-validate-only` and `-trim` work as on v3, `-analyze-only` checks every bucket, `-v4-build` doubles the buckets, and
`-convert-pagesize`, `-v3-migrate` and `-v3-rebuild` refuse.

Other flags: `-data <dir>` (default `./data`), `-progress N` (progress line every N articles,
default 100000), `-batch-size N` (article_num range per query, default 10000), `-verbose`,
`-pprof localhost:6060` (loopback addresses only; `:6060` means `127.0.0.1:6060`),
`-history-page-size N` (v2 only: page size of v2 history files a rebuild creates and the target
of `-convert-pagesize`, a power of two 4096-65536; a v3 index always has 16 KiB pages),
`-tmp DIR` (scratch directory for spill files, outside the history dataset; created when
missing; refused when it equals, contains or lies inside the data root, the history, `cfg` or
`db` directory; a work directory in it that holds files but no owner file of this tool is never
removed: the run refuses), `-mem SIZE` (sort memory budget, default `1G`; e.g. `512M`),
`-history-init` (default mode only, see below), `-force` (`-trim` on a v3 index: remove the
locations of group IDs missing from the main DB; `-v3-rebuild -new-salt`: build even when group
DBs are missing, see below).

**Main DB:** every mode that reads the group catalog opens `<data>/cfg/pugleaf.sq3` the way the
services do, so it applies the main DB's pending schema migrations: run the tool from the same
release as the services (and keep the usual backup of the main DB before an upgrade).

**Scratch directory (`-tmp`):** each job kind uses one work directory in `-tmp`
(`pugleaf-v3-migrate/`, `pugleaf-v3-rebuild/`, `pugleaf-v3-trim/`) and holds a lock
(`<name>.lock` beside it) for its whole run, so a second job of the same kind with the same
`-tmp` (for another data directory) refuses instead of sharing it. The work directory of a
migration or rebuild records its history directory: a job on another history directory neither
reads nor removes it (an interrupted run can still continue from it); give that job another
`-tmp`, or remove the directory by hand when the interrupted run is abandoned.

**Open file limit:** the spill phases write 4096 (migration, rebuild) or 256 (`-trim`,
`-validate-only`, and the migration's fallback) files. The tool raises its soft `RLIMIT_NOFILE`
to the hard limit; when that is still too low for all of them it keeps as many open at once as
the limit leaves room for (slower), and when it leaves almost none it refuses before writing
anything, naming the hard limit needed (`ulimit -Hn`, `LimitNOFILE=` in a systemd unit).

**Empty history directory:** the default mode opens the index like the services do: in an empty
history directory it creates a new v3 index only when no group DB holds articles. Group DBs with
articles beside an empty history directory usually mean that the history dataset is not mounted,
so the tool refuses. `-history-init` allows the new index anyway (default mode only; use it for
one run only, never in a unit file or cron job); the run then fills it from the group DBs. The
other modes never create an index: `-validate-only` and `-trim` refuse a directory without
`VERSION` and without v2 files, and the other modes refuse `-history-init`. Remembered rejects and expired-not-trimmed entries
of a lost index cannot come back; an existing v2 index is converted with `-v3-migrate` instead.

Exit code: 0 ok, 1 errors, 130 interrupted. Validation misses are reported but are not errors.
`-analyze-only` exits 1 when one of the 16 files is missing (v3: also when rows do not decode);
`-validate-only` and `-trim` exit 1 when `<data>/history` does not exist, `-validate-only` on a
v2 index also when the group catalog or one of the 16 files is missing; `-convert-pagesize`
exits 1 when a file was not converted (busy, short of space, missing or failed).

While a `MANIFEST` file names an unfinished job beside `VERSION` (an interrupted `-v3-rebuild`,
or a migration whose cleanup did not finish) the v3 modes refuse to run (`-analyze-only` only
warns), and so do the services (the history backend refuses to open the index); finish the job
first. A `MANIFEST` kind=init beside `VERSION` (an init that stopped before removing it) is
removed when its salt is the salt of `VERSION` and all 16 hist3 files exist; otherwise the tool
refuses with the reason.

## Top-up (v3) and rebuild (v2): resuming and idempotency

- After each fully processed group its name is written to `rebuild.committed` (tmp file +
  rename), once its history writes are committed; a group that failed stops the marker. A new
  run skips all groups up to and including that name. When the run reaches the end, the file is
  removed. `-restart` ignores and removes it. `rebuild.progress`, the marker of older versions,
  is not used: a resuming run removes it.
- Ctrl+C stops after the current range. Queued history writes are flushed before exit; the
  interrupted group is not marked done and is scanned again on the next run.
- Adding is idempotent (a group is stored once; a numbered add replaces a missing or wrong
  number of that group; an add replaces a remembered reject), so re-running is safe. The v3
  top-up does not write locations that are already present with their number.
- Groups without a group DB file are skipped; rows with an empty message-id are skipped.
- The top-up runs live, next to the services. It never removes anything: stale locations are
  `-trim`'s job.

## -trim and -validate-only

Articles deleted from group databases (expire-news without `-trim-history`, deleted groups,
manual deletes) keep their history entries, so they are still rejected as duplicates. This is
intended (INN-style remember). Run `-trim` when you want the index to match the group databases
again, e.g. after deleting groups or to reclaim space. `-trim` refuses to run without a
readable, non-empty group catalog (`<data>/cfg/pugleaf.sq3`) and a non-empty `<data>/db`.
`-validate-only` on a v3 index writes nothing and needs only the main DB file: an empty catalog
or a missing or empty `<data>/db` is reported in its counts (locations of groups missing from
the catalog count as gone groups) and the run exits 0.

**v3** (`history-rebuild -trim [-tmp /scratch/dir] [-mem 1G]`; without `-tmp` the spill goes to a
new directory in the system temp directory, `$TMPDIR` or `/tmp`, removed afterwards, but only while
the space estimate below is at most 1 GiB: `/tmp` is often a tmpfs in RAM, so a larger index
needs `-tmp DIR` on a disk filesystem outside the history dataset, and a `-tmp` on a tmpfs is
refused above 1 GiB too): the index holds keys, not
message-ids, so both modes work on key sets and never decide by article number alone:

1. One pass over all loc rows of the 16 files, read in key ranges of 10000 rows with short read
   transactions (a reader held for hours would stop the WAL checkpoints of the live writers),
   writes every location as a (group, key, number) record into 256 spill files in `-tmp`,
   bucketed by group ID (about 24 bytes per location: ~30 GB for 1.2 billion locations). The
   tool estimates this from the size of the hist3 files and their `-wal` minus their free pages
   (`freelist_count` x `page_size`, left by expiry and trims), at one location per 16 bytes, and
   refuses when `-tmp` has less free space than that plus an eighth for the sorted runs, and
   again after the pass when the largest spill file would not fit twice. It warns when `-tmp` is
   on the filesystem of `<data>/db` or of the history directory (the services write there). On
   ZFS the check cannot see that two datasets of one pool share their free space: a `-tmp` on
   another dataset of the pool that holds the group DBs or the history competes with the
   services for that space just the same.
2. Per spill file the records are sorted by group and key (in RAM up to half of `-mem`, else in
   sorted runs on disk that are merged, at most 64 run files at once and within the open file
   limit, in several passes when there are more); per group its group DB is read in full
   (article_num ranges, message-id -> salted key) and sorted the same way; both lists are merged.

Group handling (as v2): a group of the main DB whose group DB file is missing or unreadable, or
holds no article although the main DB counts some (a service creates an empty file while the
dataset is not mounted), is skipped and its locations are kept (reported). When such a group is
really empty, stop everything and run the web server once with `-repair-watermarks`, which
corrects the count; the next `-trim` then removes the locations. A group DB scan that fails
midway aborts that group, its locations are kept and the run exits 1; the locations of a group ID that is not in the
main DB are removed. Because a wrong or older main DB (`-data` of another instance, a restored
backup) looks the same as deleted groups, v3 `-trim` refuses after the index pass, before any
removal, when **any** group ID of the index is missing from the main DB, and prints how many and
which; run it again with `-force` when those groups were deleted on purpose (one forced run
removes their locations, later runs pass again). `-trim` removes a location only when its key is
absent from a fully read group DB (key-level removes through the history writer). Locations of articles the group DB
still holds are kept, also with number 0 or another number (a top-up fixes the numbers).
Remembered rejects are left to the reject prune of the running services.

`-validate-only` counts missing locations (article in the group DB, key not in the index), keys
in the index without this group (or only as a reject), locations without number or with another
number, stale locations and locations of gone groups; with `-verbose` the first 100 findings
are logged by key. It reads the group DBs of groups without any location too.

**v3 `-trim` is offline:** stop every go-pugleaf process first (services, importers, fetchers,
cron jobs). Like the migration it refuses while another process holds a history, group DB or main
DB file (Linux `/proc`), at the start and again after the index pass, before the first removal is
queued. `-validate-only` writes nothing and may run beside the services.

**Caveat (importer restore race):** an importer can store a message-id again (a restore, a
re-import after renumbering) without consulting the history. If that happens in a group after
`-trim` read its group DB and before the removal is committed, the location the importer relies on
is removed (expire-news `-trim-history` closes this window with a group transaction; a full sweep
cannot hold one per group for that long). The holder checks keep such processes out where
`/proc` is available; a top-up re-adds such locations.

**v2**: `-trim` is a slow full sweep where every row triggers lookups in the group databases. Run
it while no fetcher / nntp-server is importing articles, otherwise a just-imported article whose
group DB write is still queued can be trimmed (a rebuild fixes that).

## Migration to v3 (-v3-migrate)

```bash
# 1. stop everything that opens the history or the group DBs: nntp-server, web, fetchers, cron jobs
#    (expire-news, post-queue, ...) and importers, also importers running with -history=false
#    (they write group DBs)
# 2. install binaries with v3 support (all tools: an old binary cannot read v3)
# 3. migrate, as the user the services run as (e.g. sudo -u pugleaf ...)
history-rebuild -data /path/to/data -v3-migrate -tmp /scratch/pugleaf-tmp [-mem 1G]
# 4. back up the history directory with VERSION, then start the services again
```

- **Run it as the services' user.** The new files belong to the user that runs the tool (it warns
  when the history directory belongs to another one). `VERSION` is written with mode 0600: a
  service running as another user cannot read it and refuses to start; hist3 files owned by
  another user (mode 0644) open read-only for the services, and then every history write fails.
  Fix a wrong owner with `chown` before starting the services.

- `-tmp DIR` (required): spill files, about 32 bytes per v2 location and per group DB row
  (~77 GB for 2.4 billion records), plus SQLite's temp files of the index builds. It must not be
  on the history dataset. `-mem` (default 1G) is the memory for sorting one spill bucket; a bucket
  over it is split further.
- The history filesystem needs room for the new files (about 22 bytes per message-id: ~25 GB for
  1.15 billion ids) while the v2 files stay. The tool checks both and refuses with the numbers.
- **Plan headroom for growth after the switch.** The migration appends the rows in key order,
  which fills the SQLite pages completely (about 19.7 bytes per message-id measured). The first
  new message-ids after the switch land in random places and split those full pages: the index
  grows once by about 12-21% and then settles at about 21.5 bytes per message-id (measured at 40
  million ids), e.g. from ~25 GB to ~30 GB at 1.2 billion ids, before it grows with the new
  articles. The free-space check before the migration (24 bytes per key) covers the migrated
  files only, not this growth: keep that much more free on the history filesystem. SQLite has no
  fill factor to leave room in the pages; a later `-v3-rebuild` packs the files full again.
- The tool refuses while any other process holds a history, group DB or main DB file (Linux
  `/proc`), checks again before publishing, and refuses when the sources changed meanwhile.
- `MANIFEST` (kind=migrate, with the salt) is written first; the services refuse to open the
  history index while it exists (also once `VERSION` is written, until the cleanup removed it). A re-run (same `-data` and `-tmp`) continues an interrupted migration: finished files
  (`hist3_X.done`) and the spill are reused while the v2 files and group DBs are unchanged, else
  the work starts over with the same salt.
- At the end the v2 files and their `-wal`/`-shm` move to `history/v2-pre-migration/`, an empty
  **placeholder directory** is created under each old name `hashdb_X.sqlite3` (so an old binary
  fails loudly instead of creating a new empty v2 index), the new files are renamed into place
  and `VERSION` is written (the commit point). Leave the placeholders while v2 rollback is
  possible.
- `-v3-migrate-from-groupdbs`: without v2 files but with group DBs that hold articles the tool
  refuses (an unmounted history dataset looks the same). This flag builds the index from the
  group DBs alone (remembered rejects and expired-not-trimmed ids are lost).
- Without v2 files the tool also refuses, with or without that flag, when a group the main DB
  counts articles for has no group DB file, or one without articles (an unmounted group DB
  dataset, or an empty DB created meanwhile). Mount the dataset and run again. Only when these
  articles are really gone: stop everything and run the web server once with
  `-repair-watermarks`, which sets the counts of the main DB to what the group DBs hold.
- Rows of a v2 entry without a usable token keep their message-id "seen" as a reject of the
  migration day (they expire with the reject retention).

### Rollback to v2 (before deleting v2-pre-migration/)

1. Stop every service and install the old (v2) binaries.
2. In the history directory remove the 16 placeholder directories `hashdb_X.sqlite3/`, `VERSION`
   and the `hist3_X.sqlite3*` files.
3. Move `v2-pre-migration/hashdb_X.sqlite3*` back into the history directory.
4. Run a v2 top-up over every group with `-restart` (`history-rebuild -data ... -restart`, no mode
   flag) so the locations written in v3 mode come back from the group DBs. `-restart` is required:
   a `rebuild.committed` left by an interrupted v3 top-up would make the v2 run skip the groups up
   to its name, whose v3-period articles are not in the restored v2 files. Rejects remembered
   during the v3 period are lost.

Delete `v2-pre-migration/` only after a verified v3 index (`-validate-only`) and a backup of the
history directory with `VERSION`.

## Full rebuild (v3: -v3-rebuild)

```bash
# stop every service, cron job and importer (as for the migration), then
history-rebuild -data /path/to/data -v3-rebuild -tmp /scratch/pugleaf-tmp [-mem 1G] [-new-salt]
```

- Offline, like the migration and with its machinery: `MANIFEST` kind=rebuild beside `VERSION`
  and the exclusive `history.init.lock` for the whole run (the history backend refuses to open
  the index while either is there, so no service, cron job or importer starts meanwhile), the
  `/proc` holder checks for processes that were already running
  (at the start, after `MANIFEST` and before the publish), the free-space checks, spill files in
  `-tmp`, `hist3_X.sqlite3.new` files with done markers, and a re-run that continues an
  interrupted rebuild (same `-data`, `-tmp` and `-new-salt` setting).
- Sources: the current v3 rows (same salt) and every group DB, merged as in the migration: the
  index locations first in their order, the group DB number wins (and fills 0), then the group DB
  locations the index lacks; a message-id with locations drops its reject. Remembered rejects
  and expired-not-trimmed entries are kept. A v3 row whose location list does not decode keeps
  its message-id "seen" as a reject of the run day. The index holds no message-ids, so a
  same-salt rebuild cannot report keys shared by different message-ids (the migration logged
  them). The tool holds an exclusive transaction on every hist3 file until it publishes. The new
  files get 16 KiB pages (a page size set with `-convert-pagesize` is not kept).
- Publish: `MANIFEST.publish`, then each `.new` replaces its `hist3_X.sqlite3` by a rename (the
  old `-wal`/`-shm` are removed first), then `VERSION` is rewritten only for a new salt, then the
  markers, `MANIFEST` and `MANIFEST.publish` are removed. A crash after `MANIFEST.publish` is
  finished by the next run.
- `-new-salt`: builds the index from the group DBs alone with a new random salt (a new salt needs
  the message-ids). **Remembered rejects and expired-not-trimmed "seen" entries are lost**, so
  peers can offer those message-ids again and they are accepted. This is the rotation path for
  the salt. Back up the history directory first. The run refuses when a group the main DB counts
  articles for has no group DB file, or one without articles (an unmounted group DB dataset, or
  an empty DB created meanwhile, would give an empty index); `-force` builds anyway and logs
  every group whose locations are lost.
- Free space: the new files (about the size of the current ones) on the history filesystem
  while the old ones stay, plus the spill (about 32 bytes per location and group DB row) on
  `-tmp`.

### Lost VERSION (hist3 files without VERSION)

Restore `VERSION` from the backup of the history directory if you can: it holds the salt, and
the hist3 files are useless without it. Without a backup the index has to be built anew from the
group DBs (remembered rejects and expired-not-trimmed entries are lost):

1. Stop every service, cron job and importer (the services refuse to open a directory with hist3
   files and no `VERSION` anyway).
2. Move the `hist3_X.sqlite3*` files (and any `MANIFEST*`, `hist3_X.done`) and `v2-pre-migration/`
   out of the history directory, e.g. into a `lost-version/` directory beside it, and remove the
   16 empty placeholder directories `hashdb_X.sqlite3/` (the migration refuses to start beside
   leftovers of an earlier one).
3. Run `history-rebuild -data ... -v3-migrate -v3-migrate-from-groupdbs -tmp /scratch/dir`: it
   builds a new index with a new salt from the group DBs and writes a new `VERSION`.
   If `v2-pre-migration/` still holds the v2 files, you can instead move those back into the
   history directory and run `-v3-migrate` without `-v3-migrate-from-groupdbs`: the rejects and
   "seen" entries from before the migration come back, those of the v3 period stay lost.
4. Back up the new `VERSION`, start the services, and delete the moved files.

## -convert-pagesize

Rewrites the files with another SQLite page size (`VACUUM`, one file at a time; the copy is
built in a temp file in `<data>/history`, so a file needs up to about twice its size in extra
disk space while it runs; v3 checks the free space first and skips a file that would not fit).
On a v3 index it only rewrites files back to 16 KiB pages, the v3 page size.
**Stop every go-pugleaf process first**: a file another process still has open is skipped and the
run exits 1. A failure leaves that file as it was. Entries are not changed. See
[docs/sqlite-pagesize.md](../../docs/sqlite-pagesize.md).

## Building

```bash
./build_history-rebuild.sh        # writes build/history-rebuild, with the version from appVersion.txt
# or
go build -o build/history-rebuild ./cmd/history-rebuild
```
