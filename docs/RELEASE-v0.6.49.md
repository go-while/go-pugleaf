# go-pugleaf v0.6.49

New since v0.6.38: a standby peer that takes over a down peer's outgoing queue, INN-style PathCluster and per-peer
Path excludes, a RAM-only relay mode for transit servers (`-pure-transit`, off by default), a copy/xref mode for
exporting an old spool into an INN with `xrefslave`, a guided Linux installer (`setup.sh`), and the fixes listed
below. Two database migrations (0043, 0044, main database).

## Upgrading

1. **Stop the services, install the new binaries, start again.** Migrations 0043 and 0044 run at start and add two
   columns to the peers table: `standby_for` (default 0, no standby) and `out_excludes` (default empty). Nothing
   changes for existing peers until you set them.
2. No command-line flag was removed. The new `-pure-transit` and `-transit-*` flags of nntp-server are off or
   unused unless you set `-pure-transit`.

## Changes since v0.6.38

### Peering

- **Standby peer:** a peer can be set as standby for another peer on the admin peers page. While the primary is
  down, the standby also sends the primary's queued articles; when the primary is back, it gets its queue again.
- **PathCluster and Path excludes:** the admin setting PathCluster works like INN's `pathcluster`, and each peer has
  "out excludes" Path entries: articles whose Path holds one of them are not sent to that peer.
- **Queue kept when a peer is switched on:** a peer list reload that happened while you enabled outgoing delivery
  for a peer could delete articles just queued for it. The queue is now checked against the current peer settings
  before it is deleted.
- **Feed counters:** the last counter write of a stopping feed now includes the deliveries that finished during the
  stop.
- **Connection setup:** an outgoing feed connection is bounded through MODE STREAM by the connect timeout, and a stop
  or reload cancels a setup that is still running.
- **Path check:** an incoming peer article with an empty or blank Path is refused like one without Path, instead of
  being relayed with our Path element added.

### Pure transit (new, off by default)

- `nntp-server -pure-transit` relays peer articles in RAM only: no reader access, no POST, no disk history and no
  disk queue. Message-IDs are remembered for `-transit-id-minutes`; `-transit-max-*` and `-transit-peer-*` limit the
  RAM queue. See [docs/pure-transit.md](pure-transit.md).
- Rolling delivery (`-transit-takethis-window`, 0 = off) keeps many CHECK/TAKETHIS requests open per connection,
  matches replies by Message-ID, and retries a request whose reply does not come within the read timeout (60 s).
  `-transit-direct` skips CHECK.
- `setup.sh` offers a Transit profile next to the Reader install.

### Copy/xref mode (new)

- For exporting an old spool into a fresh INN with `xrefslave: true`: switched on once on the admin settings page,
  only while no newsgroup holds articles, and it cannot be switched off. The fetcher and mbox-importer then keep each
  article's original Xref, and nntp-transfer sends it unchanged and skips hidden articles (also crossposts hidden in
  any of their groups). See [docs/copy-xref-mode.md](copy-xref-mode.md).

### Fetcher and importers

- The fetcher skips articles larger than the provider's `max_art_size` before ARTICLE, using the sizes of one XOVER
  per range.
- No 998-octet line limit on the fetch and import path: old archives with long lines are stored. POST and peer
  intake keep the limit, and articles with such lines are not fed to peers.
- mbox-importer: goes on after an overlong line, recognizes dotted spool directories, and classifies A-news articles
  with the parser's Message-ID rules.
- Spool articles with CRLF line ends over `-max-article-size` count as too big.
- A GROUP answer for another group is refused before XOVER (fetcher and analyze).

### Other fixes

- Overview line counts are kept when an article's body is missing.
- A body of one blank line is sent as one blank line.
- expire-news skips groups that have no database file.
- post-queue parks old missing articles after the existing retry limit.
- backup-importer keeps failed backup reads retryable and counts only inserted rows.
- fix-references handles NULL references and opens only existing group files.
- recover-db refuses a case merge while history trims are pending and skips the date reorder for groups with spam
  flags.
- Web: future-post cleanup compares with a UTC cutoff; a profile save with only one new-password field is refused;
  the single-group form takes the bulk group limits.
- Active file aliases (`=group`) are kept through import, export and merge.
- nntpmgr refuses blanks that AUTHINFO cannot carry; tcp2tor `-add` compares parsed mappings.
