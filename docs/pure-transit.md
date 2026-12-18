# Pure transit

Add `-pure-transit` to an existing **nntp-server** command on a dedicated relay.
Use the normal hostname, listeners, enabled groups and inbound and outbound peers.
For example, these arguments select a two-minute duplicate window and allow
articles up to 2 MiB unless the sending peer has its own size limit.

```sh
-pure-transit -transit-id-minutes 2 -maxartsize 2097152
```

This boot option is off by default. It requires the outgoing feed and overrides
`-history`. It applies only to the NNTP process. Leave reader and web posting
services stopped on this node. There is no migration or replay of an existing
reader queue. Starting without the flag restores the normal storage path.

## Delivery and loss

The relay checks incoming IHAVE and TAKETHIS articles against the usual peer,
Path, header, size, date, group and moderation policies. A successful group
lookup can be reused for 30 seconds. Outgoing patterns and flags apply to the
original Newsgroups list. Posting and reader service are disabled. An ARTICLE,
HEAD, BODY or STAT lookup receives 430.

The relay keeps the body in NNTP wire format. It normalizes line endings and
leading dots during intake, checks line lengths and NUL bytes, then sends the
same buffer to every interested peer. Header rewriting remains separate.
Queue byte limits charge the allocated body buffer and the stored header bytes.
The queue shares one payload across interested peers. Each acceptance, refusal
or rejection settles that peer. The last settlement releases the payload.
The relay clears reusable body buffers before caching them. The idle buffer
cache holds at most 20 MiB per process, outside the queue byte limits. It
does not retain articles or Message-IDs. A buffer still referenced by an
in-flight sender after peer removal is left to the garbage collector.
Temporary failures retry in RAM. An article with no interested peers leaves only
its Message-ID. No article, backlog, outgoing queue or Message-ID history is
written to disk by this path. The configuration database, aggregate peer stats
and configured logging still use disk.

**A successful transfer to the relay does not guarantee delivery after a restart.**
On SIGINT or SIGTERM the relay stops accepting articles, lets the sender drain
and logs outstanding delivery counts per peer before discarding them. A crash
loses all queued deliveries. Each start begins with an empty duplicate window.

## Sizing and overload

| Boot flag | Default | What it bounds |
| --- | ---: | --- |
| `-transit-id-minutes` | 2 | Lifetime of accepted and remembered rejected IDs from intake |
| `-transit-max-ids` | 4,000,000 | Recent IDs, separate from pending deliveries |
| `-transit-max-articles` | 40,000 | Distinct queued articles |
| `-transit-max-bytes` | 268435456 | Shared header and body bytes |
| `-transit-peer-articles` | 10,000 | Outstanding articles per peer |
| `-transit-peer-bytes` | 67108864 | Outstanding header and body bytes per peer |
| `-transit-drain` | 30s | Graceful drain time before sender shutdown |

Pending deliveries suppress duplicate IDs even past the window. Size the ID
limit for the peak number of distinct IDs in the window. For text feeds, the
count limits may bind first. For binary feeds, provision bytes for the expected
rate times the time a peer can lag, plus room for a full article. Include
additional memory for IDs, per-peer metadata, connections, incoming articles
and sender batches. Queue limits do not bound process memory.

A full ID window or global queue defers new offers. At admission, all selected
peers must have space. **One slow peer can apply backpressure to the entire
matching feed.** CHECK can return 431 and IHAVE 436. A temporary failure after
a TAKETHIS body results in 400 and disconnect. An unsuccessful admission
creates no partial delivery and no accepted ID. There is no disk spill.

100 Gbit/s of input is 12.5 GB/s before framing. At that rate the default
64 MiB peer budget represents about 5.4 ms of lag. Increase it for fast
binary feeds and plan for the sum of all outbound rates. These defaults
are starting limits, not a measured throughput rating.
