# Plan: history index v5 (the index on another machine, over the network)

Status: design, 2026-12-30, reviewed once (section "Review"). Queued; waits for the user (section "Questions"). Needs v4 with article
numbers merged first (branch history-v4, test variant on branch history-v4-numbers).

## Goal
The history of an installation can sit on another machine. One small program, the history server, owns the index files there; all
go-pugleaf programs of the installation (nntp-server, web, fetcher, importers, expire-news, history-rebuild) ask it over the network.
One setting switches it on. Without the setting nothing changes: the index stays in data/history.

    arc1-ca                                            history server (another machine)
    nntp-server, web, fetcher,     HTTP                one program, one index (v4 files, 26 GB)
    importers, expire-news,     ---------------------> lookups: up to 10,000 articles per request
    history-rebuild                                    entries: a batch is confirmed when it is on disk

## Why (measured 29 and 30 December 2026)
- arc1-ca: 1.82 billion entries, 60 GB (v2), hard disks, 31 GB of memory that the group databases need, too. One lookup takes 50 ms
  (middle value of 85 articles picked at random, average 58 ms): about two disk reads.
- v4 on arc1-ca: 26 GB with article numbers, 17 GB without. It is fast only with that much memory for it.
- Round trips from arc1-ca: 28 ms to feed-us-oh (Ohio), 0.3 ms to news-can (same data centre), 31 ms to web-mo1. Ohio has 212 GB of
  free memory and SSDs.

| from arc1-ca | v2 today | v4 on its own disks | v5, server in Ohio | v5, server next door |
|---|---|---|---|---|
| 1 lookup | 50 ms (measured) | 0 to 17 ms, by free memory | 28 ms | under 1 ms |
| 1,000 lookups | about 55 s | 0 to 17 s | under 0.1 s, one request | about 0.01 s |
| needed on arc1-ca | 60 GB of disk | 17 to 26 GB of disk and memory | nothing | nothing |

Only the first column and the round trips are measured, the rest is calculated from them (v4: 0 to 0.69 disk reads per lookup of 25 ms;
server: 200,000 lookups per second). What makes the network fast is asking for many articles at once. A program that asks one by one
gets one answer per round trip.

web-mo1 does not need it: its history has 0.2 GB and fits into memory.

## Design
1. **No new file format.** The history server opens a v4 index the way the programs do today. v5 is the way to it, not the files.
   Only v4: v2 has no keys, and v3 would double the work for nothing.
2. **One more kind of index inside `History`** (internal/history), beside v2, v3 and v4. Lookups become a request; `flushBatch` sends
   the batch instead of writing it. The queue, the batches (10,000 entries or one second), the counters and nearly all callers stay.
3. **Protocol: HTTP** with the Go standard library on both sides: many requests at a time, kept connections, time limits, TLS, and
   curl for a look. The user's nntp-history had its own line protocol with one ADD per round trip; its default port 49119 is kept.
   Fixed records, little-endian:

   | Request | Body | Reply |
   |---|---|---|
   | GET /v5/info | - | JSON: id of the index, salt, entries, how full, program version |
   | POST /v5/ID/lookup | per article: key (8 bytes) | per article: number of groups (2 bytes; 65535 = not known, 0 = remembered reject), then per group: group id (4), article number (8) |
   | POST /v5/ID/write | per entry: kind (4: add, remove, reject), group id (4), key (8), article number (8) | JSON: entries refused, first reason |
   | GET /v5/ID/entries/F | - | all entries of file F (0 to 15) as a stream, records as in write; for -trim and -validate-only |

   At most 65,536 records per request; a reply that is cut off is an error. The programs compute the key themselves (salt from /info), so
   8 bytes travel per article, not the Message-ID. ID stands for the index (a hash of its salt): another index behind the same address is
   noticed at once.
4. **Lookups.** `Exists` and `LookupGroups` are one request each; `LookupLocationsBatch` is one per 10,000 ids. Limit 10 s. When the server
   does not answer:
   - nntp-server and web answer at once, somebody is waiting there. The callers can do that today: a peer is told to try again later (CHECK 431,
     IHAVE 436; TAKETHIS 400 and the connection closes, as RFC 4644 wants it), a reader who asks for a Message-ID outside the group gets 403, Xref
     names only the own group (a failed batch is not asked again one by one). After a failed try no new one starts for 2 s.
   - All other programs wait and ask again until the server is back or they are stopped. So a fetcher never skips an article for this, and a
     history-rebuild of many hours survives a break.
5. **Entries.** A program has one batch on the way, in order, and sends it again (after 1, 2, 4, ... 15 s) until the server confirmed
   it. The server confirms after v4 has synced its journal. Sending twice does no harm: an entry has the same result the second time. The
   server drops a write whose client hung up while it waited for its turn, so an old copy does not land after a newer batch. While the server
   is away the queue (20,000 entries) fills up and storing waits, as it does today for a hanging disk.
6. **Removing.** A removal that names an article number takes only an entry with that number or without one; so a late one never hits an article that
   was stored again (a group never uses a number twice). expire-news removes past the queue: one request, 10 s, no second try. It holds the group's
   write lock meanwhile, and the other programs wait 30 s for that lock at most. On failure it ends the trim; its pending table is the retry, on the next
   run. Entries of an expired article go 24 hours after it at the earliest, long after any repeated add.
7. **Stopping without the server.** From the moment a program is told to stop it waits at most 60 s for the server, then it gives up the waiting
   entries, logs how many and counts them as errors. The time has to start in Processor.Close, not in History.Close: the programs wait for an empty
   history queue before they close the history (Batch.CheckNoMoreWorkInMaps), that would be for ever. history-rebuild adds lost locations later; a
   lost reject is refused and remembered again when it is offered again.
8. **Starting without the server.** nntp-server and web start and serve readers, the others wait. One log line when the server is gone, one per
   minute with the number of waiting entries, one when it is back.
9. **Settings.** Address and password of the history server in the main DB, on the admin page with the state of the connection; read at the
   start of a program. All openers use them (processor, expire-news, history-rebuild, recover-db), before any look at local files: recover-db decides
   today by the files in data/history whether there is an index to update, and history-rebuild picks its mode there. The resume mark of
   history-rebuild gets the id of the index, so a mark of another index does not skip groups. The server itself has no database: it takes `-data` (the
   index is in DATA/history, so the tools work on it), `-listen`, `-password-file`, `-tls-cert`, `-tls-key`.
10. **Safety.** Every request needs the password; it is checked before the body is read. Without TLS both sides accept only loopback and private
    addresses (10/8, 172.16/12, 192.168/16, 100.64/10 for Tailscale, fc00::/7), checked on the real connection; no proxy from the environment, no
    redirects. So the password never crosses the internet in the clear.
11. **Remembered rejects** expire on the server, with the worker that v4 has; the programs pass their HistoryRejectDays along with /info.
12. **The fetcher asks per listing.** Today the feeder asks article by article in one goroutine (reuseStoredArticle in
    internal/processor/proc_DLArt.go). Over 28 ms that is 35 articles per second for a group, whatever the number of connections. It will
    ask once per chunk of the listing (up to 1,000 ids), beside the duplicate check, which already works like that.
13. **-trim and -validate-only** read the whole index once through /entries and compare it with the group databases as today. They are needed after
    recover-db or author-convert renumbered groups. For arc1-ca that is 44 GB: an hour at 100 Mbit/s.

## Limits, on purpose
- One index per installation. Group ids are numbers of its own main DB, and "known" means "this installation has it": with one list for two
  installations each would refuse articles only the other one has.
- arc1-ca then depends on the connection: while it is down, reading works, new articles wait or are refused for the moment, no article is lost.
- A peer that sends CHECK gets one answer per round trip and connection: 35 per second from Ohio, over 1,000 from next door. Text feeds bring a few
  per second at most. Reading the waiting CHECKs ahead and asking for all at once is possible later (about 60 lines).
- `-xref full` costs one round trip per single article (ranges are one request). The default, partial, asks nothing.
- `history-rebuild -v4-build` (growing) and `-analyze-only` run on the server's machine; for the first the history server has to stop for some minutes.
- No second copy and no splitting over several machines: the index can always be built again from the group databases; a ZFS snapshot is the backup.
- Changing the address needs a restart of the programs; so does another index behind the same address.

## Why not something else
- **A network disk (NFS, SMB):** SQLite's WAL does not work there with several machines, and v4 would read old buckets from the client's cache.
- **A disk over the network (iSCSI, NBD) for v4:** no code at all, but every read is a round trip of its own; good next door, useless from Ohio.
- **Redis, MySQL, PostgreSQL:** more space than v4 for the same 1.8 billion entries (estimated 2 to 5 times), and one more system to look after.

## Moving arc1-ca (every step on the user's word)
1. Take a ZFS snapshot of tank0/go-pugleaf/data with its history dataset and build the index on a clone of it, so no program has to stop (the tool
   refuses while another process holds one of the files): `history-rebuild -data CLONE -v3-migrate -tmp SCRATCH`. It reads the v2 index and all group
   databases, so it also finds what was fetched with -history=false. Needs about 100 GB of scratch space and 40 GB for the result (6.6 TB are free).
   Not timed yet; hours.
2. Copy the 16 files and VERSION (37 GB) straight to the server's machine, never through the home line. `-v4-build` there: minutes. On ZFS: recordsize 16K.
3. Start the history server. Stop all programs on arc1-ca, enter address and password, start them. Run `history-rebuild` once for what came in since
   the snapshot; it works beside the others and can be stopped and continued.
4. Way back: stop the programs, copy the v4 files from the server into data/history, clear the address. Not the old v2 files: they still have what
   expired since, and history-rebuild only adds.

The test of v4 on hard disks (slice 5 of the v4 plan) is not needed for this: the index sits on SSDs.

## Slices
| # | Slice | Code | Tests |
|---|---|---|---|
| 0 | v4 with article numbers, merged (its own plan) | - | - |
| 1 | network: handler, client, stopping, cmd/history-server with build script and unit file | 680 | 600 |
| 2 | settings, admin page, all openers, README | 240 | 130 |
| 3 | fetcher asks per listing; expire-news removes with one request; -trim and -validate-only over the network | 190 | 220 |
| 4 | trial with 25 real groups, then arc1-ca | - | - |

About 1,100 lines of code and 950 of tests (v4 has 3,850 in total). One review per slice as usual.

## Tests (no timing tests)
- The rule tests of v4 run twice: on local files and through the network. A history-rebuild, a -trim and a -validate-only through the network give the
  same result as on local files.
- A confirmation that gets lost: the batch comes again, every entry is there once. A server killed in the middle of a run and started again: nothing
  confirmed is missing, the rest is sent again.
- Server away: CHECK 431, IHAVE 436, ARTICLE by Message-ID 403, reading in a group works; a fetcher and a history-rebuild wait and go on. A program
  with waiting entries ends after the limit and reports the lost ones.
- expire-news: a failed removal keeps its pending entry; a late removal leaves an article alone that was stored again.
- recover-db finds the remote index without local files; a resume mark of another index is not used.
- Wrong password, another index, too many records, a cut-off reply, a public address without TLS: refused with a clear message.
- The fetcher sends one request per chunk of the listing.

## Review
One round, 2026-12-30 (/claude/projects/go-pugleaf/reviews/history-v5-design-2026-12-30/): six points. Five were right and are worked in: the limit
for stopping started too late (7), a late removal (6), local files looked at before the setting (9), the way back and the first moving step. Not a
real case: an add repeated more than 24 hours later, because all programs of a machine lose and regain the server together. From its notes: Xref does not
repeat a failed batch, no proxy and no redirects, reply lengths are checked, the fetcher waits instead of skipping large crossposts.

## Questions to the user
1. Build it? It also answers the open question about v4: with v5 the article numbers cost no memory on arc1-ca, so v4 would get them.
2. Where does the server run? Ohio has the room (its ZFS cache is limited to 16 GB today; on SSDs that is enough to start with). news-can is
   100 times closer; does it have 30 GB of disk, better an SSD, and some memory to spare?

## Outcome
Merged into testing-001 on 2026-12-30 (502b1523, branch history-v5-network a0ce61fe). Not switched on anywhere.
- Two review rounds: round 1 found two defects (the stop limit also cut off a healthy server; any trim error ended the expiry of all later
  groups), both fixed with tests; round 2 found nothing. Records: /claude/projects/go-pugleaf/reviews/history-v5-network-2026-12-30/.
- Full test list on the merged result: passed.
- Trial on arc1-ca with a copy of 25 real groups, 5,171,826 entries, server and client on the same machine: the same counts locally and over the
  network, a second top-up adds nothing, a trim removes exactly the 215,447 entries taken out, a top-up with the server killed 6 times loses
  nothing, and the files copied back work as a local index.
- Not measured: speed over a real distance, and the full index of 1.82 billion entries (about 32 GB of tables before compression).
- Open, the user's decision: where the server runs, and when a live server switches.
