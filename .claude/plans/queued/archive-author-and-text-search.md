# Plan: From search over the whole archive (address index + bloom filters per group), one pass on arc1-ca

## Context
2026-12-22, from a chat request: "clicking the username should bring me a page with
their posts", "indexing, full-text search", "bloom filter ... we do bloom filters and search using those". The archive
on arc1-ca: 1,763,619,679 articles in 136,796 groups with articles (145,512 groups listed), largest group 19.9M
articles, one SQLite DB per group (data/db/<md5>/<name>.db), 6.81 TB on ZFS (compressratio 1.85x), 32 GB RAM,
HDD pool (4x 3-way mirror). There is no author or text index: a search for one poster (2026-12-22)
had to read every group DB completely
(about 1,000 groups per 15 minutes for the large groups at the start, days for all).

Constraints: a central author->article table would have 1.76 billion rows (tens of GB, too big for this machine's
RAM and slow on HDD); a central FTS5 index over 6.8 TB of text is out. Group DBs stay the source of truth. Operator
settings go to the main DB and the admin page, never a CLI flag (user rule). Smallest change first; measure first.

## Scope (the user, 2026-12-22)
"Make it easy for now. One pass only is needed, then frequent updates." Only our install (arc1-ca). Other installs
that want it later need a full rebuild of their own: out of scope, no migration path, no generic tooling for them.
"Once this is done, we're mostly done with the code too." Keep every part as small as it can be.

## Where the conversion runs (the user, 2026-12-22)
- feed-us-oh (80 threads, 251 GB RAM, 1.67 TiB of disk, 10 Gbps, 330 TB/month; the user says what runs there).
- "It can only go in batches and back": group DBs are copied from arc1-ca in batches, converted on feed-us-oh, and
  copied back to arc1-ca; arc1-ca stays the archive. One pass per group: reorder by date (the planned renumbering),
  author_key column + index, author bloom filter. Message-ID links survive the renumbering.
- Space: ~12.6 TB uncompressed in total (6.81 TB on ZFS at 1.85x); on zstd ZFS ~4-5 batches.
- Limit: arc1-ca's link is 1 Gbit/s (the user, 2026-12-22): 6.81 TB = ~16-17 h each way uncompressed; with zstd on
  the wire (rsync --compress-choice=zstd or tar|zstd|ssh, data compresses ~1.85x) ~3.7 TB = ~9 h each way. Start after
  the final BWH run; a group is read-only on arc1-ca while its batch is out.
- Setup done 2026-12-22: a container there (Debian 13, 80 cores, 192 GB, 1.46 TB on ZFS with zstd). Batches of ~3 TB
  uncompressed (~4-5 batches).
- Threads (the user, 2026-12-22: "when threads are built up we have the conversations too"): the archive was
  fetched with -no-threading; build the threads in the same pass per group, after the reorder (thread roots are
  article numbers, so they must come after the renumbering). Links from outside should go by Message-ID; the article
  page found by Message-ID should show its thread, so no outside link depends on article numbers.
- Open: how arc1-ca serves a group while it is away (read-only proposed).

## Design
(revised 2026-12-22 after reading the code: no address parser exists; articles are inserted in several places,
internal/database/db_batch.go query_processOverviewBatch, queries.go query_InsertOverview / query_ImportOverview, and
the importers. So the key is computed by SQLite, not by Go code at each insert.)

1. Author key as a generated column in each group DB, no change to any insert path:
   `ALTER TABLE articles ADD COLUMN author_key TEXT GENERATED ALWAYS AS (<expr>) VIRTUAL;`
   `CREATE INDEX idx_articles_author ON articles(author_key, date_sent);`
   <expr> takes the address from the two From forms of Usenet: `Name <addr>` -> the part between < and >;
   `addr (Name)` or a bare address -> the part up to the first space; trimmed, lower-cased. Munged addresses
   (`stel...@`) stay as they are, encoded names (`=?utf-8?...`) don't matter because only the address is used.
   A VIRTUAL column costs no space in the rows; only the index stores the key. The index build reads every row once
   and writes only the index: this is the "backfill", done by the batch conversion on feed-us-oh, not on first open.
   The column must NOT come as an automatic group migration (it would build the index the first time the web or
   the fetcher opens a large group). No fallback code: the From search is simply off while the bloom file is missing.
   Optional (the user, 2026-12-22: "bloomfilter needs more space and ram? should be optional too"): without the bloom
   file nothing is loaded and no updater runs (0 RAM, 0 work); the From search is off. Only the one pass creates the
   file and the index. All or nothing (the user, 2026-12-22): every group gets its filter, no exceptions; the archive
   is text only, no binary groups. Size = distinct (address, group) pairs x ~10 bits: 88 M pairs (20 posts per address
   per group) = ~110 MB, 880 M pairs (2 per address) = ~1.1 GB; spam with made-up senders and one-time posters push it
   up. The number of pairs is the key figure of wave 0; with it, decide 1% or 5% false positives and RAM vs mmap.
   Plus the address index in each group DB (estimate: a few % of the DB size), also measured in wave 0.
   Same expression in Go (internal/common) for the /search?from=<address> URL and for tests, kept equal by a test that runs
   both on a list of real From headers.
2. Per-group author bloom filters, central, in RAM of the web process:
   - one file (data/cfg/author-bloom.bin): per group its id, a high-water article number, and a bloom filter
     (about 10 bits per distinct address, 7 hashes, ~1% false positives; size per wave 0).
   - built from the index (`SELECT DISTINCT author_key FROM articles`, an index-only scan) in the same batch pass.
   - kept current without false negatives: the web process compares each group's high-water mark with the newsgroups
     table (one query) and adds the authors of newer articles (`WHERE article_num > hw`, primary-key range) to that
     group's filter, every few minutes and before answering if a group is stale; the file is rewritten from time to
     time and at shutdown. Article numbers change only in the reorder, which rebuilds the filters anyway.
   - lookup: test the key against all ~137k filters (~1 M hash probes, milliseconds), open only the groups that say
     "maybe", query them by the index, merge by date.
3. Web: no address pages of their own (the user, 2026-12-22: "such pages we don't need, only for search"; and
   "there are no real usernames in usenet": a From line is unverified text). Search gets a From field:
   /search?from=<address> lists the posts whose From address is <address>, across groups, newest first, paged; at most
   N candidate groups per page; the results never name a person, and one line says Usenet From lines are not verified.
   Who may use it is an admin switch (main DB setting on the admin page): public or logged-in users only.
   The From address in the article view may link to that search (only shown to those allowed to search). Hidden and spam articles stay hidden. Links to
   articles go by Message-ID.
4. Text search: later and separate (the user: "we'll check on that FTS later").

## Waves
### Wave 0 (measure, no code change on live data)
- On arc1-ca, read-only and idle-priority: for a sample of groups (small, medium, the 20 largest) count distinct author
  keys, distinct words, average From length; extrapolate the index size, the bloom sizes and the backfill time.
  Result into this plan before any coding.
### Wave 1
- slice `author-key`: the SQL expression and the same function in internal/common, tests on real From headers.
- slice `author-column`: conversion step that adds the column + index to a group DB (not an automatic migration),
  feature check in the readers, tests with a scratch data root.
### Wave 2
- slice `author-backfill`: the batch tool for feed-us-oh: per group reorder, threads, author column + index, bloom
  entry; resumable, progress in the main DB, -data scratch root in tests.
- slice `author-bloom`: build/update of the per-group author bloom file, loader, lookup API (internal/database or a
  new internal/search package), tests for false-negative freedom.
### Wave 3
- slice `from-search`: search page with a From field (/search?from=), results list, link from the article view, paging
  limits, tests.
### Wave 4 (separate decision)
- word blooms and per-group FTS5 on demand, admin settings.

## Checks
gofmt -l; go vet ./...; go build ./...; go test -race on the touched packages and the CLAUDE.md list (test hosts only,
guard G1). Review per slice (approval.md Review council: migrations, intake, web pages are council paths).

## End-to-end
Scratch data root with a few groups and known authors: backfill, build the bloom file, open /search?from=<address> and get
exactly that author's posts across groups; a key not present opens no group DB (bloom says no).

## Open questions for the user
- Key by mail address only (recommended: simple and reliable; a person with several addresses needs several searches)?
- Decided (the user, 2026-12-22): public or login-only is an admin switch (setting in the main DB + admin page, no CLI
  flag). Proposed default: login-only; the default is still to confirm.
- Full text (wave 4): decided "later" (the user, 2026-12-22).
