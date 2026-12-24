# history-rebuild

Maintenance tool for the go-pugleaf message-id history index.

## What the history index is

A global lookup table `message-id -> newsgroup IDs` (IDs of the `newsgroups` table in
`<data>/cfg/pugleaf.sq3`). It is used for duplicate checks (posting, IHAVE, TAKETHIS)
and to find an article by message-id without searching every group database.

The per-group databases (`<data>/db/...`) are the source of truth. The index only
mirrors them, so it can always be rebuilt from the group databases.

## File layout

```
<data>/history/hashdb_0.sqlite3 ... hashdb_f.sqlite3   16 SQLite files
    tables _00 ... _ff                                 256 tables per file
        message_id TEXT PRIMARY KEY, newsgroups TEXT   newsgroups = "12:4711,345:88"
<data>/history/rebuild.committed                       last fully rebuilt group (resume)
```

Each token is `groupID:articleNum` (the article number in that group's database, used for the
local `Xref:` header). Rows written before the numbers were recorded hold a plain `groupID`
(number unknown). A full rebuild over the existing index records the missing numbers and
corrects wrong ones (a numbered add replaces any token of that group), so the history directory
does not have to be moved away after a renumbering (e.g. `recover-db`). `-validate-only` counts
both cases.

Routing: `md5(message-id)` as hex; the 1st char selects the file, chars 2-3 select the table.
Full message-ids are stored, so there are no hash collisions. `-useshorthashlen` is still
accepted but has no effect since Nov 2025.

## Modes

| Command | What it does | Writes |
|---------|--------------|--------|
| `history-rebuild` | Rebuild: scan all groups (sorted by name) and add every article with its article number | yes |
| `history-rebuild -restart` | Rebuild from the first group, ignore/remove `rebuild.committed` | yes |
| `history-rebuild -validate-only [-verbose]` | Check every article: missing message-id, or entry without this group. The summary also counts found entries whose token has no article number (`Without number`) or another number than the group DB (`Wrong number`); a full rebuild records or corrects them. `-verbose` prints the first 100 misses | no entries; creates no catalog or history file (the databases open as in every run: pending migrations run) |
| `history-rebuild -analyze-only [-verbose]` | Open the 16 files read-only: rows per file (per table with `-verbose`), total, histogram of groups per message-id | no |
| `history-rebuild -trim` | Full sweep over all history rows: remove group IDs whose group is gone from the main DB, has no group DB file, or no longer has the article (the group's token is removed whatever number it holds) | yes |
| `history-rebuild -convert-pagesize [-history-page-size N]` | Rewrite the 16 files with another SQLite page size (`VACUUM`, one file at a time; the copy is built in a temp file in `<data>/history`, so a file needs up to about twice its size in extra disk space while it runs). **Stop every go-pugleaf process first**: a file another process still has open is skipped and the run exits 1. A failure leaves that file as it was. Entries are not changed. See [docs/sqlite-pagesize.md](../../docs/sqlite-pagesize.md) | yes |

Only one of `-validate-only`, `-analyze-only`, `-trim`, `-convert-pagesize` can be used per run.

Other flags: `-data <dir>` (default `./data`), `-progress N` (progress line every N articles,
default 100000), `-batch-size N` (article_num range per query, default 10000), `-verbose`,
`-pprof localhost:6060` (loopback addresses only; `:6060` means `127.0.0.1:6060`),
`-history-page-size N` (page size of history files a rebuild creates and the target of
`-convert-pagesize`, a power of two 4096-65536, default 16384).

Exit code: 0 ok, 1 errors, 130 interrupted. Validation misses are reported but are not errors.
`-analyze-only` exits 1 when one of the 16 files is missing; `-validate-only` and `-trim` exit 1
when `<data>/history` does not exist, `-validate-only` also when the group catalog or one of the
16 files is missing. `-convert-pagesize` exits 1 when a file was not converted
(busy or failed).

## Resuming and idempotency

- After each fully processed group its name is written to `rebuild.committed`
  (tmp file + rename), once its history writes are committed; a group that failed stops
  the marker. A new run skips all groups up to and including that name. `rebuild.progress`,
  the marker of older versions (it could name a group after one that failed), is not used:
  a resuming run removes it. When the run reaches the end, the file is removed.
- Ctrl+C stops after the current range. Queued history writes are flushed before exit;
  the interrupted group is not marked done and is scanned again on the next run.
- Adding is idempotent (a group ID is stored once; a numbered add replaces a plain or
  wrong-numbered token of that group), so re-running a rebuild or rebuilding while the
  index already has entries is safe.
- Groups without a group DB file are skipped.

## When to use -trim

Articles deleted from group databases (expire-news without `-trim-history`, deleted groups,
manual deletes) keep their history entries, so they are still rejected as duplicates.
This is intended (INN-style remember). Run `-trim` when you want the index to match the
group databases again, e.g. after deleting groups or to reclaim space.

`-trim` is slow: every row triggers lookups in the group databases. Run it while no
fetcher / nntp-server is importing articles, otherwise a just-imported article whose
group DB write is still queued can be trimmed (a rebuild fixes that).

## Building

```bash
./build_history-rebuild.sh        # writes build/history-rebuild, with the version from appVersion.txt
# or
go build -o build/history-rebuild ./cmd/history-rebuild
```
