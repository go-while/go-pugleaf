# Plan: history index v4 (own file format, 8 bytes per entry)

Status: wip (2026-12-29). Replaces the parked design (rev 3) and builds on the prototype of 2026-12-24 (f8df1211, its
plan section "Prototype and measurements" holds all numbers). Branch history-v4, from testing-001 5d9ef419.

## Goal
v4 in testing-001 beside v2 and v3. A history directory becomes v4 only when the operator runs `history-rebuild
-v4-build`; nothing else creates one, and no default changes. Measured at 100M ids: 8.7 bytes per id (v3 21.5, v2 37.8),
inserts 5.4x v3, ~10 MB of process memory.

## What stays from the prototype
- 16 table files of 2^b buckets of 16 KiB. Bucket = CRC, flags, 2047 slots. Slot = 40-bit fingerprint, 22-bit value
  (group id or reject day), 2-bit code. A full bucket spills locations into the next one only; both full = ErrV4Full.
- One redo journal (slot-level entries, fsynced before the tables are written), one flush lock, checkpoints.
- Readers take no lock and check the CRC. No article numbers in the index.

## What changes
1. **v3's key.** The v4 key is V3Key (top 64 bits of the salted MD5, same salt): 4 bits file, b bits bucket, 40 bits
   fingerprint, so b <= 20 (34 billion slots). V4Key, Bits64 and an own salt go away; KeyOf, AddLocationByKey and
   RemoveLocationByKey work on v4 as they are (the unused low bits are masked).
2. **v3's directory frame.** The first line of VERSION names the format, and every opener (Format Auto) follows it. The lock is
   history.init.lock: v4 holds it shared while open, a build exclusive. No LOCK file and no format config; only
   V4Resolver is added (see slice 3). Old binaries refuse the directory (unknown VERSION line).
3. **One way in: from v3.** `-v4-build` reads the 16 hist3 files in key order and writes the buckets one after the other
   (no spill files, little RAM). A v2 index or the group databases go through the existing `-v3-migrate`
   (`-from-group-dbs`) first. So there is no second scan, merge or MANIFEST. The v3 files stay as the way back.
4. **Publish.** Under the exclusive lock: write hist4_X.dat.new and the journal, fsync, rename, fsync the directory, keep
   VERSION as VERSION.v3, then replace VERSION: that is the commit point. A stop before it leaves a working v3 index;
   run it again. The files are staged inside the history directory, because it can be a mountpoint.
5. **Growing.** `-v4-build` on a v4 index doubles the buckets file by file (bucket j goes to 2j and 2j+1). Each file is
   replaced by a rename and is valid alone, so a stopped run is just run again. Each doubling costs one fingerprint bit
   (FPBits in the header, lookups mask it). Rejects and remembered ids survive.
6. **Fixed file headers.** The used-slot count leaves the header, so a flush journals and writes only buckets, and there is
   no header to tear. The load is estimated from a sample of buckets at open; -analyze-only counts exactly.
7. **Recovery** (after the review of the prototype's protocol, findings F1-F6 in
   /claude/projects/go-pugleaf/reviews/history-v4-2026-12-29/protocol.md):
   - F1: the journal position moves only past a batch that is in the tables. After any error the next catch-up repairs it.
   - F2: the journal is fsynced before a replay.
   - F3: a replay merges the batches and writes each bucket once, so no lookup sees an older state. A lookup that hits a
     half-written bucket runs the catch-up. A batch of a killed writer that is only in the journal shows up with the next
     write or open; v2 and v3 lose such a batch.
   - F4: the journal holds the checksum of every changed bucket. Damage it can not repair stays unreadable.
   - F5: a checkpoint empties the journal before it writes the new header, so a lost header means an empty journal.
   - F6: VERSION is read under history.init.lock, which stays held; the table files carry an id of the salt.

## Slices
| # | Slice | Content | Code | Tests |
|---|---|---|---|---|
| 1 | backend | format, open/recover, lookups, writer, checkpoint, reject prune, verify, table builder, dispatch in history.go | 1,600 | 700 |
| 2 | build | -v4-build from v3, growing, -analyze-only, recordsize warning | 350 | 300 |
| 3 | numbers | article numbers from the group databases for -xref full, with a limit per article (after the user's answer) | 150 | 150 |
| 4 | maintenance | top-up, -trim, -validate, -analyze on v4; expire-news -trim-history; README | 300 | 300 |
| 5 | measure | recordsize 16K, buckets of 16 KiB against 4 KiB, on HDDs; the benchmark tool does not land | - | - |

About 3,850 lines with tests; the prototype had 5,300 without slices 2 (growing), 3 and 4.
Every slice: full test list on a test host, then one frozen commit to history-v4-review, at most two rounds.

## Limits, on purpose
- A new Message-ID is wrongly taken as known about once per billion (v3: about 0.07). Documented in the README.
- The table has a fixed size. Above load 0.85 the log warns at every open; the answer is `-v4-build`.
- Group ids above 4,194,303 are refused and counted as errors.
- No Windows: without flock v4 refuses to open (waits for the user's answer).
- On ZFS the history dataset needs recordsize = bucket size (waits for the user's answer).

## Questions to the user (2026-12-29, open)
1. No article numbers in v4? Recommended: yes. 2. recordsize=16K required? Yes. 3. First version without Windows? Yes.

## Progress
- Slice 1 (2026-12-29): 7fb4dc07. Review round 1 (/claude/projects/go-pugleaf/reviews/history-v4-2026-12-29/slice1-round1.md): 5 findings,
  all right, all fixed: B1 a failed checkpoint is seen by processes that are already open; B2 sequence and end of the
  journal move together; B3 a lookup that needs two buckets takes the write lock; B4 the builder merges keys that are one key
  in v4; B5 batch lookups count an id once. The reviewer's 10 tests pass on the fix.
- Slice 2 (2026-12-29): -v4-build (from v3, or doubling), -analyze-only on v4 as the check. An end-to-end run with the
  real programs passed: import into v3, build, import into v4, damage found, back to v3 and top-up.
  Review round 1 (slice2-round1.md there): B1-B5 closed; C1 (a full bucket could push out a stored reject), C2 (an interrupted
  doubling is always finished, -force doubles anyway), C4 (old build files go before the space check) and C5 (an interrupt
  stops the doubling) fixed. C3 (an idle v3 process without any open file) is a note: every program that opens the history
  keeps the main database open for its whole life, and the build looks for that.
- Slice 4 (2026-12-29): top-up, -trim and -validate-only on v4 through the v3 code, with V4Reader and a mask for the key bits v4
  does not hold; README. expire-news needed no change. End-to-end run with the real programs: validate, trim, import again,
  two importers and a top-up at the same time.
  Review round 1 (slice4-round1.md there): slice 2 closed; D1 (a location that moves during a live check was counted twice) and
  D2 (an unreadable sample made the space estimate zero) fixed, README corrected: 9 bytes per id need compression.
- 100 million ids with this code (CT 100, busy host): 9.4 bytes per id on ZFS (128K records), 8 s to write the tables, nothing
  lost after a kill. Inserts in turns with the prototype, 5 s each: 10,300 per second, prototype 12,000, with the buckets
  written in ascending order (now in) 14,200; the rates of one version differ by a factor of two from run to run.
  Review round 2 (slice4-round2.md): passed at 556e2fa5, no open finding in slices 1, 2 and 4.
- 16 bugs put back on purpose, one for every repair path, are all caught by the tests.
- Open: slice 3 (waits for answer 1), slice 5 (waits for the disks of arc1-ca, after the fetches, about 2 January).
- 2026-12-30: merged into testing-001 together with history v5, now with 32-bit article numbers (12 bytes per entry, 65% fill). Open: slice 3 and the
  measurement on the hard disks of arc1-ca (slice 5).
