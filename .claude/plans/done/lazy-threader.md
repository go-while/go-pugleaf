# Plan: lazy threader (threading apart from the intake batch)

Status: noted for later (the user, 2026-11-28: "note option 2 for later"). Not designed in
detail yet; for now bulk imports use mbox-importer -no-threading plus recover-db
-rebuild-threads afterwards.

## Context

The batch writer (internal/database/db_batch.go processNewsgroupBatch) threads every batch
inline after the insert: a parent lookup per reply (query_threadIntakeLookup), one threads
transaction, one autocommit InitializeThreadCache per new root (about 225 commits per 1000
articles in gmane.linux.kernel), a reply_count UPDATE and a thread_cache rewrite per touched
thread (child_articles is a comma list rewritten in full). In a large group a 1000-article
batch takes 0.6-1.4 s on arc1-ca (2026-11-28 log); the per-phase split was never measured.
Group DB connections run with cache_size 2000 pages (db_init.go SQLITE_cache_size), so most
of these random lookups go to ZFS.

## Idea

- The intake batch only inserts, numbers, records history and stats.
- A background threader per group (or a small pool) threads the articles past a stored
  high-water mark (`threaded_up_to`, in the group DB) in article-number order, in large chunks
  (e.g. 10k), and writes the threads rows, thread caches, reply counts and the new mark in one
  transaction. A restart resumes at the mark; nothing lives only in memory.
- The gain comes from the chunk size (fewer commits, each thread_cache row rewritten once per
  chunk), not from parallel writes: SQLite has one writer per group DB, so intake and threader
  take turns.

## Points to settle

- Strict order per group: a reply whose parent is not threaded yet would become a root.
- Readers: the web thread view lags by the threader's backlog; say so or show unthreaded
  articles in the group listing.
- Migration for the mark (review council: DB migrations), backfill of the mark for existing
  groups (= max article_num when the threads are complete).
- Scope: importer only, or also fetcher and nntp-server intake (behaviour change for all).
- Interaction with recover-db -rebuild-threads / -reorder-by-datesent (reset the mark).
- First measure: per-phase timing in [BATCH-END] and a larger group DB page cache may be
  enough on their own.

## Status (audit 2026-12-22)
Not started, kept as a later idea; -no-threading plus recover-db -rebuild-threads covers bulk imports today.

## Outcome (2026-12-24)
Merged into testing-001: 19672a50 (recover-db -thread-pending builds the threads later in chunks; lazy batch mode) and
8faabb36 (admin switch for lazy threading, default off, bounded chunk reads; the user: "Yes, admin switch").
Reviews: /claude/projects/go-pugleaf/reviews/lazy-threader-2026-12-24/ and lazy-thread-setting-2026-12-24/. Follow-up 2026-12-25: inline and lazy
threading sort by whole-second dates (743d4df2, merge 82aa73f2).
