# Plan: configurable history page cache and mmap size

## Context
User request 2026-11-27 ("yes let's try it"), after measuring the arc1-ca import: CPU 13% of one core, 11 goroutines
blocked in SQLite (cgo execSync), disk ~1000 reads/s at 15 MB/s (seek-bound), 82% of articles since 13:00 already
present (duplicate checks), history index 57 GB vs 31 GB RAM (ZFS ARC 6.9 GB of max 20 GB). The history databases
(16 files hashdb_<x>.sqlite3, internal/history) use a fixed SQLite page cache of 8 MiB per connection
(`historyDSNParams` `_cache_size=-8000`, internal/history/history_config.go:227) with up to MaxOpenPerDB=16 connections
per file (history sqlite3_sharded.go:96-101, initOpen=maxOpen keeps them idle with their caches), and a fixed
`PRAGMA mmap_size = 16777216` (16 MiB, history_config.go:245, ConnectHook applyPerformanceSettings). With a large mmap,
reads are served from the shared Linux page cache (shared by all connections and all processes on the same files).

## Design
- HistoryConfig gets two fields (defaults keep today's behaviour exactly): `PageCacheMB int` (SQLite page cache per
  connection, default 8 -> `_cache_size=-8000` as now) and `MmapMB int` (PRAGMA mmap_size per connection, default 16).
  0 = default. Upper bounds with clamping and a log line (e.g. page cache <= 4096 MiB per connection, mmap <= 1 TiB;
  pick sane caps and document them). The DSN is built from the config instead of the const; the ConnectHook gets the
  mmap value (closure or registered driver per value — keep it simple and race-free; the driver registration happens
  once per process, so pass the value without re-registering, e.g. set mmap via the DSN or exec the PRAGMA after open on
  each connection through the hook reading a package value set before first open — choose and justify).
- Log the effective values once at history open: "[HISTORY] page cache N MiB per connection (max M connections per
  file), mmap K MiB per file".
- Wiring: internal/processor/processor.go builds the HistoryConfig (processor.go:135) — add a way for callers to set the
  two values (e.g. exported package vars in processor, or fields on the processor options) with defaults unchanged.
- mbox-importer flags `-history-cache-mb` and `-history-mmap-mb` (0 = default), README rows. Also nntp-fetcher and
  nntp-server flags only if it is a one-line pass-through each (else leave them for later, say so).
- No change to schema, routing, batching or the writer.

## Waves
### Wave 1
- slice `history-cache`: owned internal/history/history_config.go, internal/history/history sqlite3_sharded.go,
  internal/processor/processor.go (wiring only), cmd/mbox-importer/main.go + README.md (flags), optional
  cmd/nntp-fetcher/main.go and cmd/nntp-server/main.go (one-line pass-through), tests in internal/history.
  Tests: default config yields exactly the old DSN params/pragmas (cache_size -8000, mmap 16777216); custom values are
  applied on every new connection of every shard (query PRAGMA cache_size / mmap_size on several pooled connections);
  clamping; importer flag parsing passes the values through.

## Checks (test hosts only, guard G1)
gofmt -l; go vet ./...; go build ./...; go test -race -count=1 ./internal/history/... ./internal/processor/...
./cmd/mbox-importer/... (plus ./cmd/nntp-fetcher/... ./cmd/nntp-server/... if touched). A test that fails on the base.

## End-to-end
Test VM: mbox-importer -data ./data-test-histcache -history-mmap-mb 256 -history-cache-mb 64 on a small mbox; the log
shows the effective values; import succeeds. On arc1-ca afterwards (deploy needs the user's OK): restart the importer
with larger values and compare articles/min and zpool read ops with today's baseline.

Review council applies (history index).

## Outcome (2026-11-27)
- Worktree /claude/trees/go-pugleaf/agent-a5b5e8e303c26a38c, branch worktree-agent-a5b5e8e303c26a38c: 232cebf (knobs),
  5766052 (round-0 notes: HistoryConfigFor + wiring test, docs, test hygiene, -history=false warning), 6bdd2cb (docs nits).
  Merged into testing-001 (not deployed: the user chose the ZFS ARC change on arc1-ca first, which gave ~2.4x).
- Review: round 0 Haiku 8, Sonnet 9, Luna 9, Astra 9; council r1 Sol 9, Sonnet 9; no findings. Reports:
  /claude/projects/go-pugleaf/council-histcache-2026-11-27/.
- Notes left: nntp-fetcher/nntp-server flags not added; mmap capped at 2047 MiB by the bundled SQLite; on ZFS mmap pages
  are held twice (ARC + page cache).
- arc1-ca measurement 2026-11-27: ARC 7.3 -> 18.2 GB (user raised zfs_arc_min 16G / max 24G, primarycache=metadata on
  tank0/archive.org): main importer ~820 -> ~1960 articles/min, disk reads ~980/s -> ~490/s.
