# Copy/xref mode

Copy/xref mode keeps the `Xref:` header of the source server, so go-pugleaf can sit
between an old spool and a new INN that runs with `xrefslave: true`. Such an INN takes
the article numbers from each article's Xref and refuses articles without one.

Example: repack an INN CNFS spool. Fetch the old spool into go-pugleaf, hide the spam
there, then send the rest with `nntp-transfer` to a fresh INN with `xrefslave: true`.
The mode is for this export and reimport into INN only, not for serving readers.

## Turning it on

- Admin page, tab Settings, row "Copy/xref mode": tick the box and save.
- Enable it before any intake starts (fetcher, importer, NNTP peers): on a new data
  directory, before the first article arrives.
- It is refused while a newsgroup holds articles by the message_count and last_article
  counters of the main database (no groups, or only empty ones, are fine). This is no
  absolute guarantee: articles are committed to a group before the counters are updated,
  so an import that runs while you enable the mode can slip through.
- It is permanent. No page, flag or tool turns it off. Start with a new data directory
  (`-data`) if you need a normal instance.
- The bit is the main DB config key `CopyXrefMode` (`true`). Every tool reads it once at
  start: restart running fetchers, importers, `nntp-server` and `nntp-transfer` after
  enabling it.

## What changes

- Intake (fetcher, importers, NNTP peers): the received `Xref:` line, with its
  continuation lines, stays in the stored header block (the mbox importer repairs it like
  every field: `Xref : v` becomes `Xref: v`, a tab becomes a space). Without the mode it is
  stripped. Article numbering, history and Path are unchanged: go-pugleaf numbers its own
  groups as always. Every local copy of a crosspost keeps the same original Xref, which
  lists all groups of the source.
- `nntp-transfer`: the relayed headers keep the stored Xref unchanged (the verbatim relay
  and the rebuilt header block). Articles with `hide > 0` (hidden in go-pugleaf, for
  example as spam) are not sent; a crosspost is not sent from any group when its copy in
  one local group is hidden (group names matched case-insensitively, Newsgroups split like
  the importer does). They are counted as skipped. When that check fails for a crosspost
  (a group database can not be read), the article is held back and counted as retry, so
  the group stays open for the next run. The run summary prints one more line with the
  hidden articles and the articles loaded without a stored Xref (an xrefslave INN refuses
  those). That count leaves out the hidden and held-back articles and is taken before the
  second Redis cache check and the send, so it is not a count of sent articles; articles
  the first Redis check or the peer's CHECK answer already excluded are never loaded and
  not counted.
- Unchanged: the peer feeds of `nntp-server` drop the Xref as before; POST to another
  server never carries it.

