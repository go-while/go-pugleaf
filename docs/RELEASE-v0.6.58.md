# go-pugleaf v0.6.58

New since v0.6.49: a built-in article filter (Cleanfeed, off by default), a fetcher that no longer skips articles
when a connection breaks, a From search over a whole archive, new history index formats, Path statistics, a fourth
web theme, mbox-importer for Windows, and many fixes. One new database migration (0045, main database).

## Upgrading

1. **Stop the services, install the new binaries, start again.** Migration 0045 runs at start: a provider size
   limit (`max_art_size`) of exactly 32768 becomes 0 (no limit). That value was an old preset, and the fetcher
   skipped every larger article for good. If you chose 32768 yourself, set it again on the providers page.
   **Look at your providers:** v0.6.49 preset 262144 (256 KiB), and the migration keeps that value. Set it to 0 on the
   providers page if you want larger articles, too.
2. **SOCKS4 is gone:** `nntp-transfer` no longer has the flag `-socks4`, and a provider with a SOCKS4 proxy is
   refused with a clear error. It never worked as SOCKS4. Use SOCKS5.
3. **Your history index stays as it is.** An existing index keeps its format (v2). Only a new installation gets the
   new v3 format.
4. **An empty history directory stops the services** when group databases with articles exist: usually the history
   disk is not mounted. `-history-init` allows a new, empty index when you pass it for one start; remove it afterwards.
5. **Article size on the NNTP server:** without `-maxartsize`, `nntp-server` now accepts at least 256 KiB, also when
   the admin setting "Article Size Limit" is lower. To allow less, use `-maxartsize` or the peer's own limit.
6. `nntp-transfer` now ends with exit code 1 when a group failed or the run was stopped. `recover-db`,
   `merge-active`, `nntp-analyze` and `fix-thread-activity` end with an error code in more cases where part of the
   work failed. So do the maintenance modes of `webserver` (`-update-newsgroups-...`), and `recover-db` refuses two modes
   in one call (exit code 2). Check scripts that use them.
7. The licence has an added exception: go-pugleaf (GPL v2) may be combined with the article filter go-cleanfeed-ng
   (Artistic License 1.0), see [LICENSE-EXCEPTION](https://github.com/go-while/go-pugleaf/blob/v0.6.58/LICENSE-EXCEPTION).

## Changes since v0.6.49

### Article filter (new, off by default)

- Articles can be checked by the filter package [go-cleanfeed-ng](https://github.com/go-while/go-cleanfeed-ng) before
  they are stored. Each intake has its own switch: the NNTP server, web posts, mbox-importer and the fetcher.
- Rules, limits and lists are edited in the admin tab "Cleanfeed". Running programs take a change over within about
  15 seconds. A server in pure transit mode relays articles unfiltered.

### Fetcher

- **No article is skipped because of a lost connection.** The fetcher waits for the provider, connects again and asks
  for the same article. If the provider stays away, it leaves the group and goes on at the same article in the next run.
  An article during which the connection breaks three times goes on the retry list for a later run.
- Articles the server lists but does not find by Message-ID are asked for by number.
- Articles are kept when the Message-ID line holds more than the id, and when a server lists an article under an id
  of its own.
- The start by date (`-download-start-date`) also works in groups whose articles are not in date order.
- A very first run that was stopped starts again at article 1 instead of losing the older articles.
- New providers have no size limit unless you set one.
- `-accept-control` stores control messages as ordinary articles, for an archive. They are never carried out.
- A server that answers very slowly can no longer hold a connection without end.

### Web

- **From search** (`/search?from=<address>`) lists an author's articles over all groups, newest first (at most 100
  groups and 1,000 articles per search), for logged-in users or for everyone. It needs one offline pass with
  `author-convert`, see [its README](https://github.com/go-while/go-pugleaf/blob/v0.6.58/cmd/author-convert/README.md).
- New theme "386" next to auto, light and dark.
- The newsgroup search keeps recent results in memory (admin settings).
- Article size limit for web posts: 32 KiB on a new installation, up to 1 MiB in the admin settings, up to 16 MiB with
  the new webserver flag `-webpostmaxsize`. Existing installations keep their value.
- A web post is read only after the login check, follows the group rules of the NNTP server (status and size limit),
  and a double click sends it once.
- Deleting a group also removes its database files.
- `ReverseProxyAddr` can be `off`: no forwarded header is trusted. This is for a server without a proxy in front.
- Admin forms: a new password and display name of a user are stored, the expiry date of an API token works, and an old
  page no longer undoes a change made meanwhile.
- Providers take only an IP address or a host name as host.

### NNTP server and peering

- A change to a peer or a user also counts on connections that are already open.
- GROUP is fast in groups with millions of articles.
- Lazy threading (admin setting, off by default): articles are stored first and put into threads later in larger steps.
- **Path statistics:** `-inpaths` or the admin setting "Record inpaths" counts the Path of stored articles like INN's
  ninpaths, see [docs/inpaths.md](https://github.com/go-while/go-pugleaf/blob/v0.6.58/docs/inpaths.md).
- `setup.sh` can switch the rolling delivery of a Transit install on and off.
- Pure transit, experimental: on Linux, large articles can go from socket to socket through a pipe. A short measurement
  over a real network showed no saving in CPU time.

### History index

- **v3** is the format of a new index, and `history-rebuild -v3-migrate` converts an existing one. All programs must be
  stopped for it.
- **v4** is an own, smaller file format, only used after `history-rebuild -v4-build`. Not on Windows or on network
  filesystems.
- **Network history:** one `history-server` can hold the index for programs on other machines. Off unless you set its
  address.
- v4 and the network history are new and have not run in production yet. Make a backup first. See
  [the README](https://github.com/go-while/go-pugleaf/blob/v0.6.58/README.md#numbered-history-index-v4) and
  [cmd/history-rebuild/README.md](https://github.com/go-while/go-pugleaf/blob/v0.6.58/cmd/history-rebuild/README.md).

### Importers, dates and threads

- mbox-importer runs on Windows, too, and is in the Windows archive.
- Articles of a group are numbered in the order they come in, also with several workers.
- Date headers: zones such as `BST-1` are read as INN does, a one-digit year such as `1` is 2001, and a spelled-out zone
  behind raw 8-bit characters no longer crashes the program.
- expire-news keeps replies in their thread when the first article expires.
- `recover-db -thread-pending` builds the missing threads after a fetch or import with `-no-threading`.
- mbox-importer `-pprof` listens on loopback addresses only.

### nntp-transfer

- A lost connection no longer crashes the run or leaves articles unsent without an error.
- `-date-end` without a time covers the whole day.
- Stored control messages are never sent.

The new tools `author-convert`, `history-server` and `sendinpaths` are not in the archives (see "NOT included" below).
