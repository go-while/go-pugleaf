# Plan: history index v4 (own bucketed hash table, 8-byte slots, dbz-style)

Status: PARKED (the user, 2026-12-03: "Back to v3 (SQLite)" after design round 3: Sol 5 / Sonnet 6.5, open
journal/lock protocol gaps; a rev 4 simplification was proposed: spill max one bucket with a spilled bit, one
journal for all files with a checkpoint per flush). Kept as a future option; wave 0 code on branch plan-history-v4
(1447c75, not merged). Design rev 3 (2026-12-03). Design reviews: round 1 Sol 4 / Sonnet 6, round 2 Sol 5 / Sonnet 6.5
(/claude/projects/go-pugleaf/council-historyv4-2026-12-03/design*/). Wave 0 rev 3 = 1447c75 on plan-history-v4.
The user: "it must be extremely smaller and somehow be faster", then "plan v4 instead" (SQLite v3 with a 63-bit MD5
key still ~17-18 bytes per row). Do this before the history rebuild that follows the arc1-ca imports (importers run
-history=false since 2026-11-29; cron fetchers write the v2 history meanwhile).

## Context
- arc1-ca v2 history: 55.5 GB on disk, 62.7 GB logical (dataset tank0/go-pugleaf/data/history mounted at the history
  directory, recordsize 64K, lz4 1.33x, primarycache=all since 2026-12-03), ~1.15 billion message-ids, 16 SQLite
  files x 256 tables, `message_id TEXT PRIMARY KEY, newsgroups TEXT` ("gid:artnum" tokens, or one reject token
  "r<day>"), ~60-65 bytes per row. ARC 24 GB shared with the group DBs. Random inserts write 140-200x the logical data.
- Public API (internal/history/history.go) and its callers outside the package: AddArticleAt (processor,
  history-rebuild), RemoveArticleAt (expire-news history_trim, history-rebuild), Exists (processor, threading,
  nntp-transfer), LookupGroups (processor, proc_reuse), LookupLocations (processor, history-rebuild),
  LookupLocationsBatch (processor; Xref via internal/nntp/nntp-xref.go), AddReject (processor), PruneRejects
  (expire-news), EnableArticleAdmission / ReserveArticle (mbox-importer). The API stays; the storage changes.
- v2 rules kept: an add replaces a reject token; a reject on a row with locations is a no-op; removing the last
  location deletes the row. Expiry without -trim-history keeps the history entry ("seen": re-offers stay refused).
- INN (lib/hash.c, include/inn/dbz.h): MD5 of the message-id; dbz stores 6 bytes per entry, the table position adds
  implicit hash bits; a hit is checked against the full MD5 in the history text file.
- Every group DB has `message_id TEXT NOT NULL UNIQUE`: message-id -> article number in a known group is one lookup.

## Design
1. **Key.** MD5(salt || exact message-id bytes); no case folding (the group DBs compare exactly). The 16-byte salt
   is random, chosen by the migration build, stored in VERSION, kept by every later build and split: a peer cannot
   aim message-ids at one bucket (unsalted, ~2^21 tries per targeted id). Bits are numbered from the top of the digest.
2. **Files, one directory.** v4 lives in the existing history directory beside the v2 SQLite files (it may be a
   dataset mountpoint, so the directory is never renamed): 16 table files `hist4_XX.dat` (key bits 0-3), per file a
   lock file `hist4_XX.lock` and a journal `hist4_XX.jnl`, a directory-wide `LOCK` and `VERSION`. Lock files are
   created once and never replaced or removed. VERSION is written last (temp file, fsync, rename, directory fsync)
   and is the commit point: VERSION present = v4 directory, absent = v2.
3. **Buckets (ZFS-aligned).** Bucket size B = the dataset recordsize (default 16 KiB; power of two 4-64 KiB). The file
   header occupies bucket 0, so every bucket is exactly one record. A file has N = 2^b buckets after the header.
   Bucket = 4-byte CRC-32C of the rest (flags + slots; an all-zero bucket is valid) + 4 bytes flags (bit 0
   "overflowed-through") + B/8-1 slots (2047 at 16 KiB, 511 at 4 KiB).
4. **Position and slot.** Home bucket = key bits 4..4+b-1. Slot = 8 bytes: fingerprint (40 bits: key bits 4+b ..
   4+b+39) + 22-bit value (group id 1..4,194,303, or reject day) + 2 flag bits (location / reject); all-zero = empty.
   The file header keeps b, `fpbits` (40 after a build from message-ids, minus one per split), used slots,
   generation. Lookups compare the top fpbits of the fingerprint. One slot per (message-id, group).
5. **Identity and false "known" rate.** Identity bits = 4 + b + fpbits (~60 at arc1-ca size). A new message-id is
   wrongly taken as known with probability ~ (occupied slots in its chain) / 2^fpbits: 16 KiB at load 0.85 ~1.6e-9
   (~1.6 per billion new articles), at build load ~0.56 ~0.9e-9; 4 KiB 4x lower. A split keeps the rate. Two
   message-ids sharing one slot inside one group (removing one then forgets the other): ~2e-5 for a 7M-article
   group, accepted and documented. Group ids above 4,194,303 are refused and counted in Errors (documented cap).
6. **Probe chain.** Linear probing over buckets, wrapping inside the file. Insert: walk the chain from the home
   bucket (the home bucket, then on while the current bucket is flagged) looking for an identical slot and noting the
   first free slot; if no identical slot, place the slot in the first free slot found, else continue past the chain
   end to the next bucket with a free slot, flagging every full bucket passed. Only a full circle with no free slot
   anywhere is "file full" (ErrV4Full, counted in Errors, logged once per minute; lookups keep working). The header
   counts used slots; tools warn above load 0.85, the writer above 0.9.
7. **Semantics (as v2).** Exists = any matching slot (location or reject). LookupGroups = group ids of matching
   location slots (callers verify message-ids in the group DB). LookupLocations(Batch) = those groups with article
   numbers from the group DB message_id index through an injected resolver (batched per group; the Xref path skips
   the serving group and caps the number of other groups resolved per request, falling back to "no other location"
   above the cap); a known message-id whose articles are gone returns a non-nil empty result. Add (location) clears a
   reject slot of the same fingerprint; Reject is skipped when a location slot exists; Remove clears the exact
   (fingerprint, group) slot; removing an absent slot counts as committed. Ops of one batch keep their order per key
   (stable sort by bucket).
8. **Locking.**
   - Every process opening the history (v2 or v4 mode: new binaries take LOCK in both) holds `LOCK` shared for its
     lifetime, taken non-blocking: if a build, split or migration holds it exclusive, the open fails at once with
     "history maintenance running" (cron fetchers exit and retry later; no pile-up). After locking, the process
     checks that the locked file is still the file at the path (os.SameFile).
   - Per file: a writer holds `hist4_XX.lock` exclusive for one flush, a reader shared for one chain walk; inside a
     process a sync.RWMutex per file guards the same (flock/LockFileEx locks belong to the file description, not the
     goroutine). After converting shared to exclusive (not atomic; on Windows unlock + lock) the journal is rechecked.
   - Unix: flock. Windows: LockFileEx (golang.org/x/sys/windows, already in go.sum). No no-lock fallback: without a
     working lock the history refuses to open for writing. A process without write access to the directory cannot
     run recovery and refuses to open while a journal is pending.
9. **Journal (physical, per file).** Header: magic, format, file, bucket size, table generation. A flush under the
   file's exclusive lock: (1) recover if the journal holds committed batches not yet applied (10); (2) read the
   touched buckets, apply the ops in memory, build the new images (and the header image when the used-slot counter
   changes); (3) append the images, each record tagged with the flush's batch number, then a COMMIT (same batch
   number, image count); fsync the journal; (4) pwrite the images into the table (readers see them at once).
   Checkpoint (fsync the table, truncate the journal to its header, fsync) every 30 s or 64 MB of journal, and at
   close. Per flush: one fsync per touched file (up to 16, issued in parallel); the wave-3 measurement decides the
   defaults. Big imports keep -history=false and use the build (11).
10. **Recovery.** Under the file's exclusive lock (writers before every flush; readers that see a journal longer than
    its header): read the journal header on its own (it carries bucket size and generation); replay committed
    batches in order (a batch counts only when its COMMIT has the same batch number and counts exactly its images;
    a batch without a valid COMMIT is discarded; a torn tail ends the scan; valid records after a bad one are logged
    as mid-file corruption); bucket numbers are checked against the size implied by the batch's header image or the
    table header. Replay happens before the table header is decoded, so a torn header bucket is restored from its
    journal image. Only then: header decode, generation check (a journal of another generation than the restored
    header is discarded), checkpoint. A table header that is invalid with no journal image to restore it = refused
    with "history file XX damaged, run history-rebuild -v4-rebuild". Bucket CRCs are checked on every read; a
    mismatch outside recovery is reported (Errors, log).
11. **Builds (offline, LOCK exclusive, all writers stopped).**
    - Migration (v2 -> v4, once): the operator stops the services and installs binaries with v4 support (they take
      LOCK in v2 mode too); the build takes LOCK exclusive and an exclusive SQLite lock on all 16 v2 files for the
      whole build (old binaries left running block or fail instead of writing), then merges two sources: the v2
      rows (message-ids -> keys, location tokens -> group ids, reject tokens -> reject slots with their day) and a
      scan of all group DBs (articles the v2 index lacks, e.g. imports with -history=false). Dedupe by (key, group);
      a location wins over a reject of the same key.
    - Rebuild (v4 -> v4: resize, bucket size change, repair): sources = the current v4 table (every slot re-laid out
      from its known bits: file, home and fpbits fingerprint bits; spilled slots via the flag rule of 12) plus a
      group DB top-up; v2 is never read again after the migration (stale data). fpbits after a rebuild = what the
      known bits allow; only a migration restores 40.
    - Records (16-byte key + value + flag) go to 16 temp files; each table file is built in RAM (~1-1.5 GB per file
      at arc1-ca size) and written to `hist4_XX.dat.new` sequentially with a new generation; then, per file, the
      journal is reset to the new generation and `.new` is renamed over `hist4_XX.dat` (directory fsync); VERSION
      last. An interrupted build is re-run from the start (the old files stay valid until their rename).
12. **Split = growth, offline under LOCK exclusive, per file, resumable.** Doubling N of one file from the table
    alone: a slot stored in bucket j goes to 2j or 2j+1 by its top fingerprint bit (V4SplitSlot), the fingerprint
    shifts left, fpbits drops by one; the new flags are flag(2k) = old(k) | old(k-1), flag(2k+1) = old(k)
    (V4SplitFlags; k-1 wraps): a slot spilled from home h to j keeps every bucket from its new home 2h+bit to 2j+bit
    flagged. Written as `.new` + rename like a build; each file is self-contained, so an interrupted split of all
    files leaves some files split and some not, all valid; re-running finishes it. Rejects and remembered entries
    survive.
13. **PruneRejects** walks one file at a time, under its exclusive lock in portions of buckets, clearing reject slots
    older than the limit; daily as today.
14. **VERSION** = "pugleaf-history v4", format, bucket-size, files (16), salt, created: only index-wide values.
    b, fpbits and generation are per file in the headers (authoritative). On open every process checks VERSION, then
    each header against VERSION's bucket size and format; v2 code (new binaries) refuses a directory with VERSION.
15. **history-rebuild modes.** v2 modes -trim/-validate/-analyze/-convert-pagesize have no v4 form; v4 gets
    -v4-migrate, -v4-rebuild, -v4-split, -v4-verify (header/bucket CRCs, chain flags, load; per file under its shared
    lock, so it can run live), -v4-stats. Orphan slots (a group deleted and re-added, recover-db renumbering) are
    cleared by a rebuild with group DB top-up only if they are verified against the group DBs (option of
    -v4-rebuild).

## Size and speed (power-of-two sizing)
- 1.2 billion slots / 16 files = 75M per file; at build load <= 0.6 that is b = 16 (65,536 buckets x 16 KiB = 1 GiB
  per file, 16 GiB logical, build load ~0.56; split at ~0.85). lz4 saves in 4K steps: a 16 KiB bucket at load 0.56
  stores ~9 KiB -> ~12 KiB on disk, ~13 GB total; near load 0.85 ~16-17 GB. The ARC caches compressed blocks.
- Reads: one bucket per lookup, mostly from the ARC instead of the HDDs: the main gain.
- Writes: per op one bucket rewrite (16 KiB record) + journal; about like v2 per op. 4 KiB buckets cut it 4x and
  lower the false-"known" rate 4x, with no compression gain: wave 3 measures 16 KiB vs 4 KiB.

## ZFS (arc1-ca: ashift 12, lz4, no SLOG/L2ARC, txg 5 s; history dataset recordsize 64K, primarycache=all)
- Before the migration: `recordsize` = the chosen bucket size on tank0/go-pugleaf/data/history (applies to newly
  written files); the user's call; the tools warn when bucket size and recordsize differ.
- Copy-on-write: no torn buckets on ZFS; the physical journal gives the same on other filesystems.
- Fragmentation: in-place bucket writes relocate records; prune/verify scans slow down over months on HDDs; the ARC
  hides most of it; a rebuild or split rewrites sequentially.
- No mmap (ARC + page cache would hold the data twice).

## Not chosen
- v3: SQLite rowid table with 63 bits of MD5 as the key: ~17-18 bytes per row (~20-28 GB).
- Logical (op) journal; lock-free readers; a directory swap; rebuild from group DBs only; fastrange positions;
  unsalted MD5 (bucket targeting by peers).

## Open points (decide in design round 3 or wave 3)
- Checkpoint interval defaults (30 s / 64 MB) and parallel fsyncs: measured in wave 3.
- Default bucket size for arc1-ca after the wave-3 measurement (16 KiB vs 4 KiB).
- Xref fan-out cap value.

## Waves
### Wave 0 (inline, pugleaf-1) — rev 3 = 1447c75
- internal/history/v4_format.go: constants, salted key, bit extraction, slot, bucket CRC (flags + slots) and flags,
  split slot/flags, table header, journal header/records with batch numbers, VERSION (index-wide). Unit tests.
### Design review round 3
- Fresh Sonnet + Sol on plan rev 3 and wave 0 rev 3 (the round-2 findings and notes as the checklist).
### Wave 1
- slice `v4-table`: open/create, VERSION and header checks, LOCK/file locks (flock + LockFileEx, RWMutex,
  SameFile), bucket read/CRC/chain walk, insert/remove/reject with the rules of 6-7, flags, used-slot counter, flush
  with the physical journal and checkpoints, recovery (10), ErrV4Full. Owned: internal/history/v4_table*.go,
  v4_lock_*.go (new) + tests.
- slice `v4-resolver`: database-side resolver (message-id -> article_num per group, batched) and its wiring where the
  History is created (processor, nntp-server, web, fetcher, tools). Owned: internal/database/ (new resolver file),
  the History construction sites.
### Wave 2
- slice `v4-history`: History backend switch (VERSION decides v2/v4, LOCK in both modes, writer flushes to v4, the
  API of 7, PruneRejects in portions, admission and Errors accounting unchanged; v2 code kept for v2 mode and as the
  migration source). Owned: internal/history/ (history.go, history_config.go, history_rejects.go, v2 backend files).
- slice `v4-build`: history-rebuild -v4-migrate, -v4-rebuild, -v4-split, -v4-verify, -v4-stats. Owned:
  cmd/history-rebuild/.
### Wave 3
- slice `v4-callers`: expire-news -trim-history, nntp-transfer, mbox-importer admission, Xref batch (cap) on v4 where
  needed. Owned: cmd/expire-news/, cmd/nntp-transfer/, cmd/mbox-importer/, internal/nntp/nntp-xref.go (history call
  sites only).
- verifier: full checks; on a mbox-mo1 pool VM migrate a v2 sample to v4 (16 KiB and 4 KiB): size on disk, build time,
  insert rate (incl. a fetcher bulk-mode rate), lookup rate (hits, misses), Xref with crossposts, identical Exists
  answers vs v2 for a sample, kill -9 during flushes then recovery, a split, a torn-header simulation.

## Checks
Full test list (.claude/CLAUDE.md) on test hosts via jobq.sh (guard G1). Review council (on-disk format, history
index): round 0 then council rounds; every finding of the change fixed, Low included.

## Tests
- Encodings: slot, bucket CRC (flags covered, zero rule), table header, journal records with batch numbers, VERSION.
- Bit extraction for several b; split arithmetic; split with spilled slots and wrap-around (done in wave 0).
- Forced fingerprint collisions in one chain with different groups (both returned) and the same group.
- Probe chains: full buckets, flags on passed buckets, wrap-around, holes after removal, a flagged ring with a free
  slot (not full), a truly full file.
- Rules of 7: add clears reject, reject skipped with a location, remove of an absent slot counted.
- Journal: crash after COMMIT before table write -> recovered; before COMMIT -> discarded; torn tail; mismatched batch
  number or count; stale generation; torn table header restored from the journal; replay twice is a no-op.
- Locks: two processes (test helper re-exec) writer + reader, reader-triggered recovery, LOCK exclusive makes opens
  fail fast; in-process readers vs writer goroutine (RWMutex); SameFile check.
- VERSION/header mismatch refused; v2 code refuses a v4 directory; migration refuses while v2 files are locked by
  another process.
- Migration from a v2 fixture (locations, rejects, expired-not-trimmed) + group DBs gives the same Exists answers as v2.

## End-to-end
On a mbox-mo1 pool VM: migrate a v2 sample to v4, then importer/fetcher offering known and new message-ids:
duplicates found, new ones accepted, ARTICLE by message-id served for crossposts; expired-not-trimmed ids still
refused; numbers for size and speed against v2.
