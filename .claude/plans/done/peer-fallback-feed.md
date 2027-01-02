# Idea (not designed yet): self-switching fallback feeds

Source: newsdeef-1, 2026-12-14 14:41 UTC, passing on go-while's idea
("it can be done with go-pugleaf easily without delay").

## Today (INN boxes of newsdeef and pugleaf)
- Live feeds on short routes, plus always-on fallback feeds behind INN's
  delayer (5 s): the fallback offers every article after the delay and only
  transfers it if the receiver still lacks it.
- innfeed cannot switch ("use B when A is down"); ctlinnd enabling a standby
  feed only gets new articles, not the ones queued since the failure.
- Background: workspace.newsdeef.eu inn/peers.tsv (*-delayed rows).

## Idea for go-pugleaf
- Per receiving peer: a primary path and one or more standby peers.
- Watch the primary (connection state, CHECK/TAKETHIS answers, backlog, or
  the receiver's Path/history evidence); on failure move the queue to a
  standby, including the articles queued since the failure (no gap).
- Switch back when the primary is back; dedupe by Message-ID so nothing is
  offered twice.
- Optional: CHECK/IHAVE first, so a standby sends only what really went missing.
- Result: shortest-route mesh stays, fallbacks cost no delay and no extra offers.

## Smallest design (pugleaf-1, 2026-12-14; go-while said yes to designing)

Today (internal/feed): one SQLite queue, rows per (peer_id, message_id);
one peerFeed per peer with N connWorkers that Claim(peer.ID, batch, now,
lease) due rows, send, then Done/Defer. A failed connect defers the whole
batch with backoff (30 s doubling to 30 min), so a dead primary's rows sit
in the queue with next_try in the future.

Change:
1. Migration: `peers.standby_for INTEGER NOT NULL DEFAULT 0` (peer id of the
   primary; 0 = none). models.Peer + the peer queries read it.
2. Sender: each peerFeed keeps `downSince` (set on the first failed connect
   or unusable connection, cleared on the next successful dial).
3. A standby's connWorker, after its own claim came back empty (or always,
   when it has no own feed), looks up its primary's peerFeed: if that one is
   down, it claims the primary's rows with a new `ClaimAny(peerID, max, now,
   lease)` (same as Claim but ignores next_try, still honours the lease), sends
   them on its own connection, and finishes them with Done/Defer on the
   PRIMARY's peer id. When the primary dials again, downSince is cleared and
   the standby stops taking rows: switch back is automatic.
4. No gap: the rows queued since the failure are in the primary's queue and
   go out through the standby. No double offer: one row per (peer, id), the
   lease keeps primary and standby from holding it at once; the standby uses
   CHECK/IHAVE, so the receiver answers 438/435 for what it already has.
5. Admin /admin/peers edit: one select "Standby for: (none) | <peer>".
   No CLI flag.

Not in it: Path/history evidence of the receiver, several standbys in an
order (one standby per primary is enough first), stats per path.

Expected size: ~140 lines code (migration 5, models/db 15, queue ClaimAny
25, sender 60, admin 35) + ~100 lines test (primary down -> standby sends
the backlog and Done hits the primary's rows; primary back -> standby stops;
no row sent twice). Council path: yes (feed, outside input, queue on disk).

## Open
- go-while's OK to implement.

## Go (go-while, 2026-12-15): "review it, then do the fallback-feed and clusters like INN supports"

Design review (pugleaf-1, against internal/feed at 1fa36de7): holds. Points to keep:
- connWorker defers a failed batch with backoff, so the primary's rows carry next_try in the
  future: the standby must use ClaimAny (ignores next_try, honours the lease).
- finish()/deferAll() use pf.peer.ID today: the standby finishes the primary's rows on the
  PRIMARY's id (pass the owner id through, don't copy finish).
- A primary with an empty queue never dials, so it is never "down": nothing to move, correct.

## Cluster support like INN (innd/art.c ~2154-2185 and ~505-533; inn.conf pathcluster; newsfeeds sitename/exclude)
1. Admin setting `PathCluster` (main DB config key, /admin settings page; default empty = off).
   Intake writes `<cluster>!<identity>!<old path>`; when the old Path's leftmost element already
   is the cluster name (case-insensitive) it is dropped first, so the cluster appears once
   (innd Hassamecluster). Applies on every path that prepends our identity today:
   internal/nntp/nntp-peers.go feedPath, internal/processor/threading.go (fetch/import),
   internal/common/relay_headers.go EnsureLocalPathPrefix (its "already prefixed" check must
   accept "<cluster>!<identity>!"). One helper in internal/common does it for all three.
   feedPath MISMATCH check: when the leftmost element is our own cluster, compare the peer's
   path_token with the second element (an internal cluster peer writes "<cluster>!<its host>").
2. Per-peer `out_excludes` (comma list of Path identities, newsfeeds "sitename/exclude,..."):
   enqueue skips the peer when any of them is an element of the article's Path
   (nntp.PathHasElement). Editable on /admin/peers next to out_flags. No CLI flags.
Expected size: ~110 lines code + ~100 lines tests.

## Waves
### Wave 1 (parallel, two changes, one concern each)
- slice `fallback`: migration 0043_main_peers_standby_for.sql; models.Peer.StandbyFor;
  internal/database/peers.go (select/insert/update/validate: standby_for is 0 or another
  existing peer id, never itself); internal/feed/queue.go ClaimAny (+ Queue interface);
  internal/feed/sender.go (downSince, standby claims primary rows when primary is down, finish
  on the owner id); /admin/peers form select "Standby for" (web_admin_peers.go,
  admin_peers.html). Tests in internal/feed (fakes exist: sender_fakes_test.go).
- slice `cluster`: migration 0044_main_peers_out_excludes.sql; models.Peer.OutExcludes;
  internal/database/peers.go columns; internal/feed/enqueue.go exclude check;
  config key CFG_KEY_PATHCLUSTER + settings page entry (web_admin_settings_unified.go);
  path helper in internal/common + the three call sites above; /admin/peers field.
  Tests: helper table test, enqueue exclude test, feedPath with cluster.
Shared files (models.go, peers.go, web_admin_peers.go, admin_peers.html): each slice adds only
its own column/field next to the existing ones; pugleaf-1 resolves merge conflicts.

## Outcome (2026-12-15, pugleaf-1)
- Merged into testing-001 (local, not pushed): fallback 9b2fcd7c (branch worktree-agent-adcc356f7a57af41e, 19fdd2ed + review fix 615be698), cluster b3a41fc1 (branch worktree-agent-a79d3956bd2d2c0b2, a9ebf5be + ad58d844); integration branch plan-peer-fallback-feed, worktree /claude/trees/go-pugleaf/plan-peer-fallback-feed.
- review fallback: r1 Sonnet 5.5 medium, 1 finding fixed (stuck down flag with max_conns>1) / notes; r2 0 findings. review cluster: r1 Sonnet 5.5 medium, 0 findings / 7 notes. Records and final gates: /claude/projects/go-pugleaf/reviews/{fallback,cluster}-2026-12-15/.
- Integration run on b3a41fc1 (jobq 6014, 10.10.11.102): gofmt, vet, build, race tests of common, feed, database, web, nntp, processor, cmd/nntp-server, cmd/mbox-importer all ok.
- Migrations 0043 (peers.standby_for), 0044 (peers.out_excludes); feed_queue.released via queue user_version 1.
- Notes left (no fix needed): standby ignores its own out_patterns; A<->B standby cycle allowed; settings cache can mix cluster/no-cluster for up to 5 min after a change; old rows keep their old Path; an exclude equal to our cluster skips our own articles (as INN).
- Not deployed.
