# backup-importer

Imports the articles of an old go-pugleaf data folder (a backup) that an installed go-pugleaf
does not store yet. Written for the `rocksolid-us-2025-09-03` backup (go-pugleaf v0.4.7 of
September 2025), it reads every backup with the same layout:

```
<backup>/cfg/pugleaf.sq3                     main database: newsgroups (name, description)
<backup>/db/<md5(group)>/<sanitized group>.db one database per group, table articles
```

Of the backup's main database only `name` and `description` of the `newsgroups` table are read
(it also holds users and settings, which the tool never reads). A group database the newsgroups
table does not list gets its name from the Newsgroups header of its first articles (the md5
directory and the file name must match); one without a match is skipped and listed.

## The backup is only read

Every backup file is opened with SQLite's `mode=ro&immutable=1`: nothing is written and no
`-shm`, `-wal` or journal file is created next to it. A database with a pending log (a non-empty
`-wal` or `-journal` beside it, e.g. `cfg/pugleaf.sq3-wal`) would be read stale that way: it is
copied with its log into a temporary directory (`-tmpdir`, default the system temp dir) and read
there; the copy is removed afterwards.

The backup must not change while the tool runs: an immutable read assumes the file stays as it
is, and a copy is taken file by file. Start it only after the copy of the backup (e.g. an rsync)
has finished.

## What is imported

Per group, in the backup's article number order, one page of `-max-batch` rows at a time:

1. the message-ids of the page and one batched presence lookup in the installed group
   (`GroupDB.LookupMsgIdsInArticlesDB`, one query per page, never one per article); only the
   missing rows are then read with header block and body;
2. every missing article goes through the processor's bulk path (`ProcessImportedArticle`, the
   store path of the fetcher and mbox-importer): the stored header lines and body are parsed like
   a fetched article and run through the same checks (control messages, more groups than the
   MaxCrossPosts setting, broken header blocks and dates are refused and counted as `rejected`,
   never fatal); Xref is dropped and the local hostname is put in front of the Path as for every
   fetched article. The Path is the one the old instance stored (its own hostname in front of the
   Path header), so that hop stays;
3. the tool waits until the batch writer committed the page and counts with a second batched
   lookup what was stored (`stored`); an article handed over but not stored is `not-stored` and
   makes the exit code 1.

The article numbers in the installed group are new (appended after its highest number); the
Message-ID, the header lines and the body are kept. Rows of the backup without a header block
(overview data of articles that were never downloaded) are counted as `overview-only` and
skipped. Spam and hide flags of the backup are not carried over.

Re-running is the resume: what is stored is found by the lookup and skipped. SIGINT/SIGTERM
ends the run after the current article; the articles handed over until then are still waited
for (up to `-commit-timeout`), then the databases are closed (exit code 130).

## Flags for this import

```
-no-threading     store without threads (run recover-db -rebuild-threads per group afterwards)
-history=false    no history index use or writes (the default)
```

Both are the intended setting for a backup import. Without `-no-threading` the articles are
threaded as they are stored; `-history` writes the history index (`<data>/history`).

Groups the installed main database does not have are skipped and listed; with
`-create-missing-groups` they are created (active, posting allowed, the backup's description,
as mbox-importer and rslight-importer do) and imported. A group is created only for its first
article that passes the checks: one with only overview rows or only refused articles, or whose
backup database cannot be opened, is not created. `-groups 'comp.lang.*,sci.misc'`
limits the run; `-parallel N` runs N groups at once (keep 1 on a disk-bound host).

## Check first

```bash
./build/backup-importer -backup /path/to/backup -data ./data-test-bak -check
```

`-check` opens every database read-only (the installed databases plainly `mode=ro` when a
`-wal` shows they are in use, else immutable) and writes no data; for an installed database with
a `-wal` next to it SQLite may create or update its `-shm` file (the wal-index the running
services use anyway). Per group it prints the rows of the
backup, the articles present and missing in the installed group, and of the missing ones how
many the import would refuse (`refused`, the processor's article checks with the default
crosspost limit 9; a note says when the installed MaxCrossPosts setting differs) and how many it
would store (`importable`), and whether the installed main database has the group; for a group
it lacks, `would-create` says whether `-create-missing-groups` would create it (only with an
importable article).

## Import

```bash
./build/backup-importer -backup /path/to/backup -data ./data-test-bak -no-threading -history=false
./build/backup-importer -backup /path/to/backup -data ./data-test-bak -no-threading -history=false -create-missing-groups
./build/recover-db -data ./data-test-bak -group comp.compilers -rebuild-threads   # per imported group
```

Like every go-pugleaf tool it refuses to run as root, so the user that runs it needs read access
to the backup. It can run while the installed instance's services run: the article inserts are
`INSERT OR IGNORE` (an article another process stored meanwhile is not stored twice), the group
counters are added incrementally, and SQLite access goes through the retry helpers. Build it
from the same version as the running services: opening the data directory applies that
version's migrations.

Exit codes: 0 ok, 1 group, commit or database error (or an article handed over and not stored),
2 bad command line, 130 stopped by a signal.

## Building

```bash
./build_backup-importer.sh   # writes build/backup-importer with the version from appVersion.txt
```
