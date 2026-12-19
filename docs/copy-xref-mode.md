# Copy/xref mode

Copy/xref mode keeps the `Xref:` header of the source server, so go-pugleaf can sit
between an old spool and a new INN that runs with `xrefslave: true`. Such an INN takes
the article numbers from each article's Xref and refuses articles without one.

Example: repack an INN CNFS spool. Fetch the old spool into go-pugleaf, hide the spam
there, then send the rest with `nntp-transfer` to a fresh INN with `xrefslave: true`.
The mode is for this export and reimport into INN only, not for serving readers.

## Turning it on

- Admin page, tab Settings, row "Copy/xref mode": tick the box and save.
- Only while no newsgroup holds articles: no groups yet, or only empty ones (by the
  message_count and last_article counters of the main database). The server checks this
  again in the same statement that sets the bit, so a database with articles can not be
  switched into the mode.
- It is permanent. No page, flag or tool turns it off. Start with a new data directory
  (`-data`) if you need a normal instance.
- The bit is the main DB config key `CopyXrefMode` (`true`). Every tool reads it once at
  start: restart running fetchers, importers, `nntp-server` and `nntp-transfer` after
  enabling it.

## What changes

- Intake (fetcher, importers, NNTP peers): the received `Xref:` line, with its
  continuation lines, stays unchanged in the stored header block. Without the mode it is
  stripped. Article numbering, history and Path are unchanged: go-pugleaf numbers its own
  groups as always. A crossposted article is stored once; its original Xref already lists
  all groups of the source.
- `nntp-transfer`: the relayed headers keep the stored Xref unchanged (the verbatim relay
  and the rebuilt header block). Articles with `hide > 0` (hidden in go-pugleaf, for
  example as spam) are not sent; they are counted as skipped. The run summary prints one
  more line with the hidden articles and the offered articles without a stored Xref (an
  xrefslave INN refuses those).
- Unchanged: the peer feeds of `nntp-server` drop the Xref as before; POST to another
  server never carries it.

