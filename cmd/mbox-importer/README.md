# mbox Importer

This tool imports Usenet mbox archives (for example the archive.org Usenet collections) directly
into the go-pugleaf databases. It is the database-side counterpart of
[mbox2nntp](https://github.com/go-while/mbox2nntp), which feeds the same files to a news server
with IHAVE.

## Features

- Reads `.mbox`/`.bag` files, gzip (`.gz`), zip (`.zip`) and 7-Zip (`.7z`, via the installed `7z`
  program) archives, streamed: nothing beyond one article is held in memory
- Reads Usenet Archive Toolkit archives (`.usenet`, `.usenet.xz`, `.usenet.7z`; via the installed
  `zstd` program, plus `xz` or `7z`), see [UAT archives](#uat-archives)
- Reads CD/DVD images and news spools: `.iso`, `.cdr`, `.sqsh` and `.img` images are unpacked into
  `-tmpdir` with the `7z` program and walked article by article, and with `-spool` a directory (a
  mounted image, an unpacked tree) or a `SPOOL.zip` is walked as it is; `.tar.gz`/`.tgz` spools
  (the textusenet and gmane archives) are streamed without unpacking, see
  [Disc images and news spools](#disc-images-and-news-spools)
- Several inputs per run; a directory argument imports its mbox files and UAT archives in name order,
  one after the other or `-parallel N` at a time (CSV files such as archive.org's `NAME.mbox.csv.gz` index are never inputs)
- Files every article like a fetched one, through the processor in bulk mode (message-id history,
  overview, threading), into one group (crossposts are not processed; see [Target group](#target-group))
- Creates missing newsgroups on the fly
- Skips articles that are already in their target group, so a run can be repeated
- Renames a fully imported input to `INPUT.done` (`-mark-done`), so a directory can be re-run
- Remembers every input, every run and the whole log output in a tracking database
  (`<data>/cfg/mbox-import.sq3`, `-trackdb off` turns it off), so an input is not imported twice
  even when it cannot be renamed, and `-status` says what is done and what is left
- Takes its inputs from the download database of mbox2nntp's `iafetch` (`-from-iafetch`), reading
  that database and the mirror only, and with `-follow D` keeps scanning it while the download runs,
  see [Importing an archive.org mirror](#importing-an-archiveorg-mirror)
- Dry run (`-dry-run`): parses the inputs and counts per target group without opening a database
  (for UAT archives `zstd`, and `xz` or `7z`, still run)

## Building

```bash
./build_mbox-importer.sh       # writes build/mbox-importer, with the version from appVersion.txt
# or
go build -o build/mbox-importer ./cmd/mbox-importer
```

## Usage

`-nntphostname` is needed on the first run against a data directory; later runs read it from the
database. When testing, always use a scratch root such as `-data ./data-test-<name>`: the default
`-data ./data` is the live data directory.

### Dry run first

```bash
./build/mbox-importer -dry-run de.comm.internet.commerce.mbox
```

Opens no database, renames nothing, and prints the per-group counts, the skip reasons and the
near-miss samples (see [Near-misses](#near-misses)). The processor's article-only checks run as
in a real run (`rejected`: control messages, broken header blocks, bad dates, ...), with two
differences: the crosspost limit is the default 9, not the database setting, and no article is
looked up, so one already in its group counts as `stored`, not `present`.

### Plain mbox

```bash
./build/mbox-importer -data ./data -nntphostname news.example.org de.comm.internet.commerce.mbox
```

### Compressed archives

```bash
./build/mbox-importer -data ./data de.comm.internet.commerce.mbox.gz
./build/mbox-importer -data ./data de.comm.internet.commerce.mbox.zip
./build/mbox-importer -data ./data -7z /usr/bin/7z de.comm.internet.commerce.mbox.7z
```

### What the importer already did

```bash
mbox-importer -data ./data-test-mbox -status          # done, pending, unsupported, failed, last run
mbox-importer -data ./data-test-mbox -status -json    # the same for scripts
```

### A directory

```bash
./build/mbox-importer -data ./data /archive/usenet/de.comm/
```

### UAT archives (`.usenet`)

```bash
./build/mbox-importer -dry-run pl.rec.gory.usenet.xz
./build/mbox-importer -data ./data -tmpdir /var/tmp pl.rec.gory.usenet.xz
./build/mbox-importer -data ./data -tmpdir /var/tmp /archive/usenet.nereid.pl/   # a directory of .usenet.xz files
./build/mbox-importer -data ./data rec.games.rogue.usenet.7z
```

Import UAT archives after the mbox collections of the same groups, see [UAT archives](#uat-archives).

### Disc images and `-spool`

```bash
./build/mbox-importer -dry-run -tmpdir /big/tmp NN_1992_16.iso          # analyse the image first
./build/mbox-importer -data ./data -tmpdir /big/tmp NN_1992_16.iso      # unpacked with 7z, then walked
./build/mbox-importer -data ./data -tmpdir /big/tmp utzoo.sqsh          # 5.2 GB in 2.08M files
./build/mbox-importer -data ./data -spool /mnt/netnews-cd               # an image mounted by hand
./build/mbox-importer -data ./data -spool NN_1992_25.zip                # a zipped spool, not unpacked
./build/mbox-importer -data ./data gmane.comp.tar.gz                     # a .tar.gz spool, streamed
```

`-tmpdir` must have room for the whole unpacked image, so give it a real directory on a big file
system. See [Disc images and news spools](#disc-images-and-news-spools).

### Force every article into one group

```bash
./build/mbox-importer -data ./data -group local.archive.commerce de.comm.internet.commerce.mbox.gz
```

Ctrl+C (or SIGTERM) finishes the current article, starts no further input, shuts the processor
(history) and the database down cleanly and exits with code 130. The interrupted input is not
renamed; the copy of a `.usenet.xz`/`.usenet.7z` unpacked into `-tmpdir` is removed.


## Target group

Each article is filed into exactly one group, the first rule that gives one:

1. `-group NAME`, or the file name's group with `-group-from-name`.
2. In a disc image, `.tar.gz` or `-spool` input: the group of the article file's directory, when
   the article lists it (`SPOOL/alt/test/17` → `alt.test`; upper-case ISO 9660 names match too).
   A `.tar.gz` named after a hierarchy, `<prefix>.<top>.tar.gz`, whose member paths start with
   `<top>/` leaves `<prefix>` out of them, so the directory is taken as below it:
   `gmane.psychology.tar.gz` holds `psychology/behavior-analysis/.art1`, which gives
   `gmane.psychology.behavior-analysis` (the longer group wins when the article lists both). A
   name without a dot (`rec.tar.gz`, `r50.tar.gz`: the textusenet backups, whose paths are the
   whole group already) adds nothing.
3. The input's own group, when the article lists it: the group in the file name
   (`alt.amiga.mbox.zip` → `alt.amiga`, also for an mbox file inside a spool) or the name a UAT
   package carries. A file named after a hierarchy (`free.pt.mbox.7z`) gives the first listed group
   below it (`free.pt.foo`).
4. The first group of the `Newsgroups:` header, except for a foreign article (below).

archive.org's collections hold one file per group, and a crossposted article is in the file of every
group it was posted to. Rules 2 and 3 put each copy into the group of its own file. With only rule 4,
every copy went to the first listed group (often a typo or a local group), which made thousands of
one-article groups and left the other groups without the article.

**Foreign articles** (`-foreign`, default `skip`). Some per-group dumps also hold articles of other
groups: `alt.global-warming.20141010.mbox.gz` holds articles with only `Newsgroups: de.rec.fotografie`.
They are nearly always in their own group's file as well, and rule 4 filed each one into a group the
input is not about, as a one-article batch with a commit of its own. With `-foreign skip` an article
of an input whose file name gives a group (rule 3, the archive date or file count cut off as for
`-group-from-name`) is skipped and counted as `foreign` when it lists neither that group nor, for a
file named after a hierarchy (`free.pt.mbox.7z`), a group below it. Articles that list the input's
group, crossposts included, are filed into it as before. `-foreign file` files foreign articles by
rule 4, as the versions up to 0.6.24 did.

- Only a file-name group with a dot counts: `alt.test.mbox.gz` and `free.pt.mbox.7z` do, a one-word
  name (`export.mbox`, `archive.mbox`, `g.mbox`) does not, because it is far more often a plain file
  name than a group, and taking it as one would skip every article of the input.
- The name a UAT package carries counts like the file name, and so does the name of a file inside a
  spool that is read as an mbox. A one-article file or an A-news batch in a spool gets no group from
  its name (a `misc/news.backup.mbox` holding one article is filed by its directory or rule 4).
- The directory of a disc image, `.tar.gz` or `-spool` article file (rule 2) never makes an article
  foreign: an article whose directory group is not listed still falls back to rule 3, then rule 4.
  Disc directory names can be cut short (ISO 9660) or laid out by hierarchy, and such an article may
  be the only copy on the disc. The name of the image, zip or `.tar.gz` itself gives no rule-3 group.
- `-group` and `-group-from-name` (rule 1) file every article into their group, foreign or not:
  `-foreign` has no effect with them (`mbox-import.sh` uses `-group-from-name`). Inputs whose name
  gives no group (only rule 4) are unchanged.
- A dotted file name that is no group makes every article of the input foreign: an archive suffix
  the name rule does not know (`alt.test.2014.mbox.gz`, `alt.test.part2.mbox`,
  `alt.test.20141010-1.mbox`) or a plain dotted name (`news.backup.mbox`). So when every article of
  an input that reached the group choice was skipped as foreign, and no article skipped earlier
  (as `binary`, `no-body`, `too-big` and so on) lists the name's group either (one stored, present,
  rejected or in error, or a skipped one that lists the group, shows the name is right; so does a
  message whose header was never read, one the mbox parser stepped over or a UAT message over
  `-max-article-size`, because it may be the group's own), the importer logs a
  `WARNING ... all N importable articles skipped as foreign` line and the input **fails**: it counts as
  an input error (exit code 1, also in a dry run), it is not renamed `.done`, and its row in the
  tracking database is `failed` with the reason `all articles foreign: the file name gives group
  "..."; check it or use -foreign file`. Import it again with `-foreign file` (the next run takes a
  failed row again without `-reimport`; `-reimport` is only needed for a copy an earlier version
  marked done).
  The same holds for a UAT archive, and for an mbox file inside a disc image, zip, `.tar.gz` or
  `-spool` directory: the warning names the spool and the mbox file, and the spool input as a whole
  fails (it is not marked done; its other articles are stored, and are `present` when it is imported
  again). An input with any other outcome for an article that reached the group choice is handled
  as before (done, unless it has errors), whatever share of it was foreign. A row with article errors as well names them first.

## Command Line Options

| Flag | Default | Meaning |
|------|---------|---------|
| `-data` | `./data` | go-pugleaf data directory (main DB, group DBs, history) |
| `-nntphostname` | (none) | Your NNTP hostname; required on the first run, later runs use the value stored in the database. It must resolve in DNS: the processor checks it at start |
| `-useshorthashlen` | `7` | Legacy short hash length (2-7). The value of the first run is stored in the database; later runs use the stored value and warn if it differs. No effect on the history index |
| `-history` | `true` | Maintain and use the message-id history index in `<data>/history` |
| `-history-init` | `false` | Allow creating a new empty v3 history index although group databases with articles exist. Without it an empty history directory beside groups with articles (most likely an unmounted history dataset) is refused at start. Use it for one start only, then remove it: kept in a unit file or script it disables that guard. Only for a deliberately empty history: convert an existing v2 index with `history-rebuild -v3-migrate`; without a v2 index, index the group databases with `history-rebuild -v3-migrate -v3-migrate-from-groupdbs`. No effect when the history directory already holds an index, or with `-history=false` |
| `-history-cache-mb` | `0` | SQLite page cache of the history index **per connection** in MiB; `0` = the default 8000 KiB. Each cache is private to its connection: the index has 16 files with up to 8 connections each, so the total can reach 128 × this value (a cache fills only as pages are read, and SQLite's `cache_size` is a soft limit). Sensible values are a few tens of MiB (`-history-cache-mb 64` can grow to 8 GiB in total). At most 4096; a larger value is clamped with a warning. Negative values are refused. No effect with `-history=false` |
| `-history-mmap-mb` | `0` | SQLite mmap size of the history index per connection in MiB; `0` = the default 16. This is the setting that **shares** memory: mapped pages are the kernel's page cache pages of the file, used by all connections and processes, so a larger mmap adds no private page cache per connection (only address space and page tables). On ZFS those pages sit in the Linux page cache on top of the ARC (the data is held twice), so for a ZFS-backed history the ARC size matters more and a large mmap may bring little. With a mapping, a disk I/O error on a mapped page, or a history file truncated or replaced while the importer runs (e.g. `history-rebuild` or a copy over the live files), ends the process with SIGBUS instead of an error return (SQLite behaviour). At most 2047 (SQLite's own compile-time limit is 2 GiB − 64 KiB per file); a larger value is clamped with a warning. Negative values are refused. No effect with `-history=false`. The start log shows the effective values: `[HISTORY] v3 index opened: ... page cache N KiB per connection, max C connections per file, mmap K MiB)` (a v2 index: `[HISTORY] page cache N MiB per connection (...), mmap K MiB per file (...)`) |
| `-sqlite-page-size` | `65536` | SQLite page size of the group databases this run **creates** (a new main database always gets 4096): a power of two from 4096 to 65536, best the recordsize of the ZFS dataset the group databases live in; it writes far less than 4 KiB pages (measured on recordsize 16K: 4 KiB pages 102 s / 8.2 GB written, 64 KiB pages 48 s / 4.5 GB, database 800 -> 498 MB; see [docs/sqlite-pagesize.md](../../docs/sqlite-pagesize.md)). Existing files keep their page size; `-convert-pagesize` rewrites group databases. The page caches are set in KiB, so the memory per connection does not depend on it |
| `-history-page-size` | `16384` | SQLite page size of the **v2** history files this run **creates** (a power of two from 4096 to 65536); a new v3 index always uses 16 KiB pages. For the history the page size matters little; 16 KiB pages were the fastest on a 64K dataset. Existing files keep theirs: convert them with `history-rebuild -convert-pagesize -history-page-size N` with every process stopped |
| `-convert-pagesize` | `false` | Rewrite a group database whose page size differs from `-sqlite-page-size` the first time the run opens it, before its writer uses it: `VACUUM` on a connection of its own, with its temporary copy in `<data>/db` (never in memory), so the file needs up to about twice its size in extra disk space while it runs. Only with exclusive access: when another process (web, NNTP server, another importer) has the file open, the group is skipped, logged once and tried again the next time the run opens it. A failure (disk full, I/O error) leaves the database as it was (VACUUM is atomic) and the import goes on. Each conversion logs `[DATABASE] page size of group '...' converted 4096 -> 65536: <bytes before> -> <bytes after> bytes in <duration>`. The history index is not converted here: use `history-rebuild -convert-pagesize` with every process stopped |
| `-convert-pagesize-min-mb` | `64` | With `-convert-pagesize`: leave group databases smaller than this many MiB as they are; they are only counted in the shutdown log line, not listed. Every table and index takes at least one page, so a small database grows with large pages (an empty one from about 151 KB to about 2.2 MB with 64 KiB pages), and most groups are small. `0` converts every size |
| `-convert-pagesize-max-mb` | `1024` | With `-convert-pagesize`: leave group databases larger than this many MiB as they are (logged once); `0` = no limit. The writer of a group waits while its file is converted, so this bounds the wait. Convert the large ones offline with `recover-db -convert-pagesize` |
| `-group` | (none) | File every article of the run into this group (see [Target group](#target-group)) |
| `-group-from-name` | `false` | File every article of an input into the group named by the input's file name: the base name cut before the first `.mbox`, `.bag` or `.usenet` (`de.comm.foo.mbox.gz` becomes `de.comm.foo`, `pl.comp.lang.c.usenet.xz` becomes `pl.comp.lang.c`); a dump date or a file count right before the suffix is cut off as well, as archive.org's collections name their files (`0.akita-inu.20140617.mbox.gz` and `pitt.mac-users.(9).mbox.7z` become `0.akita-inu` and `pitt.mac-users`). A file whose name gives no valid group is an input error. Without the flag the file name's group is still preferred for the articles that list it (see [Target group](#target-group)). A disc image or `-spool` input ignores the flag (it holds many groups; one log line says so). Not together with `-group`. This is what `mbox-import.sh` in the repository root uses for a directory of per-group archives |
| `-foreign` | `skip` | What happens to an article of an input whose file name gives a group or hierarchy (with a dot) when it lists neither that group nor a group below it: `skip` (counted as skipped `foreign`) or `file` (into the first group of its `Newsgroups:` header, the behaviour up to 0.6.24). No effect with `-group` or `-group-from-name`, on a name without a group, or for the directory of a spool article (see [Target group](#target-group)). Another value is a command-line error |
| `-disc-reader` | `auto` | How a disc image is read: `mount` (`fuseiso` for `.iso`/`.cdr`, `squashfuse` for `.sqsh`, read in place), `7z` (unpack into `-tmpdir`), `auto` (mount when possible, else 7z), see [Disc images and news spools](#disc-images-and-news-spools) |
| `-pprof` | (off) | Debug: serve `net/http/pprof` on this address (`127.0.0.1:6061`) with block and mutex profiling on |
| `-7z` | `7z` | Program used to unpack `.7z` and `.usenet.7z` inputs (name in `PATH` or a full path); also unpacks `.usenet.xz` when `-xz` is not found |
| `-zstd` | `zstd` | The zstd program (name in `PATH` or a full path), needed for every UAT input (`.usenet`, `.usenet.xz`, `.usenet.7z`) |
| `-xz` | `xz` | Program used to unpack `.usenet.xz` inputs; when it is not found, 7-Zip (`-7z`) is used with `-txz` |
| `-skip-uat` | `false` | Never open or import a UAT archive (`.usenet`, `.usenet.xz`, `.usenet.7z`, also with a trailing `.done`), whichever way it was given: a positional file, a directory entry, a `-spool` argument or a file of `-from-iafetch`. The skipped archives are counted once per scan as `skip-uat=N` in the `tracking: not imported:` line (and, with `-from-iafetch`, in the `scan N: … planned input(s)` line); they get no row in the tracking database, so a later run without the flag still imports them. For a host whose UAT groups come from elsewhere (the fetcher) |
| `-tmpdir` | (system temp dir) | Where `.usenet.xz`, `.usenet.7z` and disc image inputs are unpacked, into a private subdirectory that is removed afterwards, and where the zstd dictionary is written. A `.usenet.xz` or `.usenet.7z` needs free space there for its whole unpacked `.usenet` file; a disc image for its whole unpacked contents (`utzoo.sqsh`: 5.2 GB in 2.08M files) |
| `-spool` | `false` | Read a positional **directory** or **`.zip`** input as a news spool (one article per file) instead of scanning the directory for `*.mbox*` files: one input per argument, walked article by article like an unpacked disc image. Disc images (`.iso`, `.cdr`, `.sqsh`, `.img`) are read that way without the flag. Not together with `-from-iafetch` (which has no positional inputs). With `-spool` **every** `.zip` argument is a spool, so import mbox zips in a run of their own. See [Disc images and news spools](#disc-images-and-news-spools) |
| `-dry-run` | `false` | Parse, check and count only: no database is opened, no input is renamed; the processor's article-only checks run with the default crosspost limit (9), nothing is looked up as `present` (see [Dry run first](#dry-run-first)). With `-drop-empty-groups`: list only, the main and group databases are opened read-only |
| `-keep-binary` | `false` | Import yEnc binary articles (`=ybegin`) instead of skipping them |
| `-mark-done` | `true` | Rename a fully imported input to `INPUT.done` (see below) |
| `-strict-msgid` | `false` | Require Message-IDs that pass go-pugleaf's own validator instead of the lax mbox2nntp rules |
| `-max-article-size` | `1048576` | Skip articles larger than this many bytes, header and body, counted as `too-big` (mbox2nntp's 1 MiB cap); `0` = no limit. A bigger mbox article is read past without being held in memory; for UAT inputs the reader skips it |
| `-commit-timeout` | `30m` | How long to wait, per input, until the batch writer has committed its articles; `0` = no limit |
| `-parallel` | `1` | Inputs imported at the same time (1-32). Each worker takes the next input in the given order; the summary keeps that order. Every worker still hands its articles to the one batch writer, so more workers mostly help with many small inputs or slow unpacking |
| `-workers` | `GOMAXPROCS` (the usable CPUs, a container limit included), at most 8 | Goroutines that parse and check the articles of **one** input (1-64): the header checks and rewrite, the target group, building the article and the processor's article-only checks. One goroutine per input still hands the articles to the processor in file order, as with `-workers 1`. `1` = the reader does it all, as before the flag existed. See [Throughput](#throughput) |
| `-max-batch` | `1000` | Articles the batch writer commits per group database transaction (100-10000). Smaller batches commit sooner and hold less in memory; larger ones are faster on big inputs |
| `-max-queue` | `0` | Articles the batch writer may hold queued over all groups (16-100000) before it stops taking more. `0` sizes it from the other two flags: twice `-parallel` × `-max-batch`, at least 1280 (so `-parallel 4` gives 8000). See [Throughput](#throughput) |
| `-no-threading` | `false` | Store the articles without threading them: the batch writer skips the `threads` and `thread_cache` rows and `reply_count`. Faster for bulk imports; the web view lists the new articles in threads only after `recover-db -rebuild-threads` (or `-reorder-by-datesent`) for each imported group. See [Throughput](#throughput) |
| `-trackdb` | (none) | The [tracking database](#tracking-database). Empty means `<data>/cfg/mbox-import.sq3`; `off` turns the tracking off (the behaviour of the versions before it existed). A dry run never opens it, and a run with nothing to import does not create it |
| `-reimport` | `false` | Import an input the tracking database knows as done again (it is read once more; its articles are then counted as `present`) |
| `-log-db` | `true` | Write the log output of the run into the `log` table of the tracking database as well |
| `-log-keep-runs` | `0` | At start, delete the `log` rows of all but the newest N runs (`0` = keep all). N counts the run doing the deleting, so `-log-keep-runs 1` keeps only this run's lines. The `runs` and `inputs` rows are never deleted |
| `-status` | `false` | Print what the tracking database knows and exit, importing nothing (no input argument needed) |
| `-json` | `false` | Print `-status` as JSON |
| `-from-iafetch` | (none) | Take the inputs from the download database of mbox2nntp's `iafetch` at this path instead of positional arguments; see [Importing an archive.org mirror](#importing-an-archiveorg-mirror). The database is only read. Not together with positional inputs, and not with `-trackdb off` (except in a dry run, which opens no database at all) |
| `-from-iafetch-base` | (none) | iafetch's working directory: a relative `files.path` of its database is resolved against it. Needed when iafetch ran with a relative `-o`; it is never guessed. Only with `-from-iafetch` |
| `-verify-md5` | `false` | Hash an input and compare it with the md5 iafetch recorded, after the run has taken the input and before it reads it: a file the tracking database knows as `done`, or one another run holds, is never hashed. A mismatch is no error: the input becomes `pending` with the reason `md5-mismatch`, its sum is remembered (`md5_seen`) and the file is not hashed again while it is unchanged. A row without a recorded md5 cannot be checked and is logged and imported. Only with `-from-iafetch` (nothing else records an md5) |
| `-follow` | `0` | After the inputs of a scan are done, wait this long and scan iafetch's database again, until SIGINT/SIGTERM stops the run. `0` means one scan. Only with `-from-iafetch`; ignored in a dry run |
| `-drop-empty-groups` | (none) | Cleanup instead of an import: delete the groups named in this file (one per line) that have no articles; see [Dropping empty groups](#dropping-empty-groups). Honours `-dry-run`. Needs an explicit `-data`. Not together with inputs, `-from-iafetch` or `-status` |
| `-force-stale-runs` | `false` | With `-drop-empty-groups` only: take the unfinished runs of the tracking database that are not alive on this host (another host, a killed or crashed importer) as dead instead of refusing. A run still alive on this host is always refused |
| `-help` | | Print the usage and exit |

Positional arguments are the inputs; at least one is required (except with `-status` and
`-from-iafetch`, which bring their own).

## Inputs

| Input | How it is read |
|-------|----------------|
| `NAME.mbox`, `NAME.bag` | the file itself |
| `NAME.mbox.gz` | gzip, streamed (concatenated gzip members are read as one stream) |
| `NAME.mbox.zip` | zip: the first member named `*.mbox` or `*.bag`, else the only member, streamed |
| `NAME.mbox.7z` | the installed 7z program (`-7z`): `7z x -so -bd -r -- ARCHIVE '*.mbox' '*.bag' '*.MBOX' '*.BAG'` (members in subdirectories too, concatenated in archive order), streamed from its standard output |
| `NAME.usenet` | a [UAT archive](#uat-archives), one newsgroup per file: the messages are decompressed by one run of the zstd program (`-zstd`) over the whole message store |
| `NAME.usenet.xz` | a UAT archive compressed with xz, as published on [usenet.nereid.pl](https://usenet.nereid.pl/): unpacked with `xz -dc -- ARCHIVE` (`-xz`; if xz is not found, `7z e -so -bd -txz -- ARCHIVE`) to `NAME.usenet` in a private subdirectory of `-tmpdir`, then read like `NAME.usenet` |
| `NAME.usenet.7z` | a UAT archive in 7z, as published on archive.org ([`usenet-uat-pc-games`](https://archive.org/details/usenet-uat-pc-games)): the entry `NAME.usenet` is unpacked with the 7z program (`-7z`) to a private subdirectory of `-tmpdir`, then read like `NAME.usenet` |
| `IMAGE.iso`, `IMAGE.cdr`, `IMAGE.sqsh`, `IMAGE.img` | a [disc image](#disc-images-and-news-spools) holding a news spool: unpacked with the 7z program (`-7z`) into a private subdirectory of `-tmpdir` (`7z x -y -bd -bso0 -bsp0 -o<dir> -- IMAGE`), walked article by article, and the directory is removed again |
| `SPOOL.tar.gz`, `SPOOL.tgz` | a [news spool](#targz-spools) packed with tar and gzip (the textusenet and gmane archives): streamed through gzip and tar in one pass, never unpacked, and walked article by article; never read as an mbox |
| `DIR` | its files whose names contain `.mbox`, `.bag` or `.usenet` and do not end in `.done`, sorted by name; subdirectories are not entered |
| `DIR` with `-spool` | the directory itself is one input: a [news spool](#disc-images-and-news-spools), walked article by article (a mounted image, an unpacked tree) |
| `SPOOL.zip` with `-spool` | the zip itself is one input: a news spool read through `archive/zip`, nothing is unpacked |

A missing path, an archive that cannot be opened or unpacked, a 7z program that cannot be found and
an archive without an mbox member are input errors: the input is reported, the other inputs are
still imported, and the run exits with code 1. An empty (0-byte) mbox input counts as fully imported.
A non-empty input that is not an mbox is an input error too. A 7z that fails only at the end (for
example a CRC error) leaves the articles already imported in place and the input is not marked done.

A disc image whose 7z run fails (not an image, a format this 7z cannot read, a truncated image, no
space in `-tmpdir`) is an input error too, and so is a `.zip` spool that cannot be opened and a
spool that holds no article at all; the unpack directory is removed in every case. 7-Zip warnings
(exit 1) and the symbolic links it refuses (exit 2, `Dangerous link path was ignored`) are not
failures, see [Disc images and news spools](#disc-images-and-news-spools). A disc image is an input only when it is named on the command line or comes
from `-from-iafetch`: a directory scan still looks for mbox files, not for images.

A `.tar.gz` spool that is not gzip, a gzip or tar error anywhere in it (a truncated or corrupt
archive, a bad tar header, a gzip checksum error at its end) and data other than zero padding
after the end of the tar (a second archive) are input errors as well: the input is not marked
done, the members read before the error stay imported, and an article member the error cut short
is never stored. The same rules as for a
disc image hold otherwise; like an image, a `.tar.gz` is an input only when it is named on the
command line or comes from `-from-iafetch`.

For UAT inputs these are input errors as well: a zstd program that cannot be found (checked before
anything is unpacked), an xz or 7z that cannot be found (for `.usenet.xz`: neither of them), fails
or writes nothing, a `.usenet.7z` without the entry `NAME.usenet`, a file that is not a UAT archive
(an empty, 0-byte UAT input included), and a zstd failure or size mismatch while the messages are
read. An archive that fails mid-way is not marked done; the articles already handed to the
processor stay stored.

### Programs needed

| Input | Programs |
|-------|----------|
| `.mbox`, `.bag`, `.mbox.gz`, `.mbox.zip` | none |
| a `-spool` directory or `.zip`, a `.tar.gz`/`.tgz` spool | none |
| `.mbox.7z` | 7-Zip (`-7z`) |
| `.iso`, `.cdr`, `.sqsh`, `.img` | 7-Zip (`-7z`); a build that reads squashfs is needed for `.sqsh` (the `7zip`/`7zz` packages do, the old `p7zip` may not: `7z l utzoo.sqsh` says) |
| `.usenet` | zstd (`-zstd`) |
| `.usenet.xz` | zstd, and xz (`-xz`) or else 7-Zip (`-7z`) |
| `.usenet.7z` | zstd and 7-Zip (`-7z`) |

On Linux: the `zstd` package; the `xz-utils` package (Debian, Ubuntu) or `xz`; the `7zip` package
(Debian 13+, recent Ubuntu; on older releases `p7zip-full`, or pass `-7z 7zz`).

## What happens to an input

The inputs are imported in the order given (a directory in name order): one after the other, or
with `-parallel N` by N readers that each take the next input, every reader handing its articles to
the processor. At the end of an input the importer waits until the batch writer has committed that
input's articles (bounded by `-commit-timeout`; the wait counts only the input's own articles, so
with parallel inputs another input's articles of the same group neither end it nor fail it) and
logs the summary line. The log lines of parallel inputs interleave; each carries its `file=`.

### Throughput

Within one input, `-workers N` goroutines parse the articles (the header checks, the header
rewrite, the target group, building the article and the processor's article-only checks) while
the reader goes on reading and unpacking. One goroutine per input takes the parsed articles in
file order and does the rest as before: the counts, the group, the duplicate lookup, the history
reservation and the hand-over to the batch writer. A shutdown signal drops the articles not
handed over yet (they are not counted as read, and the input is not marked done). `read`,
`skipped` and `parser-skipped` of a stopped input end where the hand-over stopped, as with
`-workers 1`; `near-misses`, the file counts of a spool and the `re-encoded-fields` line of a
UAT input may include what was read ahead.

The duplicate lookup ("is this Message-ID already in its target group?") does not wait for the
hand-over goroutine: with `-workers 2` or more the parsed articles are collected per target group
in batches of up to 128 Message-IDs, and N lookup goroutines check one batch per query, several at
once, while the hand-over goroutine goes on in file order with the answers. Re-reading an archive
whose articles are mostly present no longer does one database read per article on one goroutine.
For that the hand-over goroutine holds up to 256 × N parsed articles (at most 4096), and never
more than about 64 MiB of them, besides the queue below. Two side effects:

- A target group is created when its first article is queued for the lookup, before that article
  is handed over. After a shutdown signal the articles still waiting are dropped, so such a group
  can stay without articles (as it could before when the signal came during the history
  admission wait).
- The answer of a batch can be a little older than a lookup at hand-over time. A second copy of
  an article (from another `-parallel` input, or far back in the same input) whose first copy was
  committed in between then counts as `stored` instead of `present`. Only the count differs: the
  article is never stored twice. Copies close together in one input (within 4 × the look-ahead)
  are looked up again at hand-over time and count as before.

Memory: each input holds at most 4 × N + 2 articles read ahead (a queue of 4 × N, the article
the hand-over goroutine is at and the one the reader is queueing; the articles the workers parse
are among them), plus the duplicate-lookup look-ahead above (at most about 64 MiB per input), on
top of what the batch writer holds (`-max-queue`). Each one is a whole
article, up to `-max-article-size` (1 MiB by default; with `-max-article-size 0` there is no
limit per article). This multiplies with `-parallel`: `-workers 64` can hold 258 articles per
input, several hundred MiB with large articles, and `-parallel 4` four times that.

`-parallel` splits the work across inputs, `-workers` within one; on a large single archive (a
gmane `.tar.gz`) `-workers` is the one that helps. `-workers 1` reads, parses and hands over in
one goroutine. The default follows `GOMAXPROCS` (at most 8), which honours a container's CPU
limit; set `-workers` to override it.

The batch writer writes each group on its own: as soon as `-max-batch` articles are queued for
it, when its oldest queued article has waited 3 seconds, or when the end of an input waits for
it (commit barrier). The total across groups never triggers a write: the writer brakes the
readers when the total reaches 80 % of `-max-queue` and resumes at 20 %, and the 3-second rule
writes the waiting groups meanwhile. The default `-max-queue 0` sizes the queue for multiple
full batches. A lower explicit limit uses less queue memory when backlogged, and the readers
then wait for the 3-second rule more often. Each queued article is held in full.

With history enabled, readers reserve capacity in a separate 20,000-operation history budget
before sending articles to the batch writer. Committed articles enter history with their assigned
group and article numbers. The history writer releases capacity after each flush. Raising
`-max-queue` leaves the history budget at 20,000. If a history write fails and the writer can
shut down normally, the importer logs the error and exits with an error status.

Threading costs most of a batch in a large group: a parent lookup per reply, the `threads`
rows, the reply counts and the rewrite of each touched thread's `thread_cache` row. A bulk import
can skip it with `-no-threading` and build the threads afterwards, once per group and after the
importer has finished writing into that group:

```bash
recover-db -data /path/to/data -force -rebuild-threads -group gmane.linux.kernel
```

`-reorder-by-datesent` rebuilds the threads of the reordered group as well, in the new
`<group>.db.new` file it writes (swapped in by hand with the services stopped). Until then the
articles are stored, counted and served over NNTP, but the web view does not list them in
threads.

The input is renamed to `INPUT.done` when all of these hold:

- every article that was not skipped or rejected was stored or was already present in its target
  group,
- the parser reached the end of the file (it did not stop early and nothing was left unread),
- no article failed with an error, the archive unpacked cleanly (7z exit status) and the commit
  wait finished.

For a UAT input, "the parser reached the end of the file" means that zstd ran through the whole
message store without an error or a size mismatch. The archive given on the command line is what
gets renamed (`X.usenet.xz` becomes `X.usenet.xz.done`); the copy unpacked into `-tmpdir` is always
removed, whether or not the input was marked done.

For a news spool input it means that the walk reached the end of the tree **and found at least one
article**: a spool that was walked and held no article (an empty tree, the wrong directory, an
image whose spool is somewhere else) is an input error and is not marked done, because an input
that is silently marked done is never looked at again:

```
[MBOX-IMPORT] input error: file="…/NN_1992_16.iso": no articles in the spool (files=1842 not-article=1842)
```

A **disc image** is renamed like any other input (`NN_1992_16.iso` becomes `NN_1992_16.iso.done`),
and its unpack directory under `-tmpdir` is removed in every case (success, input error, signal). A
**spool directory** (`-spool DIR`) is **never** renamed — it is a tree, often a mount point, not the
thing that was imported — and one line says so; only the [tracking database](#tracking-database)
remembers it, by its path and the directory's **own** modification time (its recorded size is 0).
A file added deeper in the tree does not change that, so a second run of the same directory is
"already imported": import it again with `-reimport`. One line per spool directory input says so.
A `-spool SPOOL.zip` is a file and is renamed, and tracked by size and mtime, like any other input.

Skipped and rejected articles do not block the rename: they are counted and logged, and a second
run would skip them again. Nothing is ever renamed in a dry run or with `-mark-done=false`. An input
whose name already ends in `.done` (a re-run of a renamed input) keeps its name, and an existing
`INPUT.done` is never replaced (the input is then logged as not marked done). An input
that is not marked done is logged with its counters; an unread rest or a stuck parser is not an
error by itself, article errors and a failed commit wait are (exit code 1). With the
[tracking database](#tracking-database) on, an unread remainder or an early parser stop leaves
the input eligible for retry. A refused rename of a fully imported input still records it as done.

Exit codes:

| Code | Meaning |
|------|---------|
| `0` | every input was read without an article error (marked done or not, see the log; also when there was nothing to import) |
| `1` | an input could not be opened or read (open, unpack, 7z exit status, close or rename error; for a UAT input also a missing zstd, a zstd failure or a size mismatch; for a disc image a failed `7z x`, for a spool a failed walk), an article could not be stored (`errors` > 0), the commit wait failed, or every importable article of an input (or of an mbox file in a spool) was skipped as `foreign`; a database/processor/hostname error, or the tracking database could not be opened; `-drop-empty-groups`: see [Dropping empty groups](#dropping-empty-groups) |
| `2` | bad command line (unknown flag, no input, invalid `-group` name, `-group` with `-group-from-name`, `-foreign` other than `skip` or `file`, `-spool` with `-from-iafetch`, `-useshorthashlen` outside 2-7, negative `-commit-timeout`, `-parallel` outside 1-32, `-workers` outside 1-64, `-max-batch` outside 100-10000, `-max-queue` outside 16-100000, negative `-max-article-size`, negative `-log-keep-runs`, `-status` with `-trackdb off`, `-drop-empty-groups` with inputs, `-from-iafetch` or `-status` or without an explicit `-data`, `-force-stale-runs` without `-drop-empty-groups`, `-from-iafetch` with positional inputs or with `-trackdb off`, negative `-follow`, `-from-iafetch-base`/`-verify-md5`/`-follow` without `-from-iafetch`, and the first scan of `-from-iafetch` failing: a database that cannot be read or a relative path without `-from-iafetch-base`) |
| `130` | stopped by SIGINT/SIGTERM while an input was being imported. A signal that reaches a `-follow` run between two inputs ends it with `0`: while it waits for the next scan, while it scans, and while it was hashing an input for `-verify-md5` (that input is left `stopped` in the tracking database) |

## Tracking database

Every run that imports something writes to one SQLite file, `<data>/cfg/mbox-import.sq3` by default
(`-trackdb PATH` for another one, `-trackdb off` for none). It is the importer's memory of what it
has seen, independent of the `INPUT.done` rename:

| Table | Holds |
|-------|-------|
| `runs` | one row per run: start and end, version, host, pid, boot id and process start time, the command line, the exit code and the totals |
| `inputs` | one row per input path: source (`cli` or `iafetch`), item identifier and file name, size, mtime, md5, the sum `-verify-md5` read when it did not match (`md5_seen`), status, reason, target group, the counters of the last import and the first/last run that saw it |
| `log` | the log lines of the runs (without the logger's own date and time: the `ts` column holds that), with their run id and, where the line names a file, its input id |

The `path` of an input row is absolute: a positional input is made absolute and cleaned before it is
recorded, so the same file given as `./g.mbox` and as `/archive/g.mbox` is one row, and an input
given twice in one command line is imported once.

A **news spool directory** (`-spool DIR`, a mount point included) is one input row like a file, but
a directory has no size and no content hash to compare: its row keeps size `0` and the directory's
**own** modification time, so a rerun of the same directory is "already imported" even when files
were added deeper in the tree. Use `-reimport` for such a tree, or a fresh mount point per image.
Disc images and `-spool SPOOL.zip` are ordinary file rows (size, mtime, and the md5 of
`-verify-md5`).

The schema version is the file's `PRAGMA user_version` (currently `1`); a file written by a newer
importer is refused instead of being changed. The database is opened in WAL mode with a 30 second
busy timeout, and every transaction is a `BEGIN IMMEDIATE`.

An input row has one of these states:

| Status | Meaning |
|--------|---------|
| `pending` | known, not imported yet. With `-from-iafetch` also a file the importer could read but will not read now: `reason` is `missing` (recorded, not on disk), `size-changed`, `stat-error` or `md5-mismatch`/`md5-error` (`-verify-md5`). Every scan looks at these again |
| `importing` | a run holds it right now |
| `done` | imported |
| `failed` | an input error, article errors or a failed commit wait; `reason` says which. The next run (the next start of the importer) reads it again |
| `stopped` | SIGINT/SIGTERM ended the import of this input |
| `unsupported` | the importer cannot read this file at all; `reason` says why (`tar`, `txt`, `ufs`, `xml`, `torrent`, `csv`, `unsupported-suffix`). These are final: no scan tries them again. Disc images (`iso`, `sqsh`, `img`, `cdr`) were in this list until the importer learned to read them |

**An input is imported once.** At the start of an input the run compares the file with its row: a
row that is `done` for the same size and mtime (and the same md5, when the row and the source both
know one) means the file was imported before. It is not read again and counted in one line per run:

```
[MBOX-IMPORT] tracking: not imported: already-imported=2 pending=1 unsupported=5 held-by-another-run=0
```

A file that changed (another size or mtime) is imported again; its articles that are already in the
group are counted as `present`. `-reimport` ignores the done state and reads every input again.

**One run reads the same file once.** With `-follow` a later scan of the same process leaves an
input alone that an earlier scan has read: a `failed` one too, and with `-reimport` a `done` one.
It is counted as `already-imported` as well, whatever its status; `-status` shows which failed. Only
a changed file is read again; a failed input is tried again by the next run.

**The rename is no longer the only memory.** `-mark-done` keeps its default and its meaning, but
with the tracking database on, a rename the file system refuses (`permission denied`) is logged once
for that input and is **not** an input error any more, because the database holds the state:

```
[MBOX-IMPORT] file="…" not marked done: rename …: permission denied
[MBOX-IMPORT] file="…" rename not permitted: the tracking database holds the import state
```

That is what an archive.org mirror written by another user needs. With `-trackdb off` such a rename
is an input error and the run exits 1, as before. An existing `INPUT.done` is no error either way.

**A crashed run** leaves its inputs in `importing`. The next run marks them `failed` with the reason
`interrupted` and imports them again, unless the run that holds them is really still running. That
test is identity-aware, not just a pid test: the `runs` row has to have no end time, the same host
name, the same kernel boot id (`/proc/sys/kernel/random/boot_id`, so a pid from before a reboot
never counts) and the same process start time (field 22 of `/proc/<pid>/stat`, so a pid the kernel
handed out again does not count either). Only where `/proc` gives neither value does it fall back to
asking whether the pid exists. An input a live run holds is left to that run and counted as
`held-by-another-run`, so two importers on one tracking database never import the same input. There
is no lock file. A run that is already going (`-follow`) makes the same test when it reaches a held
input: when the other importer has ended or was killed meanwhile, it takes the input and logs
`tracking: takes input "…" from run 7 on host "…"`.

An unfinished run of **another host** cannot be checked from here (the tracking database may sit on
a shared file system), so its inputs stay `importing` and are skipped. `-reimport` takes such a row
away from it and logs one line per row:

```
[MBOX-IMPORT] tracking: -reimport takes input "…" from run 7 on host "arc1-ca"
```

A row that a run of this host is holding right now is never taken, not even with `-reimport`. If a
row is stuck in `importing` and `-reimport` is not what you want, clear it with sqlite3:

```bash
sqlite3 data/cfg/mbox-import.sq3 \
  "select i.id, i.path, i.last_run, r.host, r.pid, r.finished from inputs i
     left join runs r on r.id = i.last_run where i.status = 'importing';"
# the run above is really gone: let the next importer read these inputs again
sqlite3 data/cfg/mbox-import.sq3 \
  "update inputs set status = 'failed', reason = 'cleared by hand' where status = 'importing';"
# or close the run that holds them, so the next run's sweep does it
sqlite3 data/cfg/mbox-import.sq3 \
  "update runs set finished = datetime('now') where id = 7 and finished is null;"
```

**The log in the database.** With `-log-db` (the default) the whole log output of the process — the
importer's lines, the processor's and the database's alike — also goes into the `log` table: the
writer puts every line on a buffered channel (10000 lines) that one goroutine inserts in batches
(1000 lines or one second per transaction) and that stops with the run. It never slows the import
down: when the channel is full the line is dropped and counted, and the count is written as the last
log row and printed at the end. Nothing is deleted by itself; `-log-keep-runs N` deletes the log rows
of older runs at the start of a run (a line is about 100 bytes, so even a very large import is a few
GB at worst). `-log-db=false` keeps the `runs` and `inputs` rows and writes no log lines.

**`-status`** prints what the database knows and imports nothing (exit 0, also when there is no
database yet). `-status -json` prints the same as JSON for scripts:

```
$ mbox-importer -data ./data-test-mbox -status
tracking db: data-test-mbox/cfg/mbox-import.sq3
inputs by status:
  done                1       633 B
last run: id=3 started=… finished=… version=… exit=0 inputs=0 read=0 stored=0 present=0 skipped=0 rejected=0 errors=0
log rows: 136
```

It lists the inputs per status with their byte count, the last 10 failed inputs with their reason,
the totals of the last run and the number of log rows.

## Importing an archive.org mirror

`-from-iafetch DB` takes the inputs from the download database of mbox2nntp's `iafetch`
(`../mbox2nntp/cmd/iafetch`, `-db`, default `iafetch.sqlite`) instead of from positional arguments:
every row of its `files` table is one planned input, in the order the items were selected
(`items.ord`, then identifier and file name; rows whose item has no `ord` come last). iafetch writes
a `files` row only after the file's size and md5 matched archive.org's metadata and `FILE.part` was
renamed to `FILE`, so a recorded file is complete even while its item is still downloading — the
importer does not wait for the item's `status`.

On arc1-ca, where the ~10 TB mirror is downloaded into `/tank0/archive.org` while the import runs:

```bash
mbox-importer -data /tank0/go-pugleaf/data \
  -from-iafetch /tank0/archive.org/.iafetch/iafetch.sqlite \
  -tmpdir /tank0/go-pugleaf/tmp -parallel 4 -follow 10m
```

No `-group-from-name` here: every article of the mirror carries its `Newsgroups` header, the
message-id history stores each article once whichever file it comes from, and the disc images
(imported first) hold many groups anyway. `-tmpdir` is where the disc images are unpacked
(`-parallel 4` × the largest image: about 21 GB with `utzoo.sqsh`).

Run it as the user that owns the go-pugleaf data (`go-pugleaf`) in a `screen`, or from a oneshot
unit with a timer. Check iafetch's database file name before the first run, and whether iafetch ran
with an absolute `-o`: `files.path` is `filepath.Join(-o, identifier, name)` as iafetch got it on its
command line, so with a relative `-o` the paths are relative to iafetch's working directory and
`-from-iafetch-base DIR` has to name that directory. It is never guessed — a guessed folder is how
the wrong tree gets read — and a relative path without it ends the run before it starts (exit 2,
the message names the first such row).

**Nothing in the mirror is written.** iafetch's database is opened read-only
(`file:...?mode=ro&_busy_timeout=10000`), with one short query per scan, and it is closed again
before the import starts; iafetch keeps writing meanwhile. `-mark-done` is ignored with
`-from-iafetch` (one line in the log says so), so no input is renamed: the mirror's item folders
belong to the downloading user and a rename would make iafetch fetch the file again. The
[tracking database](#tracking-database) is therefore required — `-from-iafetch` with `-trackdb off`
is refused, because without it every scan would import every recorded file again. A dry run is the
exception: it imports nothing and opens no database, so `-dry-run -trackdb off` is allowed and
useful to see what a mirror holds.

**Read access to the whole database folder.** iafetch keeps its database in WAL mode, so a reader
needs the folder, the database file and its `-wal` and `-shm` files readable, not just the database
file; SQLite also wants to create or map the `-shm`. If the open or the first query fails, the error
says so:

```
iafetch DB "/tank0/archive.org/.iafetch/iafetch.sqlite": unable to open database file (the DB folder
and the -wal/-shm files next to the DB need to be readable: iafetch keeps the DB in WAL mode)
```

On arc1-ca the folder is `drwxrwsr-x mbox2nntp:archive` (setgid) and `go-pugleaf` is in the group
`archive`, so the files iafetch creates there are group-readable.

**Pending or unsupported.** An item holds much more than article archives, and a recorded file may
not be where iafetch put it any more. Both are recorded instead of being imported, and the two are
not the same:

| | Status | Reasons | On the next scan |
|---|--------|---------|------------------|
| the importer has no reader for the name | `unsupported` | `tar`, `ufs` (spool trees in formats 7z does not unpack for us), `txt` (OCR derivatives), `xml` (`_files.xml`, `_meta.xml`), `torrent`, `csv` (`NAME.mbox.csv.gz`, the offset index next to each `NAME.mbox.gz`), `unsupported-suffix` (everything else, among it the `.7z` of a raw `.bin`/`.cue` CD dump: it holds no `.mbox` member and no file system to walk) | nothing: they are listed for later tools, never imported |
| the file is not ready on disk | `pending` | `missing`, `size-changed`, `stat-error`, and with `-verify-md5` `md5-mismatch` or `md5-error` | tried again (a `md5-mismatch` that is unchanged is not hashed again) |

Supported names are the ones the importer reads anyway (`.mbox`, `.bag`, `.mbox.gz`, `.mbox.zip`,
`.mbox.7z`, `.usenet`, `.usenet.xz`, `.usenet.7z`, and the disc images `.iso`, `.cdr`, `.sqsh`,
`.img`), decided by the file's base name. A `.done` name is not an input, for an image either.
A scan reads iafetch's database only and looks at no file on disk: each file is checked (exists,
size as recorded) when a worker reaches it, so the first import starts right after the scan and a
missing file only shows up as `pending` in the totals. Every scan logs what it found and what it did
with it:

```
[MBOX-IMPORT] scan 1: 2613 planned input(s): supported=2498 pending=0 unsupported=115
[MBOX-IMPORT] scan 1: unsupported txt=38 xml=5 unsupported-suffix=72
[MBOX-IMPORT] scan 1 done: imported=2495 already-imported=0 pending=3 unsupported=115 held-by-another-run=0 md5-stopped=0 input-errors=0 read=… stored=… present=… errors=0
```

**The disc images come first.** Within a scan every image (`.iso`, `.cdr`, `.sqsh`, `.img`) is
planned before every other input, each half still in iafetch's own order (`items.ord`, then
identifier and file name). That is deliberate: the images hold the oldest articles of the mirror,
and unpacking one takes long enough that it should not wait behind thousands of mbox files. A
zipped spool such as `NN_1992_25.zip` is **not** detected automatically (its name looks like an
mbox zip): import it by hand with `-spool`, see
[Disc images and news spools](#disc-images-and-news-spools).

`-verify-md5` compares an input with the md5 iafetch recorded for it (iafetch verified it when it
downloaded it, so this is off by default: it reads the file a second time). The check happens
**after** the run has taken the input from the tracking database and before it reads it, so only a
file that is really going to be imported is hashed — an input that is already `done`, one another
run holds and an unsupported name such as an `_djvu.txt` are never read for a sum (a disc image is
supported, so it is hashed like any other input: that reads a multi-gigabyte file twice). A mismatch is not an input error: the row goes
back to `pending` with the reason `md5-mismatch` and the sum that was read in `md5_seen`, and one
line is logged:

```
[MBOX-IMPORT] file="…/usenet-foo/de.comm.foo.mbox.zip" md5 3f1a… does not match the recorded 9b7c…: not imported, pending for the next scan
```

The next scan does **not** hash that file again while it is unchanged (same size and mtime, the
same recorded md5, and the remembered sum still differs); it logs one line and leaves the row
pending. A re-download by iafetch (another recorded md5) or a replaced file (another size or mtime)
makes it hash again. A file that cannot be read for hashing becomes `pending`/`md5-error`, and a
`files` row without an md5 is logged once per scan and imported unchecked:

```
[MBOX-IMPORT] file="…" -verify-md5: the source recorded no md5: not checked
```

The hashing stops on SIGINT/SIGTERM between two 1 MiB chunks, so even a 5 GB input does not hold up
the shutdown; the input is then left `stopped` in the tracking database and the run still ends with
exit code 0, because nothing of that input was read.

**`-follow D`** keeps the importer going: after the inputs of a scan are done it waits `D`, scans
iafetch's database again and imports what is new (a file that was `pending` and is now readable
included; an input that failed is not tried again before the next start, unless its file changed).
The process is **one run** of the tracking database, whatever the number of scans: the
`runs` row holds the totals of all of them, and the summary lines above tell the scans apart. A scan
that fails (the database is unreadable for a moment) is logged, is **not** a scan of its own — it
gets no number and no summary line — and is tried again after the next wait; only the first scan can
end the run. SIGINT/SIGTERM while it waits, while it scans or while it hashes an input for
`-verify-md5` ends the run with exit code 0 (no input was in progress); inside an input it ends it
with 130 as usual. Without `-follow` there is exactly one scan. An empty database at start is fine:
the run keeps the tracking database and waits for iafetch to record its first file.

`-status` shows what is left to do, including the formats that need other tools:

```bash
mbox-importer -data /tank0/go-pugleaf/data -status
```

## What is stored

- **One group per article.** The target group follows [Target group](#target-group): `-group NAME`,
  the input's own group when the article lists it, else the first group of the article's
  `Newsgroups:` header (a foreign article is skipped with `-foreign skip`). Crossposts are not processed: the article is filed in that one group
  only, which is how the fetcher's bulk mode works. Missing groups are created (active) on the fly,
  but only for an article that passed the processor's bulk checks (see **Rejected** below): an
  article these checks refuse creates no group and no group database. A group can still stay
  empty when the processor fails after it was created for another reason (no group database
  could be opened: counted as an error) or when a broken article passes every check (a glued
  `Newsgroups:` with no duplicate header after it).
- **Header rewrite** before the article is handed to the processor:
  - `Xref:`, `Expires:`, `X-Mbox2nntp-Format:` and stray `From ` lines (with their continuation
    lines) are dropped;
  - NUL, backspace and tab characters become spaces;
  - lines without a colon (that are not continuations) and empty headers without a continuation
    are dropped; `Key:value` and `Key :value` are repaired to `Key: value`;
  - the `Message-ID:` header is reduced to one line `Message-ID: <msgid>` (added if it was lost);
    the ID comes from the first `Message-ID:` field; in lax mode a field holding several IDs
    (`<a@b> <c@d>`) is cut to the first, as in mbox2nntp v0.3.2;
  - a broken `Date:` line from some Google Groups headers is dropped (`isBadDateLine`, as in
    mbox2nntp);
  - `Path:` is kept as in the file; the processor prefixes it with the local hostname
    (`-nntphostname`).
- **Bodies are stored as in the file.** `>From ` lines are left untouched, line endings are
  normalised, trailing empty lines are removed. Dot-stuffing is added by the NNTP server on output.
  The exception are articles written by mbox2nntp's exporters (`uatexport`, `ncexport`, v0.3.0+):
  their header ends with `X-Mbox2nntp-Format: mboxrd`, and they are quoted mboxrd, so one `>` is
  taken off every header and body line that starts with `>`s followed by `From ` or `#! rnews `
  (old archive mboxes are not quoted: there a `>From ` line is part of the article as posted).
- **Already present** articles (the Message-ID is already in the target group) are counted as
  `present` and not processed again. The lookup runs after the processor's bulk checks, so an
  article stored by an older version that the checks refuse now (a control message, for example)
  counts as `rejected`, not as `present`, when it is read again. Its stored copy is not touched.
- **Threading uses `References:` only.** A reply that is imported before its parent gets no thread
  root. Import the files of a group in chronological order (archive mbox files usually are);
  `recover-db -data <dir> -group NAME -rebuild-threads -force` rebuilds the thread relationships
  later.

## Skip reasons

Skipped articles are counted per reason in the summary line.

| Reason | The article ... |
|--------|-----------------|
| `no-msgid` | has no Message-ID |
| `bad-msgid` | has a Message-ID that fails the check (lax by default: `<...>` without whitespace after the mbox2nntp repairs; `-strict-msgid`: go-pugleaf's validator) |
| `no-body` | has an empty body (for example a cancel) |
| `binary` | is a yEnc binary (`=ybegin`) and `-keep-binary` is not set |
| `no-date` | has no `Date:` header |
| `no-subject` | has no `Subject:` header |
| `too-many-headers` | has more than 256 header lines |
| `no-newsgroups` | has no `Newsgroups:` header |
| `bad-group` | has a first group in `Newsgroups:` that is not a valid group name (no fallback to a later group) |
| `too-big` | is larger than `-max-article-size` (header and body; UAT: the stored message size) |
| `foreign` | lists neither the group its input's file name gives nor a group below it (`-foreign skip`, the default; see [Target group](#target-group)) |

With `-group`, the first group is not looked up, so `bad-group` does not apply. `no-newsgroups`
still applies, because the processor requires the header.

**Rejected** articles passed the importer's checks but failed the processor's bulk checks: more than
9 groups in `Newsgroups:`, no valid group name at all in `Newsgroups:` (only possible with
`-group`), an empty `From:`, a `Date:` that cannot be parsed or lies more than 24 h
in the future, or a duplicate core header (`Date`, `From`, `Message-ID`, `Newsgroups`, `Path`,
`Subject`), a control message (`Control:` header) or a NUL in the body. Each rejection is logged
with the processor's error (`[MBOX-IMPORT] rejected msgid=… group=…: rejected: …`) and its
Message-ID is remembered in the history index, like the fetcher does. The importer runs these
checks (`processor.CheckBulkArticle`) before it creates the target group, so a rejected article
creates no group (the cases above that can still leave an empty group remain); the versions up
to 0.6.20 created the group first (see [Dropping empty groups](#dropping-empty-groups)).

## Dropping empty groups

Up to version 0.6.20 the importer created the target group before the processor checked the
article, so every group that only ever saw rejected articles (cancel and newgroup control
messages, `comp.sys.cbm.ctl`, truncated articles with the next message's `From ` line glued onto
`Newsgroups:`) stayed behind empty. `-drop-empty-groups FILE` deletes them again:

```bash
# FILE: one group name per line, blank lines and lines starting with # are ignored
mbox-importer -data /path/to/data -dry-run -drop-empty-groups empty-groups.txt   # what would go
mbox-importer -data /path/to/data -drop-empty-groups empty-groups.txt
```

- A listed group is deleted only when its `newsgroups` row exists with `message_count` 0 (or NULL)
  **and** its group database has no article (it is opened read-only; a missing file counts as
  empty). Every other listed group is skipped and logged with the reason (`no newsgroups row`,
  `message_count=…`, `group database has articles`, `… pending history trims`); groups not in the
  list are never looked at. A group database with an article is never removed.
- **Pending history trims:** `expire-news -trim-history` keeps the Message-IDs of expired articles
  in the group database for 24 hours before it takes them out of the history. A group where such
  IDs still wait is skipped, because without that file they would stay blocked for good. Run
  `expire-news -trim-history` after the 24 hours, then drop the group again.
- The deletable groups are deleted in chunks of 500 like the web admin's bulk delete: set
  inactive, then `BulkDeleteNewsgroups` (the row, its section memberships, spam flags and spam
  rows), then each row is checked gone. If the delete of a chunk fails, its groups get their
  earlier `active` value back and are skipped; the other chunks still run (exit 1). Only for a
  group whose row is gone are the group database files (`.db`, `-wal`, `-shm`) removed, and the
  `db/<md5>` directory when it is empty then; this also happens for the deleted chunks when a
  later chunk failed.
- **File-only cleanup:** a listed name without a `newsgroups` row whose group database file is
  still there and holds no article (an earlier cleanup deleted the row and then stopped) gets
  its files removed (`removed the files of group=… (file-only cleanup)`). Without a file it is
  skipped as `no newsgroups row`; with articles it is kept.
- `-dry-run` opens the main and group databases read-only and only lists (`would delete
  group=…`, `would remove the files of group=…`).
- One summary line: `[MBOX-IMPORT] drop-empty-groups done: listed=… empty=… deleted=…
  file-only=… file-only-removed=… skipped=… check-errors=… file-errors=… dry-run=…`. Exit code 0
  (skipped groups included), 1 when the list or a database could not be read, a group's check
  or a chunk's delete failed, a file could not be removed, or an import run is unfinished.
- `-data` must be given explicitly (exit 2 otherwise), and a `-data` without
  `cfg/pugleaf.sq3` is refused: nothing is created.
- Never run it while an importer or another go-pugleaf process writes to the same `-data`: a
  group could get its first article between the check and the delete. Every unfinished run in
  the tracking database refuses the cleanup (exit 1): a run whose process is still alive on this
  host always; a run of another host (it cannot be checked from here) or of a process of this
  host that is gone (killed, crashed) unless `-force-stale-runs` says these runs are known to be
  dead. A dry run only logs what a real run would refuse. An importer with `-trackdb off`
  cannot be seen.

## Near-misses

The parser reports body lines that start like a message separator (`From ` or `#! rnews `) but were
*not* taken as one, and up to five samples are logged with their line numbers. In ordinary prose
this is normal (`From Table 1 ...`). The RFC 4155 line most mbox writers use
(`From user@host Thu Dec  8 12:55:04 2016`, the whole line) is a known separator since
go-lib-mbox2nntp 73e35b8. If the samples still look like separators, the collection uses a
separator shape the parser does not know and articles were merged: fix that in `go-lib-mbox2nntp`
before importing the collection.

**Dry-run one file of every new collection first and read the near-miss samples.**

UAT archives are not parsed as mbox, so they have no near-misses (`near-misses=0`).

## UAT archives

The [Usenet Archive Toolkit](https://github.com/wolfpld/usenetarchive) (UAT) keeps one newsgroup per
`GROUP.usenet` file, each message compressed with zstd and a dictionary. Two collections are
published:

- [usenet.nereid.pl](https://usenet.nereid.pl/): 333 Polish groups as `.usenet.xz`, 41 GB;
- archive.org [`usenet-uat-pc-games`](https://archive.org/details/usenet-uat-pc-games): 39 groups
  as `.usenet.7z`.

The reader is the package `github.com/go-while/mbox2nntp/uat`; the zstd program decompresses the
messages (see [Programs needed](#programs-needed)).

**The articles are not the originals.** The toolkit rewrote every message when it built the
archive: it decoded the headers to UTF-8, kept only the first text/plain part of the body (an HTML
part when there is none; other parts and attachments are gone) and converted it to UTF-8, and
dropped `Content-Type` and `Content-Transfer-Encoding`. The toolkit can also filter spam and
duplicates when an archive is built. Before the usual [header rewrite](#what-is-stored), the
importer makes every message a valid article again (`uat.Fix`):

- `Content-Type: text/plain; charset=UTF-8` and `Content-Transfer-Encoding: 8bit` (`7bit` for a
  plain ASCII body) are added, and `MIME-Version: 1.0` where it is missing;
- non-ASCII header text goes back into RFC 2047 encoded-words where it can be parsed: in
  `Subject:`, `Organization:` and the other free-text fields, and in the display names of `From:`,
  `Reply-To:` and the other address fields;
- `Message-ID`, `References`, `Newsgroups`, `Path`, `Date` and the other structured fields are never
  changed.

The Message-IDs are the originals. The skip reasons apply as for mbox inputs: a message with an
empty body is `no-body` (an empty message, without headers, is `no-msgid`), a body with a line
starting with `=ybegin` is `binary` (unless `-keep-binary`).

**Import UAT archives after the mbox collections.** An article whose Message-ID is already in its
target group counts as `present` and the UAT copy is not stored, so the original from an mbox
collection stays. A UAT copy imported first is the one that stays: a later mbox import of the same
article counts it as `present`.

The target group follows the same rules as for mbox inputs ([Target group](#target-group)): the
group name the package carries takes the place of the file name's group (rule 3), so with
`-foreign skip` an article that lists neither it nor a group below it is skipped as `foreign`.

Each UAT input logs one `uat` line before the import and a second one right after its usual summary
line (with `near-misses=0`):

```
[MBOX-IMPORT] uat file="…" group="…" version=… messages=…
[MBOX-IMPORT] file="…" read=… stored=… … near-misses=0 … marked-done=…
[MBOX-IMPORT] uat file="…" re-encoded-fields=… added-mime-version=… raw-fields=…
```

- `group`, `version`, `messages`: the archive's group name, its UAT format version and its number
  of messages;
- `re-encoded-fields`: header fields written back as RFC 2047 encoded-words;
  `added-mime-version`: articles that got a `MIME-Version: 1.0` header; both are summed over every
  message read, including skipped and present ones;
- `raw-fields`: header fields left with non-ASCII in them (structured fields, and fields that could
  not be encoded, such as an address field that does not parse), as `name=count` pairs sorted by
  name, `-` when none.

The `.done` rule applies to the archive given on the command line (see
[What happens to an input](#what-happens-to-an-input)). A dry run works for UAT inputs too: it
opens no database and renames nothing, but zstd (and xz or 7z) still run, so a compressed archive is
still unpacked into `-tmpdir`.

## Disc images and news spools

A news spool is the oldest shape of a Usenet archive: **one article per file** in a directory tree
named after the group (`SPOOL/alt/sources/1234`, `news/comp/lang/c/42`, `utzoo/net.games/17.txt`).
The CD-ROMs of the early nineties and the tape archives are spools, not mboxes, so the importer
walks such a tree directly instead of expecting a separator-delimited file.

| Input | How it is read |
|-------|----------------|
| `IMAGE.iso` | ISO 9660: mounted read-only with `fuseiso` and walked in place; without it unpacked with `7z x -y -bd -bso0 -bsp0 -o<dir> -- IMAGE`, then walked |
| `IMAGE.cdr` | a raw CD dump (`CDROM_March92.cdr`), the same way |
| `IMAGE.sqsh` | a squashfs image (`utzoo.sqsh`): mounted with `squashfuse`, else unpacked with 7z |
| `IMAGE.img` | a raw FAT floppy image (the `DOUG.*` Amiga floppies): unpacked with 7z (no FUSE reader) |
| `-spool DIR` | the directory is walked as it is: a mounted image, an unpacked tree, a copy from a tape |
| `-spool SPOOL.zip` | the zip is walked through `archive/zip`, nothing is unpacked (`NN_1992_25.zip`) |
| `SPOOL.tar.gz`, `SPOOL.tgz` | streamed through gzip and tar, nothing is unpacked, see [`.tar.gz` spools](#targz-spools) |

The suffix decides, case-insensitively, with a trailing `.done` ignored like for every other input.

The directories of an image, a `-spool` tree or a zip are walked in name order with article
numbers first, numerically: all-digit names (`9` before `10`) and names of the form `.artN` (the
textusenet and gmane article files, e.g. of an unpacked `.tar.gz`: `.art9` before `.art10`). A
`.tar.gz` itself is read in archive order (see [`.tar.gz` spools](#targz-spools)).

**Mount, don't unpack** (`-disc-reader`, default `auto`). Unpacking writes every file of the image
to `-tmpdir` and deletes it again afterwards — for `utzoo.sqsh` 2.08 million small files, which on
spinning disks takes longer than the import and starves everything else on the pool. A FUSE mount
(`fuseiso`, `squashfuse`, `fusermount`; the user needs `/dev/fuse`) reads the image in place with no
writes at all. `auto` mounts when the reader is installed and the mount works and falls back to 7z
otherwise (one log line says why); `mount` makes a failed mount an input error; `7z` always unpacks.
The mount point is a fresh `mbox-importer-mnt-*` directory under `-tmpdir`, unmounted when the image
is done; a process killed with SIGKILL leaves it mounted (`fusermount -u DIR`).
A disc image never needs `-spool`; `-spool` is for the two inputs whose name says nothing about
their contents. With `-spool`, **every** `.zip` argument is a spool, so a run with `-spool` should
not mix in `NAME.mbox.zip` files.

**Space in `-tmpdir`.** An image is unpacked in full, into a private subdirectory of `-tmpdir` that
is removed again on every path (success, input error, Ctrl-C). It needs room for the whole unpacked
contents — `utzoo.sqsh` unpacks to **5.2 GB in 2.08M files**, a NetNews CD to about 600 MB in
~190k files — and a file system that is happy with millions of small files. With `-parallel N` up
to N images are unpacked at the same time, so the space needed is **N × the largest unpacked
image**. The default (the system temp directory) is usually neither big enough nor a disk (it is
often a tmpfs, in memory), so pass `-tmpdir /big/tmp`; a run that unpacks an image without
`-tmpdir` logs a warning. The unpack is logged:

```
[MBOX-IMPORT] unpacking disc file="…/NN_1992_16.iso" (650117120 bytes) to "/big/tmp/mbox-importer-disc-123" with 7z
[MBOX-IMPORT] unpacked disc file="…/NN_1992_16.iso" to "/big/tmp/mbox-importer-disc-123"
```

A **mounted image** is the way around the unpack when the space is not there (and the only way for
a format this `7z` cannot read):

```bash
fuseiso NN_1992_16.iso /mnt/x          # ISO only; squashfuse for .sqsh, mount -o loop as root
mbox-importer -data ./data -spool /mnt/x
fusermount -u /mnt/x
```

The **mount point is the input's identity** here: the tracking database remembers `/mnt/x`, not the
image behind it. Mount the next image somewhere else (or `-reimport` it), or the second image is
"already imported"; a per-image mount point such as `/mnt/nn-1992-16` keeps the rows apart and
readable in `-status`.

**7z runs in its own process group** (not on Windows: there the importer kills 7z alone, not
processes 7z started). Ctrl-C therefore does not reach it directly: the importer
kills it (and its children), removes the unpack directory and ends the input as stopped, exit code
130. A process that is killed outright (`SIGKILL`, a crash, a power cut) cannot clean up, so a
`mbox-importer-disc-*` tree is left under `-tmpdir`: no later run removes it, delete it by hand.

**What `7z x` is allowed to complain about.** Exit status 0 is the normal case. Exit status 1
(warnings: something could not be read) is logged and the files that were extracted are imported.
Exit status 2 is an input error (exit code 1), with one exception that the old CD images need: a
symbolic link with a `..` in its target is refused by 7-Zip (even one that stays inside the image),
which writes an empty file in its place, extracts everything else and still exits 2. That image is imported — and marked done, so it
is not unpacked again on the next scan, which would end exactly the same way — as long as the
unpack directory is not empty and every other `ERROR` line of the run is such a link. The refused
links are counted:

```
[MBOX-IMPORT] file="…/NN_1992_16.iso" 37 dangerous link(s) skipped by 7z: a symbolic link with ".." in its target is left as an empty file, everything else was extracted
```

An archive that cannot be opened, a truncated one (7-Zip prints an `ERRORS:` header) and a killed
7z stay input errors.

### `.tar.gz` spools

The textusenet backups (`textusenet-backup_r/rec.tar.gz`, `r50.tar.gz`, `vifa.tar.gz`) and the gmane
archives (`gmane.comp.tar.gz`, `gmane.psychology.tar.gz`) of the archive.org mirror are news spools
packed with tar and gzip: one article per member, `<group path>/.artN`, a binary `.db` per group
directory and the directory entries. A `.tar.gz` or `.tgz` input is always read as such a spool,
named on the command line (renamed `NAME.done` afterwards, like an image) or from `-from-iafetch`
(which lists them as supported; a plain `.tar` stays `unsupported` with the reason `tar`).

A gzip stream cannot be read out of order and these archives are big (`rec.tar.gz` is 381 GiB), so
the archive is read once from the start, through gzip and tar, and never unpacked; nothing is
written to `-tmpdir`:

- **Order.** Every member is read as it comes out of the archive, one at a time. The archive does
  not keep the article numbers in order (`.art10124`, `.art1`, `.art10062`, …), so neither are the
  article numbers a group gets in go-pugleaf. The flat group list (newest article number first)
  shows that order; `recover-db -reorder-by-datesent` writes a copy of the group renumbered by date
  (`<group>.db.new`, swapped in by hand with the services stopped).
- **Memory.** As in every spool, a one-article member is read whole before it is handed on: up to
  `-max-article-size` (the rest is read past and it counts as `too-big`), or whole with
  `-max-article-size 0`.
- **What is read.** Regular members (and GNU sparse files, read expanded) only, each classified by
  its content like every spool file (the `.db` files and empty members count in `not-article`);
  directory entries, symbolic and hard links (a crosspost link would import the article twice) and
  devices are passed over and count nowhere. A sparse member over 1 GiB expanded is an input error
  (its holes would be read as zeros); a news spool has none. An empty `.tar.gz` (a 0-byte file, or
  gzip of nothing) is an input error too: it holds no tar.
- **Groups.** The member's directory is the spool directory of rule 2 of
  [Target group](#target-group); a gmane archive's file name supplies the `gmane.` its paths leave
  out (`gmane.psychology.tar.gz`: `psychology/behavior-analysis/` → `gmane.psychology.behavior-analysis`).
  This file-name rule (the last segment of the name is the top member directory) is meant for
  gmane-style names. `-group X` forces every article of a `.tar.gz` into `X`, as for every input.
- **Errors.** A gzip or tar error — a truncated download, a corrupt block, a bad tar header, a gzip
  checksum error at the end (the stream is read to its very end for that) — ends the input as an
  input error: it is not marked done, the members read before the error are imported, an article
  member it cut short is never stored (an mbox member inside the archive is streamed, as in every
  spool: the message an error cuts short there is handed on as if the member had ended). A tar that
  ends between two members without its end-of-archive blocks (a partial tar compressed whole) is
  an input error too ("tar ended without its end-of-archive blocks"). After the end-of-archive
  blocks only zero padding may follow: anything else — a second tar in the same gzip stream, two
  `.tar.gz` files joined with `cat` — is an input error ("data after the end of the tar archive"),
  so the second archive is never dropped as if the input were done. The shutdown signal is checked
  between members; a stopped input is `stopped`, as for every other spool. The summary line has the
  spool counters (`files=… not-article=…`).
- **No resume.** A stopped or failed `.tar.gz` is read again from the start on the next run; the
  articles already stored count as `present`.

### What the walk counts

A spool tree holds much more than articles — `LIB/ACTIVE`, `BIN/`, `.overview` files, `YMTRANS.TBL`,
tarballs, `.Z` files — so every file is classified by its first bytes, not by its name, and the
per-input summary line gains five counters:

```
[MBOX-IMPORT] file="…/NN_1992_16.iso" read=… stored=… present=… skipped=… (…) rejected=… errors=… … files=191203 not-article=4821 xref-pointers=12044 anews-batches=0 file-errors=0
```

- `files`: regular files walked;
- `not-article`: files that are no article, no A-news batch and no mbox (binaries, archives,
  `README`, `.overview`, `YMTRANS.TBL`);
- `xref-pointers`: the `<n>.XRF` files of the NetNews CDs, a crosspost pointer to another group's
  article (`alt/cad/autocad/1005`), counted and not read — the article itself is in the group the
  pointer names, and crossposts are not processed by this importer anyway;
- `anews-batches`: files in the old A-news batch format (several articles in one file), as in the
  earliest utzoo tapes, with or without `#! rnews N` lines before the articles;
- `file-errors`: files or directories that could not be opened or read to their end (each one is
  logged with its name). A one-article file is read whole before it is handed on, so a read error
  never stores a truncated article. Unreadable files do **not** keep the input from being marked
  done and do not change the exit code — a damaged image does not heal on the next scan — but the
  tracking database's `reason` for that input says `N unreadable file(s)`.

An mbox file inside a spool (the `DOUG.*` floppies are plain mboxes without a suffix) is read with
the normal mbox reader, so its articles are counted in `read`/`stored` like any other.

### Message-IDs of the old formats

Most spool articles carry full RFC 1036 headers and keep their own `Message-ID`. Two older shapes
do not, and the IDs the importer gives them are **Google Groups' form**, so the same article from
another archive is recognised as a duplicate:

| Article | Message-ID |
|---------|------------|
| A-news (`Aalice.154`, no header names, newsgroups/path/date/title lines) | `<anews.Aalice.154>` |
| early B-news with `Article-I.D.: decvax.123` and no `Message-ID` | `<bnews.decvax.123>` (the `Article-I.D.` line stays) |
| a stripped `comp.sources` posting (`Subject`/`Newsgroups`/`Approved` only, no `Message-ID`) | none: it is skipped as `no-msgid` |

The A-news header is rebuilt from the batch: `Path` and `From: <site>!<user>` from the path line,
`Newsgroups`, `Subject` from the title and `Date` from the ctime line (converted to RFC 5322,
`+0000`).

Early B-news (1981-83) also names two fields differently, and the importer fills in the
standard ones, keeping the originals:

- no `Subject` but a `Title:` → `Subject:` with the Title's text (about 39,000 articles of the
  utzoo tapes would otherwise be skipped as `no-subject`);
- no `Date` but `Posted:`, `Date-Received:`, `NNTP-Posting-Date:` or `Injection-Date:` (first
  one found, a full date in ctime or RFC 822/5322 form, 1980 or later) → `Date:` in RFC 5322.

### Analyse every image before importing it

A dry run opens no database, stores nothing and renames nothing, but it unpacks the image and walks
it, so it is the cheap way to see what a disc holds (and whether the counters look sane) before an
import writes to the group databases:

```bash
for i in /tank0/archive.org/*/*.iso /tank0/archive.org/*/*.sqsh; do
  mbox-importer -dry-run -trackdb off -tmpdir /big/tmp "$i"
done
```

Read the `files=… not-article=… xref-pointers=… anews-batches=… file-errors=…` counter line, the target groups
(`dry-run group="…" articles=…`) and the [skip reasons](#skip-reasons) of each image. A disc whose
`not-article` is most of its `files` is a disc of software, not of articles.

## Log output

Every line has the prefix `[MBOX-IMPORT]`. A progress line is logged every 10000 messages, a summary
line after every input (for UAT inputs with the two `uat` lines, see [UAT archives](#uat-archives)),
then a totals line:

```
[MBOX-IMPORT] file="…" read=… stored=… present=… skipped=… (no-subject=…,bad-group=…) rejected=… errors=… parser-skipped=… near-misses=… stopped-early=… unread=… marked-done=…
[MBOX-IMPORT]   near-miss file="…" line=… "…"
[MBOX-IMPORT] done inputs=… marked-done=… input-errors=… read=… stored=… present=… skipped=… (foreign=…) rejected=… errors=… commit-errors=…
```

The progress lines and the totals line carry the per-reason counts after `skipped=` as well (the
UAT progress line only the total).

A dry run also logs one `[MBOX-IMPORT] dry-run group="…" articles=…` line per target group (largest
first); there `stored` counts the articles that would be handed to the processor.

A run with the [tracking database](#tracking-database) logs its file and run id at the start, one
line for the inputs it did not import, and one line per unusual event (an interrupted input of an
earlier run, deleted log rows, dropped log lines):

```
[MBOX-IMPORT] tracking db="data/cfg/mbox-import.sq3" run=7
[MBOX-IMPORT] tracking: not imported: already-imported=2 unsupported=5 held-by-another-run=0
```

Unless `-log-db=false` is given, every one of these lines (and every line of the processor and the
database) is stored in the `log` table of that database as well.

- `read`: messages the parser returned (for UAT inputs: messages read from the archive); `stored`: handed to the processor and accepted;
  `present`: already in the target group; `skipped`: see [Skip reasons](#skip-reasons) (followed by
  the non-zero counts per reason in parentheses, `-` when none); `rejected`: refused by the
  processor's bulk checks (each logged as `rejected msgid=… group=…: error`); `errors`: temporary or
  database errors (each logged as `error msgid=… group=…: error`)
- `parser-skipped`: malformed messages the parser stepped over, and messages with a line over 1 MiB (the rest of the file is still read)
- `near-misses`: see [Near-misses](#near-misses)
- `stopped-early=true`: the parser lost its place before the end of the file
- `unread=true`: the stream ended before the underlying file did
- `marked-done`: whether the input was renamed to `INPUT.done`
- `files`, `not-article`, `xref-pointers`, `anews-batches`, `file-errors`: only for a news spool input (a disc
  image or `-spool`), see [What the walk counts](#what-the-walk-counts)

## Notes

- `-nntphostname` must resolve in DNS: the processor validates it when it starts.
- When testing, run against a scratch root (`-data ./data-test-<name>`), never against live data.
- Run one importer per data directory at a time (SQLite). Two importers that share only the
  tracking database (different data directories) do not import the same input: see
  [Tracking database](#tracking-database).
- The import is sequential: one input and one article at a time.
- With `-history=false` no history entries are written; `history-rebuild` can backfill them later.

## Dependencies

- Go (see `go.mod` for the version)
- [github.com/go-while/go-lib-mbox2nntp](https://github.com/go-while/go-lib-mbox2nntp) - the mbox parser
- [github.com/go-while/mbox2nntp/uat](https://github.com/go-while/mbox2nntp) - the UAT archive reader
- github.com/mattn/go-sqlite3
- the `7z` program, only for `.7z`, `.usenet.7z` and disc image inputs (and `.usenet.xz` without `xz`)
- the `zstd` program, only for UAT inputs; the `xz` program, only for `.usenet.xz` inputs
- go-pugleaf internal packages
