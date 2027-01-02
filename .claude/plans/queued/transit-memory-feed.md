# Plan: pure transit mode — trade from memory, backlog DB only for what peers could not take

## Context
The user (2026-12-09): a pure transit server has no reason to keep articles in group DBs once every peer has taken
or refused them. Trade fully from memory; an extra backlog DB stores only the articles that could not be traded to
peers, bounded like expiry (days / max articles). Crash safety is the user's least concern ("as long as the dbs are
mostly safe and we have zfs below"): losing the in-memory window on a crash is accepted; the DBs must stay
consistent (SQLite transactions, WAL). The user: "there will always be loss in articles on a crash ... there might
always be something in the race"; "if we accepted it, we accepted it. if we crash in the meantime, those articles
are lost in translation. I accept that". So: an accepted article (answered 235/239) is held in memory until every
peer has it; it reaches disk only through the backlog spill or the shutdown flush, never through a per-article
write or fsync on the accept path; no crash-recovery machinery beyond consistent DBs; reviewers treat crash loss of
accepted, not yet traded articles as by design.

Today (testing-001 e4d4ef54):
- Intake (internal/common/intake.go, internal/nntp nntp-cmd-ihave/takethis/post, internal/processor ProcessArticle)
  stores every accepted article in its group DB(s) through the batch writer (internal/database db_batch.go).
- Outgoing feed (plan nntp-peering): database.SetFeedHook calls internal/feed/enqueue.go at the batch writer's
  commit point; the enqueuer picks the peers whose patterns match and writes rows (peer_id, message_id, newsgroup)
  into data/cfg/feed-queue.sq3 (internal/feed/queue.go: Claim with lease, Done, Defer, Prune after
  DefaultGiveUpAge 3 days, stats). The sender (internal/feed/sender.go) reads the article text from the group DB at
  send time. nntp-server -feed (default on).
- Transit setup seeds PeerArticleMaxAgeHours 168; expire-news -peer-cutoff and the delayed history trim expire
  transit articles by age. History: internal/history (v3 SQLite work in progress, plan wip/history-v3.md: this plan
  depends on its final API for presence checks and trims; schedule after history v3 lands).

## Goal
A `transit` mode (nntp-server flag and/or config key, off by default; reader mode unchanged) in which:
1. Intake runs every check it runs today (size cap, Path loop, injection/date limits, peer intake policy,
   duplicate check against history and in-flight), records the message-id in the history, and does NOT write group
   DBs, threading, overview or FTS.
2. The accepted article is held in memory once (headers+body bytes, newsgroups, arrival time) with the set of peers
   that want it (same pattern/Path rules as the enqueuer). An article no peer wants is dropped after the history
   write.
3. Per peer, the sender offers from memory (CHECK/TAKETHIS streaming, IHAVE fallback, as sender.go does now). A
   terminal outcome (accepted, refused/duplicate, rejected) removes the peer from the article's set; an empty set
   frees the article.
4. Memory is bounded: a per-peer cap and a total cap (articles and bytes, config). When a peer is down, deferring,
   or its share is full, its pending articles spill to the backlog DB.
5. Backlog DB (one SQLite file of its own, e.g. data/cfg/transit-backlog.sq3, WAL): article stored once
   (message_id PK, blob, newsgroups, arrived, size) + pending rows (peer_id, message_id, attempts, next_attempt,
   last_error). Limits: max age (days), max articles and max bytes, per peer and in total; oldest dropped first,
   logged per peer like Prune today. An article row goes when its last pending row goes.
6. The sender drains a peer's backlog when it is reachable again, interleaved with new traffic (new traffic must
   not starve the backlog, nor the other way round), oldest first, respecting the peer's age limit (drop what the
   peer would refuse as too old).
7. Clean shutdown fans out first (the user: "should fan out first, so nothing is saved"): stop taking new
   articles (listeners closed / incoming offers deferred), let every reachable peer drain its in-memory queue
   (bounded by a drain deadline, config, e.g. 30-60 s), and only then write what is still pending (peers down,
   refusing to answer, or past the deadline) to the backlog DB. Normally nothing is saved. Startup loads nothing
   into memory (the backlog is served from disk). A crash loses the in-memory window only.
8. Web gateway and reader ARTICLE/HEAD/BODY on a transit node answer 430 / "not stored" cleanly; NNTP peers'
   IHAVE/CHECK/TAKETHIS answer from history and in-flight state as now.
9. Observability: per peer in-memory depth, backlog depth/bytes, oldest age, drops by limit, offered/accepted/
   refused/rejected/deferred (feed_stats as now), exposed where peer stats are shown today (admin peer stats).

## Open design points (decide in wave 0 with a short design note; ask the user where marked)
- Mode switch: flag vs config key; what happens to existing group DBs and feed-queue.sq3 on a node switched to
  transit (leave untouched; feed-queue rows of a reader node are not migrated). Ask the user.
- Memory caps' defaults: size for the real load, the user: "10k articles/day in 2026 text feeds" (~0.1/s, a few
  KB each: tens of MB per day at most), so small caps (e.g. per peer 10k articles / 64 MiB, total 256 MiB) cover
  hours of a peer outage before anything spills; no need for elaborate memory accounting.
- History retention on a transit node: at least the largest peer age limit (PeerArticleMaxAgeHours); trims as
  today.
- Interaction with the existing feed path: transit mode replaces the commit-point hook + feed-queue for that
  node; reader mode keeps today's path unchanged (no behaviour change for existing installs).

## Waves (each wave: round 0 + council; NNTP intake, feed locks/goroutines and on-disk formats are council paths)
- Wave 0 (inline): design note (data structures, caps, ownership/locking of the in-memory store, shutdown order),
  config keys/flags, backlog DB schema with PRAGMA user_version.
- Wave 1: transit intake path (no group DB writes; history + in-flight dedupe; peer selection) + in-memory store
  with refcounts and caps; unit tests with fakes.
- Wave 2: backlog DB (spill, limits, prune, drain order) + shutdown flush; tests incl. limits and a crash-like stop
  (no flush) leaving a consistent DB.
- Wave 3: sender integration (memory first, backlog drain, per-peer fairness, age-limit drops) + stats/admin view;
  e2e with nntp-testkit peers: one peer down for a while then back, one slow, one refusing.
- Wave 4: docs (transit mode, limits, what a transit node does not serve), WebCachingProxy/INN examples if needed.

## Checks
gofmt -l; go vet ./...; go build ./...; full go test -race list of CLAUDE.md on test hosts only; new tests fail on
the base and pass on the head per wave; no timing asserts (fake clocks, channels).

## End-to-end
On test hosts: an upstream feeder (nntp-testkit or INN on .118-style VM) offers N articles to a transit node with
three peers (accepting, down then up, refusing); check: no group DB files created, history holds all ids, peer 1
got everything from memory, peer 2 got its backlog after coming back (minus age/limit drops, logged), peer 3
refused all, memory freed, backlog empty at the end; a SIGINT mid-run flushes to the backlog; a SIGKILL loses
only the in-memory window and leaves the backlog DB consistent.

## Scale profiles (the user, 2026-12-09)
- Text trader: "10k articles/day in 2026 text feeds" — tiny; memory caps cover hours of a peer outage, backlog
  spill is the normal path for a down peer, shutdown = fan out, then save the rest (point 7).
- Binary trader: "600TB/daily or ~8GB/s". There the memory window is seconds, a disk backlog cannot absorb a down
  peer at line rate, and the design changes:
  - Shutdown: "stop accepting, answer incoming peers with retry later, fan-out what's in memory, and shutdown
    cleanly": CHECK -> 431, IHAVE -> 436 (both "try again later"); TAKETHIS has no "later" answer: articles
    already on the wire of a TAKETHIS stream are read and either taken into memory (if the drain still runs) or
    the connection is ended with 400 (RFC 4644/3977 service temporarily unavailable) — decide in wave 0;
    then drain memory to the reachable peers (deadline), then exit. Whatever is left (down peers) is dropped and
    logged per peer, or spilled only for peers whose backlog is enabled (see next point).
  - Back-pressure instead of spill: when the memory cap (bytes) is reached because peers are slower than the
    intake, answer new offers with 431/436 (upstream retries later) rather than writing articles to disk.
  - Backlog per peer is optional and hard-capped in bytes and age (off by default for a binary profile; a down
    peer catches up from its own upstreams, as with innfeed/Diablo). Caps in bytes, not article counts.
  - The hot path must stay allocation- and copy-light (one buffer per article shared by all peers, refcount),
    no per-article SQLite work at all; history writes batched.
  - Measure on a test host with a synthetic binary-sized load (yEnc-sized bodies) before choosing defaults;
    8 GB/s itself is beyond the test hosts, so test the mechanisms (back-pressure, drain, caps) at lower rates.
- The profile is a config choice (e.g. transit profile text|binary setting the defaults); the mechanisms are the
  same code.

## Status (audit 2026-12-22)
Mostly covered by pure-transit (v0.6.43-0.6.49). Left only if wanted: an optional per-peer disk backlog when a peer is down or its RAM queue is full.
