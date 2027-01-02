# 🐶 go-pugleaf

**A modern NNTP server and web gateway for Usenet/NetNews built in Go**

[![Go Version](https://img.shields.io/badge/Go-1.27.5+-blue.svg)](https://golang.org)
[![Development Status](https://img.shields.io/badge/Status-Testing-green.svg)](#development-status)
[![License](https://img.shields.io/badge/License-GPL%20v2-blue.svg)](LICENSE)


go-pugleaf provides a complete newsgroup platform with:
- NNTP server (RFC 3977 partial, see docs/audit)
- Modern web interface for browsing and posting
- Efficient article fetching and threading
- SQLite-based storage with per-group databases
- Spam flagging and moderation tools

## 🚀 Quick Start

Read [BUGS.md](BUGS.md) first!

### User-space installer for Linux

Run [setup.sh](setup.sh) from the repository with the Linux account that will own the instance.
It needs Python 3.10 or newer with `sqlite3`, `curl`, and `openssl`. It downloads and verifies
the latest stable GitHub release for Linux amd64 or arm64 using the published archive digest.

```bash
./setup.sh
./setup.sh --check                        # check for a published update
./setup.sh --status                       # installed version, listeners and log path
```

The installer uses one installation directory per account at `~/.local/share/go-pugleaf`.
The guided setup asks for a resolvable NNTP hostname and seeds the ISC catalog and descriptions.
It saves the deployment profile and shows it in `--status`. Installations created before the
profile choice use Reader. Upgrades preserve the selected profile.

**Reader** runs web and NNTP. Choose recent news from a Pugleaf node, older news from
BlueWorldHosting, or configure a provider or peers later in the web admin. For recent news,
setup suggests two starter groups and checks
the group selection before scheduling a fetch. Archive fetching starts paused unless you opt in.
For a single fetch or a historical backfill, see [Manual Fetching](#advanced-manual-fetching)
and pass the data directory shown by `--status`.
`usermgr` creates the first administrator with a hidden password prompt. Public registration closes
before either listener starts. Open the sign-in URL shown at the end to administer the instance.

**Transit** runs standalone NNTP for peer feeds with persistent Message-ID history and outbound
feeding enabled. Reader commands require NNTP authentication and stored articles skip web thread
building. To add peers, stop Transit and open its loopback-only peer console. The first console
session uses `usermgr` to create an administrator. Sign in, configure peers under **Admin → Peers**,
then close the console with Ctrl+C and start Transit. `--web-port` selects another console port.

```bash
~/.local/share/go-pugleaf/setup.sh --configure-peers
~/.local/share/go-pugleaf/setup.sh --start
```

For an ephemeral, peer-only relay, start the NNTP server with
[`-pure-transit`](docs/pure-transit.md). Both text and binary articles stay in RAM
during delivery. The flag is off by default. With a supporting release and
installer, select **3) Pure Transit** during setup to enable it.

New Transit installs set `PeerArticleMaxAgeHours` to 168. Intake measures age from a valid
`Injection-Date` and falls back to `Date`. Upgrades preserve the configured limit. The installer
offers hourly expiry only when the selected bundle advertises both `-peer-cutoff` and delayed
`-trim-history`. This uses the same age limit as intake and retains Message-ID history for at least
24 hours after article deletion. The v0.6.38 bundle supports this option. Expiry stays off unless
you opt in. With older tools such as v0.6.26, setup leaves expiry off because `-trim-history`
can remove entries immediately.

Check available disk space before opting in. On v0.6.38 the first expiry pass can create
a database for every active group, including empty groups. At 2.25 MiB per empty database,
the full ISC catalog of about 45,000 groups would need roughly 100 GiB before article storage.

**Pure Transit** is a peer-only NNTP relay. It is off by default. Choose **3** in the installer
to enable `-pure-transit` with a supporting release. Choose it only if you can lose accepted
articles on restart. Pending deliveries and recent Message-IDs live in RAM. The server keeps
configuration, peer statistics and logs on disk. It disables reading and POST. Setup starts
no web service, fetcher or expiry job. Use the same stopped-instance `--configure-peers`
command as Transit to configure incoming and outgoing peers. Without an interested outgoing
peer, the relay retains only the Message-ID.

Setup checks the selected NNTP binary for `-pure-transit` and its limit flags. The v0.6.38
release lacks these flags. Choose a supporting release with `--version` when available.
An incompatible upgrade stops before shutting down the running relay.

After confirming the risk, choose a duplicate window (default 2 minutes) and an optional
article size limit in MiB (0 keeps the server setting, peer-specific limits take precedence).
Defaults allow 4 million recent IDs and 40,000 queued articles or 256 MiB of payload, with
10,000 articles or 64 MiB per peer. Leave room in both payload limits for the largest article
you expect to forward, including its stored headers and body. If either limit is too small,
the relay can repeatedly defer an article even with empty queues. Setup warns when the
explicit incoming size exceeds either limit. Peer overrides and the in-memory size can differ.
Budget extra memory for IDs, connections and delivery metadata.

On shutdown the relay allows 30 seconds for queued deliveries. Choose custom limits
to change the drain time in whole seconds (0 skips the wait). Upgrades keep these settings.

**Optional rolling delivery.** Pure Transit uses batches by default. With a supporting
server such as v0.6.49, setup asks
whether to enable rolling delivery on primary MODE STREAM connections. Press Enter to
keep batches. Existing installs and upgrades keep their previous delivery mode.

To change it later, stop the relay and run these commands using the updated installer.
Answer **no** to rolling delivery and confirm to return to batches.

```bash
./setup.sh --configure-streaming
~/.local/share/go-pugleaf/setup.sh --start
```
While rolling delivery is enabled, install.json adds `+setup.rolling1` to the stored
version. This makes older installers reject the manifest before replacing the launcher.
Use the installed setup.sh or a newer streaming-capable copy. The release tag and
binary directory stay unchanged. Switching back to batches removes the suffix.


| Setting | Suggested after opting in | Meaning |
|---|---:|---|
| `-transit-takethis-window` | 500 | Outstanding article transfers per connection, 1–131072 |
| `-transit-check-window` | 500 | CHECK slots per connection, 1–131072 |
| `-transit-window-bytes` | 8388608 | Estimated bytes shared by both stages per connection (8 MiB) |
| `-transit-direct` | off | Skip CHECK on every primary rolling connection |

Use direct mode only when **all** primary streaming peers accept unsolicited TAKETHIS.
Even duplicate articles are transmitted in full. One article larger than the connection
budget can travel alone. The relay's global and per-peer queue limits still apply.
See [Pure Transit sizing and delivery](docs/pure-transit.md) for examples.

NNTP uses port 1119 and Reader web uses port 11980. Reader asks about public access separately for
each listener. The on-demand Transit peer console also uses port 11980 by default. A
loopback listener is the default for both. Setup searches next to the script and in `keys/`,
`../keys/`, `keys/<hostname>/`, and `../keys/<hostname>/` for `fullchain.pem` and `privkey.pem`,
or `combined.pem`. It also checks the working directory and accepts explicit paths. TLS gives
HTTPS and NNTP STARTTLS. Use `--nntps-port 1563` if you also need implicit NNTP TLS. Keep the
certificate paths available to the user and restart services after renewing the files.

A public HTTP listener requires explicit confirmation and the exact option value below.

```bash
./setup.sh --overwrite-public-webserver-listener-without-ssl accept
```

Use `--data-dir DIR` to place data on another disk on first install and `--no-start` to stage the
installation with services stopped. Choose an empty mount point or an empty directory on it
if the mount contains `lost+found`. Rerunning setup resumes a prepared first install after an
interruption. Setup uses `systemd --user` if a user manager is available.
Otherwise it runs the services in the foreground. `--start` uses the available service manager
and `--run` explicitly starts a foreground session. Both work without checking GitHub. Stop a
foreground session with Ctrl+C. Use `--status` to find the connection details and service log.
The systemd unit stays in its starting state until the listeners are ready. During a slow start,
the supervisor writes the reason for the wait to `service.log` every minute. A certificate
verification failure stops startup. Check the hostname and certificate, then restart the service.
If user lingering is off, the unit starts at login and stops after the last logout.
Use `loginctl enable-linger` for
the installation account if you want it to run after logout and start at boot.

```bash
~/.local/share/go-pugleaf/setup.sh --start
~/.local/share/go-pugleaf/setup.sh --status
systemctl --user restart go-pugleaf.service
```

Run `./setup.sh` again to check for an upgrade and refresh the installed launcher. Stop foreground
services and separately launched imports or maintenance writers before upgrading. Keep those
writers stopped until setup finishes. The installer does best-effort checks for known tools
running as your user, including `recover-db -db`. Writers under other accounts and tools outside
the list can escape detection.

Setup verifies the new release before stopping managed services, copies the previous data and
manifest into `~/.local/share/go-pugleaf/backups`, and checks for writers again before migration.
You can symlink `backups` to a directory outside the data tree. Allow room for a full copy
there and another on the data filesystem for rollback. If the upgrade is interrupted before
migration, setup requests the previous managed service again. Ctrl+C during migration lets
the database step finish safely.

If migration fails, `--status` reports the backup and startup stays blocked until recovery. With
writers stopped, run `--rollback` and confirm restoration. It copies the saved database to the
data filesystem before switching files and keeps the failed data in a `.pugleaf-rollback-*`
directory there for diagnosis. Rerun `--rollback` if restoration is interrupted. Use `--start`
after a successful rollback. The original backup and the preserved failed data can be archived
or removed after verifying recovery.

```bash
~/.local/share/go-pugleaf/setup.sh --rollback
```

### Prerequisites
- Go 1.27.5+ (for building from source; `go.mod` requires go 1.27.5, downloaded automatically with GOTOOLCHAIN=auto)
- A C compiler (gcc): the SQLite driver uses cgo
- Linux/Unix system (Windows support not tested)
- At least 1-256GB RAM, 1-10000GB+ disk space

### Installation & Setup

**Step 1: Get the binaries**

Choose one option:
- **Download release**: Get pre-built binaries from [releases page](https://github.com/go-while/go-pugleaf/releases)
  (the archive holds `build/`, `README.md` and `LICENSE`)
- **Build from source**:
```bash
git clone https://github.com/go-while/go-pugleaf.git
cd go-pugleaf
./build_ALL.sh && cp build/* .
```

The webserver embeds its page templates, static files and favicon, so a binary renders the
templates it was built with from any working directory. The default cron jobs start
`./pugleaf-fetcher` and `./post-queue` from the working directory, and an optional
`./web/robots.txt` is read from there. `PUGLEAF_DEV_TEMPLATES=1` re-parses `web/templates/`
from disk on every request while editing templates.

**Step 2: Initial configuration**

```bash
# First run - store the hostname in the database (only needed once)
./webserver -nntphostname my.host.name
```
The data directory (`-data`, default `./data`) is created on the first run. Later runs reuse the
stored hostname, so `./webserver` is enough. All tools share the same `-data` directory.

#### `webserver` (cmd/web)
**Main web interface**
```bash
./webserver -nntphostname your.domain.com
# Flags (run ./webserver -h for the full list)
-nntphostname string - your hostname; required on the first run, later runs reuse the stored value
-data string - path to the database and config directory (default: ./data)
-webport int - web server port, 1024-65535 (default: 11980, also with -webssl)
-webhost string - bind address (default: every interface; behind a reverse proxy use -webhost 127.0.0.1)

# SSL/TLS Configuration
-webssl - enable SSL for the web interface
-websslcert string - SSL certificate file (/path/to/fullchain.pem)
-websslkey string - SSL key file (/path/to/privkey.pem)

# One-shot maintenance (runs, then exits): -import-active, -write-active-file, -compare-active,
# -disable-active, -repair-watermarks, -find-orphan-dbs, -update-newsgroups-expiry-from-file, ...
# Cron jobs: -no-cronjobs disables them; -edit-cronjobs temporarily allows editing them in the admin UI.
```
The webserver has no embedded NNTP server: its `-nntptcpport`, `-nntptlsport`, `-nntpcertfile` and
`-nntpkeyfile` flags are accepted but ignored. Run `pugleaf-nntp-server` instead (see below).

**Step 3: Create admin account**

- Create the admin with `usermgr -create -username <name> -email <mail> -admin` (see below);
  a registered user is never admin by itself (user ID 1 has no special rights)
- Open browser: http://localhost:11980
- Log in → account menu → Admin → Settings → User Registration → disable (secure your instance)

### Command Line Tool (usermgr)
The `usermgr` tool manages web users from the command line. It is not part of `build_ALL.sh`:
build it with `./build_usermgr.sh` (output: `build/usermgr`). It uses the same `-data` directory
as the webserver (default: `./data`). Passwords are asked for on the terminal (12-72 characters).

```bash
# List all users (shows admin status)
usermgr -list

# Delete a user
usermgr -delete -username john

# Update a user's password
usermgr -update -username john

# Create a new user
usermgr -create -username john -email john@example.com -display "John Doe"

# Create a new admin user
usermgr -create -username admin -email admin@example.com -display "Administrator" -admin
```

NNTP users (for `pugleaf-nntp-server`) are managed with `pugleaf-nntpmgr` (`./build_nntpmgr.sh`):
`-create`, `-list`, `-update`, `-delete`, `-activate`, `-deactivate`, `-setpassword`, with
`-username`, `-password`, `-maxconns` and `-posting`; see `pugleaf-nntpmgr -h`.

**Step 4: Add newsgroups**

Choose one method:
- **Web interface**: Admin → Newsgroups → Add Newsgroup
- **Command line**: import an active file or a descriptions file; sample files are in
  `preload/` and `active_files/`. They may contain a large number of binary groups; modify as needed.
- **From a provider**: `./pugleaf-fetcher -fetch-newsgroups-from-remote 'comp.*' -fetch-newsgroups-force`
  (see Manual Fetching below; needs an enabled provider, Step 5)
```bash
# one-shot: imports the groups and exits
./webserver -import-active preload/active.2025-06
# imports the descriptions and then keeps running as the webserver
./webserver -update-newsgroups-descriptions-file preload/newsgroups.descriptions \
 -update-overwrite-newsgroups-descriptions=false \
 -update-newsgroups-descriptions-import-create-newsgroups=false

# import rocksolid light backups (-etc is required, -spool is optional)
./rslight-importer -data data/ -etc etc/ -spool spool/

# import Usenet mbox archives (archive.org collections), see cmd/mbox-importer/README.md
./build_mbox-importer.sh
./build/mbox-importer -dry-run de.comm.internet.commerce.mbox.gz    # counts only, opens no database
./build/mbox-importer -data data/ -nntphostname news.example.org de.comm.internet.commerce.mbox.gz
./build/mbox-importer -data data/ -tmpdir /var/tmp pl.rec.gory.usenet.xz    # a UAT archive, after the mbox collections
```

**Optional: Import RockSolid Light backups**
- See `etc/menu.conf` for section configuration
- Create sections (folders) in `etc/`
- Add a `groups.txt` per folder in `etc/$section/` (e.g., `etc/rocksolid/groups.txt`)
- Spool folder can be empty if you don't want to import db backups

**Step 5: Configure a provider and start fetching**

- Admin → Providers: the default providers are created disabled. Enable one (or add your own)
  and set its credentials. Keep the connection limits your provider allows.
- The cron jobs run inside the webserver (`-no-cronjobs` turns them off). All default jobs are
  disabled; enabling one is refused unless the webserver was started with `-edit-cronjobs`:
```bash
./webserver -edit-cronjobs      # temporarily; restart without the flag afterwards
```
- Admin → Cron jobs → click the play button next to `pugleaf-fetcher` (runs every 5 minutes:
  `./pugleaf-fetcher -group "" -max-batch 1000 ...`). Enable `post-queue` too if users may post.
- News should arrive within 5 minutes

### Advanced: Manual Fetching

For backfilling disable the cron job first and run `pugleaf-fetcher` directly. Each run fetches at
most `-max-batch` articles (10-10000, default 1000) per group and then exits, so repeat it until
the backfill is done, or give `-fetch-articles-per-group N`: a run then covers at most N article
numbers of each group (numbers without an article count too) in ranges of `-max-batch` (each range
committed with its progress before the next; a download worker stays on its group until the budget
is used up, the group is caught up, a range fails or stores nothing, or the fetcher stops, and only
then takes the next group; `-download-max-par` groups are fetched at the same time), `0` until
every group is caught up; an N below `-max-batch` caps the one range. Unset it is `-max-batch` (one
range; a range cut short by an XHDR continuation limit gets a second, short one). With `0` one run,
and the cron lock around it, can stay busy for a long time, and groups checked later wait until a
download worker is free: with a provider that expires articles quickly, give a finite N or a higher
`-download-max-par` so no group waits behind a few big ones for longer than the retention.
A range the provider lists completely without an article (an empty XHDR reply or a 423 for every
request, within the group's last article number from GROUP, no malformed or out-of-range line)
is passed: numbering gaps, expired and cancelled ranges no longer hold a group's progress. Each
run logs how many numbers it passed without a listed article, and each provider pass the total.
A provider whose GROUP reply names another group than the one asked for (an alias, a renamed or
canonical name; a difference only in upper/lower case is accepted) fails the listing of that
group with `ErrWrongGroup` on every run: the group is not fetched from that provider until the
name matches (fix the group name or the routing).
Like the webserver it needs `-nntphostname` on its first run and reads the
databases below `-data` (default `./data`). `./pugleaf-fetcher -help` prints usage examples.
The fetch progress lives in `<data>/progress.db/progress.db` in SQLite WAL mode (kept in the
file, next to its `-wal` and `-shm` files). Back it up consistently: with SQLite's backup
(`sqlite3 progress.db ".backup /path/to/copy.db"`) or with the fetchers stopped, never by
copying the files while a fetcher runs. Every process that opens it (fetcher, webserver) needs
write access to that directory. A fetch pass and `-reset-progress` hold a lock per provider there
(`fetch-provider-*.lock`, flock; there is no such lock on platforms without flock, e.g. Windows):
a second fetcher of the same provider skips that provider's pass (a `[FETCHER-ROUTE]` line names
it, the run still exits 0), and `-reset-progress` exits with code 1 while a run of that provider
holds it. Any new code that writes a provider's progress must take that lock too (`lockProvider`
in `cmd/nntp-fetcher`): a fetch pass serves the progress from memory while it holds it.
The fetched articles of a group are written to its database in one batch when the group's run
ends, when it has `-max-batch` articles, or when its oldest article has waited `-batch-wait`
(default 2 minutes), never because of the total over all groups (articles left over after a
full batch start a new wait, so they can wait up to about twice `-batch-wait`). With a
`-batch-wait` above 3 seconds the fetcher raises `-max-queue` to at least 1.25 × N ×
`-max-batch` (N = `-download-max-par`, at most 100000), so the queue brake does not hold the
downloads; it logs the raised value.

```bash
# Initial backfill from specific date
./pugleaf-fetcher -group "news.*" -download-start-date 1980-01-01   # there is no end-date flag; use -max-batch to pace

# Catch up a big backlog in one run: up to 1M articles per group, in ranges of -max-batch;
# 4 groups at a time (each worker stays on its group, the other groups wait for a free worker)
./pugleaf-fetcher -group "news.*" -fetch-articles-per-group 1000000 -download-max-par 4

# Continuous fetching (run after initial fetch)
./pugleaf-fetcher -group "news.*"

# All active groups (same as -group '$all'); -fetch-active-only=false fetches ONLY the inactive groups
./pugleaf-fetcher

# Add groups from the provider's list (dry run without -fetch-newsgroups-force; new groups are inactive)
./pugleaf-fetcher -fetch-newsgroups-from-remote 'comp.*' -exclude-prefix 'alt.binaries.*' -fetch-newsgroups-force

# Also fetch articles whose Message-ID has no '@' (old mailing-list gateways, e.g. news.php.net)
./pugleaf-fetcher -group "php.*" -laxmid
```

By default message-ids must be RFC 5536 msg-ids (`<left@right>`); an article whose id has no `@`
(e.g. `<12799969_70875456>`) is skipped with an `invalid command argument` error. `-laxmid` (default
off, like INN's `laxmid`) accepts any RFC 3977 message-id instead: `<`, 1 to 248 visible US-ASCII
octets (no space, no control) other than `>`, then `>`. It applies to the whole process (client
commands, intake and the outgoing feed); POST and the ids this server generates stay RFC 5536.
- Run both `pugleaf-fetcher` and `pugleaf-nntp-server` with `-laxmid`: the server accepts and
  feeds these articles only with it.
- Do not drop `-laxmid` from the server while such articles are in its feed queue: without it they
  are kept in the queue (one log line per batch) until `-laxmid` is back or the queue gives up on
  them by age.
- Peers without laxmid (INN's default) refuse these ids (a 501 counts as a refusal of that article).
- `nntp-transfer` and `mbox-importer` have no `-laxmid`: they stay strict and skip these ids.

⚠️ **Important**: Stop the fetcher before adding new groups, or it will download all from scratch.

### Web interface

The webserver shows Usenet like a desktop news reader, with three panes:

- **Sidebar**: your favorite groups, the current group with its hierarchy, a newsgroup tree and the
  sections. Browse all groups, hierarchies and sections from the header; the search finds newsgroups
  by name.
- **Message list**: a group's threads as a tree with Subject, From, Date, Lines and Replies columns,
  sorted by latest activity or replies, or a flat list by date (the default for groups imported
  without a thread index). Threads expand in place.
- **Article**: headers, the body with quote levels, and buttons for the previous, next and parent
  article of the thread, older and newer articles of the group, and "Read whole thread".

Every pane state has its own URL, so links and the back button work, and everything works without
JavaScript. With JavaScript, articles and list pages load without a page reload, and the keyboard
moves through the list (arrow keys, Enter, `n`/`p`; `/` jumps to the search). On small screens the
panes stack and the sidebar slides in. The theme follows the system or is set to light or dark with
the header button.

- **Favorites**: the star next to a group's name. Guests keep favorites in their browser, logged-in
  users on the server, and after logging in the browser's favorites can be imported; `/favorites`
  sorts and removes them.
- **Logged-in users** start threads and reply (the posts go out through the `post-queue` job, see
  Step 5), flag spam, edit their profile and, when AI models are set up, use the AI chat.
- **Admins** see hidden articles, hide and unhide articles and lower spam counters, and manage the
  instance under Admin (account menu): Settings, Providers, Newsgroups, Sections, Site news, Users,
  Spam, API tokens, NNTP users, Peers, Peer stats, AI models, Statistics, Cron jobs and Post queue.

Links of the previous web interface (thread list, tree view, section group pages) redirect to the
new URLs. Notes for operators (reverse proxy, caching, robots, the favorites migration) are in
[docs/web-deployment.md](docs/web-deployment.md).

### NNTP server (`pugleaf-nntp-server`, cmd/nntp-server)

```bash
./pugleaf-nntp-server -nntphostname your.domain.com -nntptcpport 1119 \
    -nntptlsport 1563 -nntpcertfile /path/to/fullchain.pem -nntpkeyfile /path/to/privkey.pem
# -data string          database directory (default: ./data)
# -nntpbind string      IP address to bind the listeners to (default: all interfaces)
# -nntptcpport int      NNTP TCP port (0 = no plain listener; at least one of the two ports is required)
# -nntptlsport int      NNTP TLS port (0 = no TLS listener); the cert/key also serve STARTTLS on the TCP port
# -maxconnections int   maximum concurrent client connections (default: 500)
# -readauth             require AUTHINFO before reader commands
# -plaintextauth string AUTHINFO without TLS: accept (default), advertise or refuse
# -maxartsize int       maximum article size in bytes (0 = the admin setting Article Size Limit, 32768 on a new install)
# -xref string          Xref: header: off, partial (default) or full
# -post-commit-wait d   wait for the commit of a POSTed article before 240 (default 5s, 0 = no wait)
# -laxmid               accept and feed RFC 3977 message-ids without '@' (IHAVE/CHECK/TAKETHIS; POST stays strict; default: off)
# -disable-webserver-post-threads   standalone server: build no threads (only the web view uses them;
#                       recover-db -rebuild-threads builds them later, reply counts included)
# -idletimeout, -articledelay, -groupdelay, -errordelay, -local430ttl: see -h
```

`-xref` sets the local `Xref:` header in HEAD/ARTICLE, OVER/XOVER (9th field) and HDR/XHDR:
`off` sends none (and LIST OVERVIEW.FMT has no `Xref:full`); `partial` (default) lists only the
group the article is read from, without lookups (none when it is read by message-id with no
group selected); `full` adds the other groups and numbers from the history index: one history
lookup per served article, or with `-xref-batched-lookup` (default true) one batched lookup per
chunk of up to 1000 lines of an OVER/XOVER or HDR/XHDR range (one statement per history shard
database); `=false` restores the per-line lookup for comparison. The numbers come from the history
index: existing data shows them in `full` only after a full `history-rebuild` run (see
cmd/history-rebuild/README.md); new articles get them on arrival.

`-inn-log FILE` writes the peer statistics as innd/innfeed notices for INN's innreport.
`-inn-artlog FILE` writes one line per rejected incoming feed article (437/439, duplicates
included) in the format of innd's `news` log, e.g.
`Nov 20 15:17:19.123 - <peer> <message-id> 439 Rejected (control messages not accepted)`, so the
reason of a reject can be looked up by message-id. Both files are appended to and reopened after
logrotate moves them; they must be two different files. The logging is best effort: a failed write
(missing directory, full disk) drops that batch of lines and logs a `[PEERSTATS]` error.

`-inpaths` (nntp-server and nntp-fetcher, default off; or the admin setting "Record inpaths", read at start) counts the Path of the articles the process
stores, like INN's ninpaths, and writes daily dumps to `<data>/logs/path`; `sendinpaths -n`
previews the top1000 report from them. See [docs/inpaths.md](docs/inpaths.md).

### Available Tools

The following binaries are built by `build_ALL.sh` (names as in `build/`):

- **rslight-importer** - Import from legacy RockSolid Light
- **nntp-analyze** - Analyze newsgroup content and storage requirements
- **expire-news** - Article expiration and cleanup
- **pugleaf-fetcher** - Article fetcher from NNTP providers
- **webserver** - Web interface (no embedded NNTP server)
- **pugleaf-nntp-server** - Standalone NNTP server (RFC 3977 partial, see docs/audit)
- **nntp-transfer** - Transfer newsgroups via NNTP CHECK/TAKETHIS
- **post-queue** - Process outgoing article post queue
- **tcp2tor** - TCP to Tor proxy

Built with their own `build_<tool>.sh` script only:

- **usermgr** - Web user management
- **mbox-importer** - Import Usenet mbox archives (archive.org collections) and Usenet Archive Toolkit (UAT) archives directly into the databases, bulk mode (UAT archives need the zstd program; see cmd/mbox-importer/README.md)
- **pugleaf-nntpmgr** - NNTP user management
- **history-rebuild** - Rebuild the message-id history index from the group databases
- **recover-db**, **fix-references**, **fix-thread-activity**, **merge-active**, **merge-descriptions**,
  **audit-web-posts**, **import-flat-files** - repair, merge and import tools (see `cmd/<tool>`)

📖 **For command-line options, run any binary with the `-h` flag to see available arguments and usage examples.**

### Building and Release

**Build all binaries:**
```bash
# Build all binaries (automatically generates checksums)
./build_ALL.sh
```

**Verify checksums:**
```bash
# Verify all executable checksums (from repository root)
sha256sum -c checksums.sha256
```

## 🤝 Contributing

- This project is in active development.
- We welcome contributions!

### Areas of focus:
- RFC compliance improvements
- Web UI enhancements
- Performance optimization
- Documentation
- Testing

## 📄 License

GPL v2 - see [LICENSE](LICENSE), with an exception for combining it with go-cleanfeed-ng - see [LICENSE-EXCEPTION](LICENSE-EXCEPTION)

## 🙏 Acknowledgements

This project is inspired by the work of Thomas "Retro Guy" Miller and the original RockSolid Light project.

-- the pugleaf.net development team --


### Numbered history index (v4)

Stop all users of the index and back up the history directory before running
`history-rebuild -data DATA -v4-build` on a v3 index. Run it again to grow
a full v4 index. The default 16 KiB buckets target less than 65% occupancy.
Format 2 stores a 32-bit article number per location (zero means unknown)
and supports group IDs through 4194303. A format 1 prototype requires a
fresh build from v3. Check `-validate-only` for missing or incorrect numbers,
then run the default rebuild to fill them in. Inspect stale entries with
`-validate-only` before removing them.

### Network history (v5)

One history server exclusively owns one installation's numbered v4 directory.
Group IDs belong to the client's main database. Keep the index on a local
filesystem on the server. With an empty HistoryServer setting the programs
continue to use their local history.

1. Back up the data and work on a consistent, offline copy. For a v2 source,
   [migrate to v3](cmd/history-rebuild/README.md) first. On the history host,
   put VERSION and all 16 closed v3 files in DATA/history. Run
   `history-rebuild -data DATA -v4-build`, then
   `history-rebuild -data DATA -analyze-only`. Check the result before continuing.
2. Build with `./build_history-server.sh`. Give the service user write access to
   DATA/history. Put a long, unique, single-line password in a private file it
   can read. The [example service](configs/history-server.service) listens on
   loopback. A remote deployment can use the following command.

   ```sh
   history-server -data /var/lib/pugleaf -listen 10.1.2.3:49119 \
     -password-file /etc/pugleaf/history.password \
     -tls-cert /etc/pugleaf/server.crt -tls-key /etc/pugleaf/server.key
   ```

3. Restrict access to the clients. Use an HTTPS URL matching the certificate.
   Without TLS, both endpoints check the connected peer for loopback, RFC 1918,
   IPv6 unique local or 100.64.0.0/10 space. Use plaintext only on a trusted
   network. Protect the main database and its backups as they contain the shared
   password. The info response contains the index salt and should stay private.
4. Stop intake, expiry, maintenance and import jobs. In Admin → Settings set
   **History server** to the full URL and enter the password. Restart all programs
   together. These settings and reject retention are read at startup. The status
   shows the web process's last contact. Changing the index requires restarting
   the clients. An unavailable server never selects a local index.
5. Run `history-rebuild -data CLIENT -restart` to catch up, then
   `history-rebuild -data CLIENT -validate-only -tmp SCRATCH`. Check missing,
   stale and wrong-number counts. The scratch directory must be outside the
   client data tree. Validation streams 24 bytes per entry. A failed stream
   aborts the scan before any removals. For `-trim`, stop all other clients
   and leave the server running. Stop the server for local builds or checks.

Web and NNTP lookups fail promptly during an outage. Other clients retry
transport failures. One writer batch per process waits for a durable reply.
Once the queue fills, producers wait. During shutdown each successful request
renews the one-minute retry window. After a minute without progress, each
new batch or lookup gets one attempt. A healthy server can keep accepting
work until the queue drains. Inspect reported losses and run top-up after reconnecting. Top-up
recovers stored locations only. A lost rejection can be learned again on the
next offer. Expiry keeps failed removals pending for the next run.

For rollback stop clients and server, copy the **current** complete v4
directory back to the client (including VERSION and the journal), clear the
address, then restart all clients. Verify again. The old v2 or v3 copy has
missed intervening writes and removals.
