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

Feed errors are answered immediately so a bad article cannot stall later
commands in the pipeline. Only AUTHINFO errors retain the `-errordelay` delay.

Pure-transit IHAVE and TAKETHIS accept up to 262,144 lines per article,
matching the fetcher's ARTICLE limit. This includes up to 1,024 header lines,
the blank separator and the body. The terminating dot is excluded. The
configured byte limits still apply independently.

Intake counts the article's original line endings and excludes stuffing dots
and the final dot line. Group size policy counts CRLF-normalized bytes. A
nonstandard LF-only body at the intake limit can therefore exceed the group
limit by one byte per line. A separate raw read bound includes all framing,
stuffing and the dot line. It is four times the intake limit, clamped to
1–64 MiB. Even an 80 MiB setting cannot receive a 70 MiB article. Once the
raw bound is exceeded the server closes the connection to avoid treating
body bytes as commands.

## Delivery and loss

The relay checks incoming IHAVE and TAKETHIS articles against the usual peer,
Path, header, size, date, group and moderation policies. A successful group
lookup can be reused for 30 seconds. Outgoing patterns and flags apply to the
original Newsgroups list. Posting and reader service are disabled. An ARTICLE,
HEAD, BODY or STAT lookup receives 430.

The relay keeps the body in NNTP wire format. Intake copies complete CRLF
lines together from the bytes already buffered, without waiting to fill a
batch. When another read is needed and the current chunk has room, intake
can read straight into that chunk. Only complete, normalized lines count
toward the body. The connection saves any remaining bytes, including
pipelined commands, before the chunk can be sent or reused. This can use
up to one chunk (normally 256 KiB, up to 800 KiB on Linux) per active input connection in addition to its
16 KiB reader, outside the queue limits.

Intake handles partial lines, unusual line endings, unescaped leading dots
and the final dot individually. It checks line lengths and NUL bytes. All interested
peers share the immutable body chunks. On plain TCP, each sender can gather its
rewritten headers, the chunks and the terminating dot in a single vectored
write. TLS, compression and pending buffered output use the buffered writer.

Queue byte limits charge the stored headers and the full capacity of every
body chunk, including unused space in the last one. A cold stream starts with
an 8 KiB buffer. A cold 9 KiB body without a hint needs that block plus
a 256 KiB chunk, so a 64 KiB per-peer queue refuses it even before headers.
By default, warm binary streams allocate 256, 256, 224 and 64 KiB blocks
as needed, then repeat 256 KiB for larger articles.
For example, a 769 KiB body on a warmed binary stream occupies 800 KiB.

**Experimental:** the pipe path described here is used automatically in this mode
where it applies. A short measurement between two hosts over a real network
showed no saving in CPU time: with 1,448-byte segments the pipe was full after
about 370 KB, and the rest of each article was copied as usual.

On Linux/amd64 with AVX2, a plain TCP input whose previous body and current
size limit are both at least 384 KiB can use an 800 KiB first block and a
1 MiB pipe. The relay peeks into memory for the same validation as usual,
then consumes bytes into the pipe. One plain TCP sender can splice a checked
range from that pipe. Other peers and retries use the complete memory copy.
TLS and compression use ordinary I/O. If pipe allocation or resizing fails,
or all 32 pipe slots are occupied, intake uses the usual chunks.

A retained pipe adds 1 MiB to both global and per-peer article charges.
For example, the same 769 KiB body with a pipe costs 1,824 KiB before
headers. A small queue can therefore refuse it. Each pipe uses two file
descriptors. The first sender to claim it closes both after its write,
even on failure. Settlement or shutdown closes an unclaimed pipe. The
queue charge stays fixed until the last delivery settles.

The relay checks capacity for every selected peer before it accepts an article.
Each peer has its own queue lock. Workers take new deliveries in arrival order
without scanning articles already in flight. Due retries go first, ordered by
retry time. A standby can take a released delivery immediately but still
respects an explicit deferral from a peer.

Each acceptance, refusal or rejection settles one peer's reference to the
shared article. The last settlement releases the payload.
The idle buffer cache holds at most 20 MiB plus twelve 800 KiB blocks per process outside the queue
byte limits. Intake also returns rejected bodies and bodies without a
destination to this cache. It resets buffers to length zero without wiping
the allocation. Prior payload bytes can remain in RAM until overwritten or
reclaimed. Validation and output see only the bytes written for the current
article. A buffer still referenced by an in-flight sender after peer removal
or borrowed by a lookup is left to the garbage collector.
Temporary failures retry in RAM. An article with no interested peers leaves only
its Message-ID. No article, backlog, outgoing queue or Message-ID history is
written to disk by this path. The configuration database, aggregate peer stats
and configured logging still use disk.

**A successful transfer to the relay does not guarantee delivery after a restart.**
On SIGINT or SIGTERM the relay stops accepting articles, lets the sender drain
and logs outstanding delivery counts per peer before discarding them. A crash
loses all queued deliveries. Each start begins with an empty duplicate window.

## Rolling outbound delivery

By default the sender runs in batches. To let each primary streaming connection
offer new articles while earlier replies are still outstanding, add these
options to the pure transit command.

```sh
-transit-takethis-window 500 -transit-check-window 500 -transit-window-bytes 8388608
```

The connection has one writer and a separate reply reader. A positive
TAKETHIS window enables rolling delivery. The writer groups up to 32 ready
CHECKs in one flush, splitting earlier when the output buffer, CHECK window
or byte budget fills. It sends a partial group immediately if no more articles
are ready. The sender settles up to 32 available final replies together and
flushes the results before waiting for more work. Neither operation has a
batch timer. A peer can request one article and receive its body while
other CHECKs are still unanswered.

The rolling sender uses the returned Message-ID and the pending command for
that article to handle reordered replies, even across CHECK and TAKETHIS.
A reply without a Message-ID can be applied only when a single article is
pending. An ambiguous, unknown or invalid reply closes the connection and
leaves unfinished articles for retry. With CHECK enabled, a lax-only Message-ID goes through
CHECK alone so that an untagged 501 can be attributed safely. The sender
settles the valid prefix of replies already read before a connection fails.
After a split CHECK failure, a standby can take unattempted rows immediately.
The per-reply timeout applies to outstanding commands, excluding locally
queued bodies awaiting a TAKETHIS slot.

Each CHECK reserves space for the article until a final reply. A 238 moves it
to the wanted list, still using a CHECK slot until transmission. Sending the
body transfers the slot to the TAKETHIS window. Each final reply frees its
slot and byte reservation.
A failed connection puts unfinished deliveries back on the queue for retry.
IHAVE and standby delivery of a primary's backlog keep their existing protocol.

Both stages share the per-connection byte budget. The estimate uses the stored
headers, body and 512 bytes of framing allowance. One larger article can travel
alone so it cannot block the queue indefinitely. References borrow the queued
payload. A window of 500 permits up to 500 outstanding commands of that kind,
but the default 8 MiB permits only about ten 768 KiB articles across both stages.
Size the per-peer and global queue limits for all active connections as well.

For a large CHECK window, set `-transit-check-window 65536` and enable
rolling delivery with a positive `-transit-takethis-window`. Each stage
accepts up to 131,072 slots per connection. A slot is a ceiling on pending
work. Filling 65,536 CHECK slots with distinct 768 KiB articles would pin
48 GiB of payload. At 800 KiB per warmed body the retained capacity is
50 GiB before headers, queue metadata and connection buffers.
The default global and per-peer article limits also prevent that depth.
Reserve bytes and article counts for the backlog you can afford. Connections
allocate tracking buffers up front, bounded by the queue counts and the
per-connection byte budget, with room for the ordinary batch sender.

Use `-transit-direct` only if **all** primary streaming peers want unsolicited
TAKETHIS. This skips CHECK and counts each transmitted article as an offer.
It can save a round trip but sends the full body even for duplicates and
refused articles. It requires a positive TAKETHIS window. Leave it off when
a peer needs CHECK or rejects significant traffic.

Inbound statistics remember up to 131,072 distinct CHECK fingerprints per
connection to count matching TAKETHIS once. Overflow evicts one entry, so
a later transfer can count as a new offer. A 64-bit fingerprint collision
could also skew that counter. Routing and duplicate checks use full IDs.

## Sizing and overload

| Boot flag | Default | What it bounds |
| --- | ---: | --- |
| `-transit-id-minutes` | 2 | Lifetime of accepted and remembered rejected IDs from intake |
| `-transit-max-ids` | 4,000,000 | Recent IDs, separate from pending deliveries |
| `-transit-max-articles` | 40,000 | Distinct queued articles |
| `-transit-max-bytes` | 268435456 | Shared header and body bytes |
| `-transit-peer-articles` | 10,000 | Outstanding articles per peer |
| `-transit-peer-bytes` | 67108864 | Outstanding header and body bytes per peer |
| `-transit-takethis-window` | 0 | Rolling TAKETHIS slots per connection, 1–131072 to enable |
| `-transit-check-window` | 500 | Rolling CHECK slots per connection, 1–131072 |
| `-transit-window-bytes` | 8388608 | Estimated outstanding article bytes per rolling connection |
| `-transit-direct` | false | Skip CHECK on primary rolling streams |
| `-transit-drain` | 30s | Graceful drain time before sender shutdown |

The relay hashes each Message-ID to one of 64 in-memory shards. The recent
ID and any active article share a shard so concurrent offers for the same ID
cannot both succeed. All shards share the configured limits. When the history
fills, expired entries on other shards can free space for a new ID.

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

100 Gbit/s of input is 12,500 MByte/s before framing. At that rate the default
64 MiB peer budget represents at most 5.4 ms of lag. Increase it for fast
binary feeds and plan for the sum of all outbound rates. These defaults
are starting limits, not a measured throughput rating.
