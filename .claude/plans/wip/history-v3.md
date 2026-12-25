# Plan: history index v3 (SQLite, salted 64-bit MD5 integer key, compact location blobs)

Status: wip, design rev 4 (2026-12-03) after design rounds 1 (Sol 7, Sonnet 7), 2 (Sol 8, Sonnet 8) and 3 (Sol 7,
Sonnet 7;
/claude/projects/go-pugleaf/council-historyv3-2026-12-03/design*/). The user: "it must be extremely smaller and
somehow be faster"; v4 (own format) parked (.claude/plans/queued/history-v4-own-format.md), then "Back to v3
(SQLite)", "Keep them" (article numbers stay) and "Salt it" (secret per-installation salt in the key). Do this before
the history rebuild that follows the arc1-ca imports (importers run -history=false since 2026-11-29; cron fetchers
write the v2 history meanwhile).

## Context
- arc1-ca v2 history: 55.5 GB on disk, 62.7 GB logical (dataset tank0/go-pugleaf/data/history mounted at the history
  directory, recordsize 64K, lz4 1.33x, primarycache=all since 2026-12-03), ~1.15 billion message-ids, 16 SQLite
  files hashdb_X.sqlite3 x 256 tables, `message_id TEXT PRIMARY KEY, newsgroups TEXT` WITHOUT ROWID, newsgroups = CSV
  of "gid:artnum" tokens or one reject token "r<day>", ~60-65 bytes per row; file = first hex digit of MD5, table =
  next two. ARC 24 GB shared with the group DBs. Random inserts write 140-200x the logical data (matrix 2026-11-29).
- Public API (internal/history/history.go) and its callers: AddArticleAt (processor, history-rebuild),
  RemoveArticleAt (expire-news history_trim, history-rebuild), Exists (processor, threading), LookupGroups
  (processor, proc_reuse), LookupLocations (processor, history-rebuild), LookupLocationsBatch (processor; Xref via
  internal/nntp/nntp-xref.go), AddReject (processor), PruneRejects (expire-news), EnableArticleAdmission /
  ReserveArticle (mbox-importer). nntp-transfer does not use the index. The API and its behaviour stay; tools that
  read the v2 files directly (cmd/history-rebuild helpers.go, -analyze) switch in wave 2.
- v2 rules kept: an add replaces a remembered reject; a reject for a message-id with locations is a no-op; removing
  the last location deletes the entry; an add with a number is authoritative (fills or fixes the number of its
  group); an add without a number never changes an existing location; a remove drops the group's location whatever
  number it carries. Expiry without -trim-history keeps the entry ("seen"). Number 0 = unknown is a normal state
  (threading.go records it when intake finds a stored article missing from the history).

## Design
1. **Key.** k = the first 64 bits of MD5(salt || exact message-id bytes) as a signed SQLite INTEGER (no case
   folding). The salt: 16 random bytes chosen at migration or fresh install, kept in VERSION (mode 0600), never
   changed for the life of the index. Without it a peer could forge message-ids that collide with real ones the
   server has not ingested yet (~2^64/|set| tries per hit, seconds on a GPU for a billion candidates) and get those
   refused later; with a secret salt that needs the salt. Random-collision figures for 1.2 billion ids: ~4% that
   two different ids share a key at all; a new id taken as known ~6.5e-11. A shared key merges the two ids' location
   lists: the second id is refused as known, a numbered add of it in the same group rewrites the first id's number,
   a trim of one can remove the other's location in that group, full Xref (processor.go trusts history numbers) can
   show the other id's groups/numbers; ARTICLE by message-id and crosspost reuse verify the exact message-id in the
   group DB, so no wrong article is served. Accepted and documented. File = top 4 key bits (no longer v2's layout).
2. **Files.** 16 files `hist3_X.sqlite3` in the existing history directory (never renamed; may be a mountpoint).
   Each file:
   - `CREATE TABLE loc (k INTEGER PRIMARY KEY, v BLOB NOT NULL)`: one row per message-id with locations; v =
     (group id, article number) unsigned minimal varints, number 0 = unknown, one pair per group, order as inserted.
   - `CREATE TABLE rej (k INTEGER PRIMARY KEY, day INTEGER NOT NULL)` + index on day: remembered rejects.
   Page size 16 KiB (recommend recordsize 16K on the dataset before the migration), WAL, `synchronous=NORMAL` on every
   v3 connection (v2 uses OFF, which can corrupt a file on power loss), the existing cache/mmap/statement handling.
3. **Size and speed (honest).** Per loc row ~22 bytes (1 payload length + 9 rowid + 3 record header + ~7 blob + 2
   cell pointer): ~25 GB for 1.15 billion rows after the sorted bulk build, growing toward 30+ GB as live random
   inserts split pages; crossposts, rejects and WAL add. Close to the whole 24 GB ARC (shared with the group DBs):
   a much larger cached fraction than with 62.7 GB (~2.5x), not a different regime. Per-row write cost stays like v2.
   Wave 3 measures inserts, lookups and the migration time.
4. **Writes.** The existing batched writer (flush up to 10,000 ops) groups ops by file. Per file: an optional
   cache-warming `SELECT k FROM loc/rej WHERE k IN (...)` on a read connection outside the lock, then on a pinned
   connection one BEGIN IMMEDIATE transaction: read the affected loc and rej rows (`IN` lists chunked to SQLite's
   parameter limit inside the transaction), apply the ops in their original order in Go with the v2 rules, carrying
   the batch's in-memory state (add then reject, reject then add), write changed rows sorted by key, commit. SQLite
   serializes writers across processes; no lost updates. TotalCommitted counts committed operations (no-ops and
   coalesced ops included), Errors counts failed ones, as v2 (expire-news history_trim.go relies on it). A loc blob
   that fails to decode: Errors + log + recordAdmissionError for its ops, row left untouched, ops not committed, no
   process exit. Besides the message-id ops, the writer takes key-level ops (add/remove a (k, group, number)
   location, used by maintenance, 9) with the same rules and accounting. Busy handling as v2; the existing
   os.Exit(1) on other in-transaction errors (history.go executeDBTransaction, "DO NOT TOUCH") stays, only the
   decode error is exempt.
5. **Reads.** Exists = `SELECT 1 FROM loc WHERE k=?1 UNION ALL SELECT 1 FROM rej WHERE k=?1 LIMIT 1` (one snapshot).
   LookupGroups / LookupLocations(Batch): a loc row -> its locations in order; a rej row only -> a non-nil empty
   result (as v2); nothing -> nil. Batch lookups chunk `IN` lists per file; input ids sharing a key get the same result.
6. **Rejects.** AddReject inserts/refreshes rej unless a loc row exists (same transaction); an add deletes the rej
   row; PruneRejects = `DELETE FROM rej WHERE day < ?` per file in portions (existing prune lock/worker).
7. **Version marker, manifest and modes.**
   - `VERSION` ("pugleaf-history v3", format, files, salt, created; mode 0600), written last (temp file, fsync,
     rename, directory fsync): present = v3 mode. With VERSION present all 16 hist3 files must exist (a missing file
     is an error, never recreated). Any error reading VERSION other than "does not exist" is fatal (a process of
     another user that cannot read it must never treat the directory as fresh). The salt is never printed; the
     backend refuses a salt that is not exactly 16 bytes.
   - `MANIFEST` (mode 0600, temp file + fsync + rename + directory fsync): written before an init or a migration
     creates anything, removed after VERSION. Fields: kind (init | migrate), run id, salt, and for migrate the
     source fingerprints (size and mtime of every v2 file and sidecar; per group DB its path, size and max
     article_num).
   - Classification happens only under an exclusive flock on `history.init.lock` (every process that does not find
     VERSION takes it first; with VERSION present no lock is needed):
     1. VERSION present -> v3 mode.
     2. MANIFEST kind=migrate -> refuse: "migration in progress or interrupted: run history-rebuild -v3-migrate".
     3. MANIFEST kind=init -> finish the init (below), then v3 mode.
     4. v2 files present -> v2 mode (until migrated).
     5. no v2/v3 data files, no MANIFEST (lock files ignored) -> fresh init, but only if the data directory holds no
        group DB with articles; otherwise refuse ("history directory empty but group databases exist: mount the
        history dataset, or run history-rebuild -v3-migrate / start once with -history-init") so an unmounted
        dataset does not get a new empty index.
     6. anything else (v3 files without VERSION and without MANIFEST) -> refuse with the list of files found.
     v2 mode requested with VERSION present -> refuse.
   - Fresh init (under the lock): write MANIFEST kind=init with a new random salt, create the 16 files as `.new`,
     rename them, fsync the directory, write VERSION, remove MANIFEST. An interrupted init is finished by the next
     process that takes the lock (it recreates missing files from MANIFEST's salt). A fresh install has no v2 files and
     needs no placeholders.
8. **Migration (history-rebuild -v3-migrate, offline).**
   - Procedure (docs + tool output): stop all services, cron jobs and importers (also ones running with
     -history=false: they write group DBs), install binaries with v3 support, run the migration, start the services.
     The tool checks lsof/proc on Linux for processes holding history or group DB files and refuses while any does;
     it checks again before pass 3. New binaries refuse to start while MANIFEST kind=migrate exists (7).
   - Prechecks: VERSION absent; free space on the history dataset for the new files (~25 GB at arc1-ca size) while
     the v2 files (55 GB) stay; on `-tmp DIR` (a separate scratch directory, not the history dataset) for the spill at
     the real record size (key 8 + second hash 8 + group + number + source order, ~32 bytes; ~2.4 billion records =
     ~77 GB at arc1-ca size) plus the largest sub-split; refuse with the numbers when short.
   - Start: write MANIFEST kind=migrate (salt, run id, fingerprints). A re-run reads it, keeps the salt and run id, and
     reuses finished work only while all fingerprints still match; on a mismatch it discards the spill and done files
     and starts over with the same salt (new fingerprints).
   - The tool holds an exclusive transaction on every v2 file from the start of pass 1 until pass 3 has moved them.
   - Pass 1 (spill): stream every v2 row (message-id -> salted k; tokens -> (group, number) records in token order, a
     group listed twice in one legacy row keeps its first token; reject token -> a reject record with its day; a row
     with no usable token -> a reject record with the migration day, counted and logged: such ids keep "seen" only for
     the reject retention, documented) and every group DB row with a non-empty message_id (-> (k, group, number))
     into 4096 spill files by the top 12 key bits. Descriptors: the tool raises its soft RLIMIT_NOFILE to what 4096
     open spill files need; if the hard limit is lower it spills in two levels (256 files, then each split into 16).
     Records carry a second hash of the message-id, so keys shared by different ids are detected and logged.
   - Pass 2 (merge, per bucket in key order): sort the bucket's records by (k, source order) in RAM up to `-mem`
     (default 1 GiB); a bucket over the budget is split further by the next key bits (rare with a salted key; kept
     small and tested); a run of records with one key larger than the budget is streamed with a per-group map (its
     size is bounded by the number of groups, not of records). Merge rules per key: v2 locations first (their order),
     then group-DB locations of groups v2 lacks, sorted by group id; for a group in both, the group-DB number wins,
     v2's 0 is filled; two group-DB numbers for one (key, group) (a shared key) -> the larger wins, logged; a key with
     locations drops its reject. Rows are appended in ascending key order into `hist3_X.sqlite3.new` (journal_mode=OFF,
     synchronous=OFF); per finished file: create indexes, `PRAGMA journal_mode=WAL`, verify, close, check no `-wal`
     exists, fsync the file, write `hist3_X.done` (run id, salt hash, fingerprint hash; fsynced).
   - Pass 3 (fence, publish, commit, in this order): close the tool's v2 connections (checkpoint), move every v2 file
     and its `-wal`/`-shm` into `v2-pre-migration/`, create a directory under each of the 16 old file names
     (`hashdb_X.sqlite3/`) so an old binary fails loudly, fsync both directories; rename every `.new` to
     `hist3_X.sqlite3`, fsync the directory; write VERSION (commit point); remove MANIFEST and the done markers, fsync.
   - Re-run (MANIFEST present, VERSION absent): v2 files are read from their old place or from `v2-pre-migration/`;
     files with a matching done marker are kept (as `.new` or already renamed), partial `.new` files and sidecars are
     removed; the remaining steps run. With VERSION present the tool only completes a missing fence and removes stale
     MANIFEST, done markers and `.new` leftovers, then reports done.
   - Rollback (before deleting v2): remove the placeholders, VERSION and hist3 files, move the v2 files back, then run
     a history-rebuild top-up in v2 mode (locations written in v3 mode are re-added from the group DBs; rejects from
     the v3 period are lost). The v2 files are deleted only by the operator after a verified v3 and a backup.
   - Salt operations: VERSION (with the salt) is backed up with the files; losing it makes the index unusable. A new
     salt needs message-ids, so it is only possible as a rebuild from the group DBs (rejects and expired-not-trimmed
     "seen" entries are lost): history-rebuild -v3-rebuild -new-salt, documented as the rotation and recovery path;
     a copy of a production index (e.g. to a VM) carries its salt.
9. **Maintenance in v3 mode (history-rebuild).**
   - Top-up (live): scan group DBs and send key-level adds through the writer (4) for locations the index lacks.
     Full rebuild (offline, services stopped): like the migration, with the v3 rows as the first source instead of v2.
   - -trim and -validate never decide by article number alone. Order: first one pass over all v3 rows, read in key
     ranges with short transactions (a reader held for hours would stop WAL checkpoints of the live writers), emitting
     (group, key, number) into spill files bucketed by group id (not one file per group; external sort for big groups),
     then per group the group DB scan (message_id -> salted key), then a sorted merge per group. Group handling as v2
     (resolveTrimGroup, checkTrimPaths kept: an empty or wrong main DB refuses): a group whose DB file is missing or
     unreadable is skipped (locations kept, reported); a group scan that fails midway is aborted for that group
     (locations kept); a group id missing from the main DB has its locations removed. Trim removes a location only
     when its key is absent from a fully read group DB, through key-level removes (4); validate reports missing,
     wrong-number and unknown-number locations. The importer-restore race caveat of expire-news history_trim.go
     applies and is documented.
   - Full rebuild (offline): MANIFEST kind=rebuild, the v3 rows as the first source (same salt) or -new-salt (group DBs
     only), `.new` files + done markers, publish by renames; VERSION rewritten only for a new salt.
   - -analyze (counts, sizes, load), -convert-pagesize (VACUUM; needs free space ~ file size + WAL).
10. **Nothing else changes:** admission budget, reject-prune worker and lock file, MsgIdItemCache, the 430/known-bug
    behaviour, the public API.

## Not chosen
- v4 own bucket table (~13 GB): parked (.claude/plans/queued/history-v4-own-format.md).
- Group ids only without article numbers (~21 GB): needs a resolver and an Xref fan-out cap (the user: keep numbers).
- Unsalted MD5 (the migration could reuse v2's table layout): open to forged collisions (the user: salt it).

## Waves
### Wave 0 (inline, pugleaf-1) = 890bddb
- internal/history/v3_format.go: salted 64-bit key, file, strict minimal-varint location blobs, the v2 rules as pure
  functions, VERSION with salt, schema statements. Unit tests.
### Design reviews
- Rounds 1-3 done (Sol 7/8/7, Sonnet 7/8/7); rev 4 closes round 3 (migration MANIFEST with salt and fingerprints,
  classification under the init lock, interrupted init, equal-key runs, fence before publish) and its notes.
### Wave 1
- slice `v3-backend`: internal/history v3 mode: modes and fresh install of 7, open/create files and schema, writer of
  4 (incl. key-level ops), reads of 5, rejects of 6, v2 mode kept. Owned: internal/history/ (non-test files except
  v3_format.go) + tests.
- slice `v3-migrate`: history-rebuild -v3-migrate as in 8. Owned: cmd/history-rebuild/ (new migrate files) + tests.
### Wave 2
- slice `v3-maintenance`: history-rebuild v3 mode: top-up, full rebuild, -trim and -validate by key sets, -analyze,
  -convert-pagesize; helpers.go off the v2 files. Owned: cmd/history-rebuild/ (existing files).
- slice `v3-callers`: expire-news -trim-history and mbox-importer on v3 where needed. Owned: cmd/expire-news/,
  cmd/mbox-importer/ (history call sites only).
### Wave 3
- verifier: full checks; on a mbox-mo1 pool VM migrate a v2 sample (rejects, expired-not-trimmed, number-0
  locations, a renumbered group, crossposts) to v3: size, migration time, insert and lookup rates, identical answers
  to v2 for every sampled message-id, trim results, kill -9 during writes and during each migration pass (then
  re-run), an old binary against the migrated directory (fails loudly), concurrent first starts on a fresh directory.

## Checks
Full test list (.claude/CLAUDE.md) on test hosts via jobq.sh (guard G1). Review council (on-disk format, history
index): round 0 then council rounds; every finding of the change fixed, Low included.

## Tests
- Key/file vectors with and without salt; blob round trips and strict decoding; every v2 rule (done in wave 0);
  batch-internal sequences (add+reject, reject+add, add+remove).
- Collisions forced (two ids, one key): documented behaviour; migration logs them.
- Writer: two processes writing the same keys (re-exec helper) lose no update; TotalCommitted per op; decode error
  path (no exit, admission error recorded); key-level ops.
- Reads: Exists one snapshot; reject-only -> non-nil empty; batch with duplicate keys.
- Modes (all classification under the init lock): fresh install with two processes starting together; interrupted
  init finished by the next process; init refused when group DBs with articles exist (unmounted dataset) unless
  -history-init; MANIFEST kind=migrate refuses starts; missing hist3 file with VERSION refused; v3 files without
  VERSION/MANIFEST refused; v2 mode refused with VERSION; unreadable VERSION fatal.
- Migration: v2 fixture (locations with and without numbers, rejects, empty rows, expired-not-trimmed, crossposts) +
  group DBs -> same answers as v2 plus the group DB locations, order as specified; a bucket over the memory budget is
  sub-split; an equal-key run over the budget is streamed; re-run after a crash in each pass reuses the salt and done
  files; changed v2/group-DB fingerprints discard done work; fence before publish; placeholders block a v2 open;
  empty message_id rows skipped.
- Trim/validate: number-0 and stale-number locations of present articles kept; unreadable group DB skipped; group
  missing from the main DB removed; a group scan failing midway keeps its locations; key-range chunked reads.

## End-to-end
On a mbox-mo1 pool VM: migrate a v2 sample to v3, then importer/fetcher offering known and new message-ids:
duplicates found, new ones accepted, ARTICLE by message-id served for crossposts; expired-not-trimmed ids still
refused; numbers for size and speed against v2.

## Progress
- Wave 0: d08f181 + 7feb377 (salt lines redacted in parse errors).
- Wave 1 v3-backend: branch worktree-agent-af39e5076d860c6e0 (206f58c, 561b4a2), review: no findings, merged.
  Deviation accepted for now: Format=Auto without a GroupDBs checker still creates v2 in an empty directory.
  Carried into wave 2 (review notes): wire GroupDBs + AllowInit/-history-init in processor.HistoryConfigFor and the
  tools, then drop the Auto->v2 fallback; with VERSION present also refuse while MANIFEST kind=migrate/rebuild exists;
  open v3 files with mode=rw (never recreate); init lock fallback to O_RDONLY when O_RDWR is denied; a test forcing
  two ids onto one key.
- Wave 1 v3-migrate: branch worktree-agent-afbfd0b72f4b0b85f (396e487, 2cfca52, 6201a55, 9976403, merge 25c601d,
  review fixes e60f20a), review: one minor finding (unmounted dataset -> group-DB-only index) + notes, fixed; merged
  69d9655. 413ea31 takes local config edits out again (swept in by a -am commit, 7a77e93; restored uncommitted).
  Full test list green on 413ea31 (10.10.11.117, 33 packages).
- Wave 2 plan (rev): slice `v3-backend-followups` (internal/history: MANIFEST check with VERSION present, mode=rw,
  init lock O_RDONLY fallback, two-ids-one-key test, drop the Auto->v2 fallback once every opener passes a checker);
  slice `v3-wiring` (internal/processor HistoryConfigFor GroupDBs/AllowInit, internal/database GroupDBsHaveArticles,
  -history-init flags in nntp-fetcher, web, nntp-server, mbox-importer, expire-news; expire-news -trim-history and
  mbox-importer admission on v3); slice `v3-maintenance` (cmd/history-rebuild existing files: top-up, full rebuild,
  -trim/-validate by key sets, -analyze, -convert-pagesize, helpers off v2, README incl. -v3-migrate procedure).
- Wave 2 v3-backend-followups: merged a059ff3 (MANIFEST check with VERSION present, mode=rw, lock fallback,
  leftover init MANIFEST removed, RequireV3ForFreshInit switch still off).
- Wave 2 v3-wiring: branch worktree-agent-a452bc3f41c4e567e (07de712, review fixes 8b05c4e: group-DB walk only over
  32-hex dirs, unreadable/dangling entries skipped and logged after the main-DB counter check, progress logging,
  -history-page-size help v2-only, remedy texts, rslight-importer -history-init, explicit v3 test openers);
  merged 401a9c1 (2026-12-03); full test list green on 8b05c4e (10.10.11.106), and all
  history openers pass with the Auto->v2 fallback disabled (host-only patch), so RequireV3ForFreshInit can go on. Note: an unreadable hash dir is skipped, so with reset main-DB counters an init could
  still pass; accepted (the main DB counters are the primary guard).
- Wave 2 v3-maintenance: review of 6f5b1b5 -> MERGE AFTER FIXES (guard description + refusal test, leftover init
  MANIFEST, lost-VERSION recovery docs, -tmp space check, bounded-fan-in sort, GroupDBs checker + -history-init in
  history-rebuild, nits); fixes 5ab34c4 (full list green on 10.10.11.111), changed-part check running.
- Wave 2 v3-maintenance: second round 0fa61ec/e0dbf8b (trim/validate never create an index, -history-init default
  mode only, database walker, freelist-corrected estimate, X31 fix: $TMPDIR default + v2 summary labels), 2cefc7d
  ($TMPDIR default only up to 1 GiB, tmpfs refused above); merged 1d54d83 (2026-12-03).
- 622c3eb: RequireV3ForFreshInit = true. Full checks + short e2e on the merged branch: verifier running.
- Verifier on 622c3eb (10.10.11.101): production openers fine (nntp-server creates v3 on an empty root, trim refuses
  an empty dir), 34 tests relied on the Auto->v2 fallback; fixed in 4f39571 (v2 tests ask for v2, legacy-fallback case
  kept; v3 -validate-only on a fresh root exits 0, -trim keeps its refusals; "Index: none"), full list green on
  10.10.11.114; plan-history-v3 fast-forwarded to 4f39571. Wave 2 done.
- Wave 3 started 2026-12-03: verifier on mbox-mo1 KVM pool (old 4346a57 v2 vs new 4f39571 v3; logs /claude/projects/go-pugleaf/history-v3-wave3/).
- Wave 3 result (2026-12-03, nuc .120 Ubuntu 22.04 + .105 Alpine; mbox-mo1 pool unreachable, synthetic mbox input;
  logs /claude/projects/go-pugleaf/history-v3-wave3/): size v2 339.8 -> v3 21.1 B/id (400k ids), 131.6 -> 19.7 B/id
  (2.4M ids); per added id 89.9 -> 19.5; random inserts after bulk +71.5 vs +34.9 B/id (arc1-ca v2 54.5 B/id ->
  ~20-35). Migration 2.4M ids 45.7 s, 191 MB RSS. Lookups: Exists 31.8k -> 75.1k/s, LookupLocations 34.3k -> 67.6k/s,
  Batch(500) 75k -> 103k/s. History insert 16.9k/15.8k -> 13.5k/9.6k ids/s (v3 20-40% slower: synchronous=NORMAL +
  read-modify-write); importer end-to-end equal (~900 art/s), RSS 465 -> 226 MB. Answers identical for 2,450,400 ids
  (differences only by design: renumbered group, number-0 filled). Trim identical counts (2,012,346), 103 -> 48 s.
  Migration kill -9 at every pass: re-run identical. Old binary on v3 dir fails loudly. Concurrent first starts: one
  index. Pre-existing (issue list, not this change): importer kill -9 can leave committed articles out of history
  until a top-up (v2 too); two first starts on an empty root race on main-DB migrations (v2 too).
  Not covered: real mbox data, mbox-mo1 VMs, IHAVE/CHECK rejects, fetcher runs.
- Wave 3b (2026-12-04, mbox-mo1 KVM .115 Rocky 10 761 MiB + .119; logs /claude/projects/go-pugleaf/history-v3-wave3/vm-real/):
  real ids (gmane.technology, avg 44.1 B incl <>, 91k) identical answers; 40.09M ids: v2 70.7 B/id (2.64 GiB) vs v3
  migrated 19.7 B/id (791 MB), random-grown v3 21.5 B/id; migration 40M ids 4:00, 206 MB RSS. Disk-bound lookups
  v3 ~1.5-1.6x faster (exists 3.8k->6.1k/s, batch 4.5k->6.9k/s). Inserts v3 3-27% slower, 1.6x write bytes;
  importer real chunk 20-30% slower. NEW: one-time size jump after migration: the migration's sorted append fills loc
  pages 100%, first inserts split them (+21% within ~500k inserts, 791 -> 887 MB from 9.6k imported ids), then
  settles at ~21.5 B/id. IHAVE/CHECK/TAKETHIS codes identical old vs new, remembered rejects persist.
  Open for the council/round 0: whether to leave free space at migration (e.g. insert in key order but per file in
  interleaved batches, or accept the jump), and the insert slowdown (synchronous=NORMAL, read-modify-write).

## Status (audit 2026-12-22)
Not in testing-001 or any release. The v3 code is only on the local branch testing-hv3 (squash cd9092ab), 188 commits behind, without the round-0 fixes 5386159c, 7cb606b6, 81c3ceef (on history-v3-sync, pre-G3 ids: port as patches, never push them). Merge-tree has no textual conflict; histdrain_test.go uses the old HistoryConfigFor signature. Landing = port the 3 fixes + issues notes 1,2,4, merge, full tests, one review, short e2e. Needs the user's go.
