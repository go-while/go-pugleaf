# recover-db

Checks and repairs the group databases (`-repair`, `-rebuild-threads`, `-thread-pending`, `-parsedates` /
`-rewritedates`, `-scan-out-of-order-overview`, `-reorder-by-datesent`, `-convert-pagesize`)
and merges case-variant newsgroups (`-merge-case-variants`). Run `recover-db -h` for every
flag. The write modes need `-force` and an explicit `-data`: always pass a scratch root such as
`-data ./data-test-<name>` when testing, the default `-data ./data` is the live data directory.

One mode per run: two modes in one call are refused (exit 2) and nothing is opened;
`-rewritedates` belongs to `-parsedates`. The modes skip newsgroups that have no database file
(a group that never got an article) and say at the end how many they skipped.

`-reorder-by-datesent` writes a renumbered copy (`DIR/db.new/...`) for swapping in by hand with
the services stopped. Ties use the old article number, and undated articles come last.
The copy is published with a hard link in its own directory after the thread rebuild. An existing
copy or SQLite sidecar is left untouched and fails the run. Move the old output aside before retrying.
An interrupted run leaves its unfinished copy behind, a hidden file of up to the size of the group
(`DIR/db.new/<hash>/.reorder-*.db`): delete it by hand.
It refuses a group that has `spam` or `user_spam_flags` rows: they are keyed
by article number and would mark other articles after the swap. It also refuses a group with
pending history trims of `expire-news -trim-history` (run that again after their 24-hour hold)
and a group that has the `author_key` column of the From search: the copy would have neither.
`author-convert` is the tool that renumbers a group by date and gives it that column. The copy's
article number sequence goes on where the group's stands, so no number is handed out twice after
the swap. The history index still has the old numbers: after swapping a copy in, run
`history-rebuild -restart` and then `history-rebuild -trim` before the NNTP server serves the
group again. The trim works on the whole index: it also forgets the message-ids of articles that
expired in other groups, so a peer that offers one of those again can deliver it.

## Threading what a -no-threading run stored (`-thread-pending`)

```bash
recover-db -data DIR -force -thread-pending [-group 'gmane.*'] [-thread-chunk 10000] [-max-par 2]
```

Threads only the articles that are in no thread yet (the ones a fetcher or importer stored with
`-no-threading`), in article-number order, `-thread-chunk` articles per transaction: each chunk
writes its threads rows, thread_cache rows and reply counts together. Existing threads are kept,
and a stopped run goes on where it stopped when started again (an article counts as threaded
once it has a threads row; there is no stored mark). It may run while a `-no-threading`
fetcher or importer writes the same group, not while a writer that threads does (fetcher or
importer without `-no-threading`, a server storing posts with threads). As at intake, a reply
whose parent has a higher number in a later chunk stays a thread root; `-rebuild-threads` merges
those. Groups without a database file are skipped.

## Merging case-variant newsgroups (`-merge-case-variants`)

```bash
recover-db -data DIR -merge-case-variants [-group 'net.*']          # dry run: list only
recover-db -data DIR -merge-case-variants -force [-group 'net.*']   # merge
```

Every name that exists in more than one spelling (`net.general`, `NET.general`, `Net.General`)
is merged into its lowercase spelling, which is created when missing. Names with one spelling
(`digitalmars.D`) are not touched. `-group` is `$all`, `prefix*` or one name, compared lowercased.

The dry run merges, creates and removes no group and opens no group database (the main
database is opened as in every mode, which creates and migrates it when missing). Per name it
prints the target with its article count or `(would be created)`, then every other spelling with
its count and active flag, and at the end the totals: variants, their articles, targets to
create. The counts are the stored `newsgroups.message_count`; the variant total also counts
message-ids the target or another spelling already has, so it is an upper bound of what the
merge adds (the merge logs the number it copied per variant).

Per variant, over `ATTACH` in batches of 5000 articles: target rows without a body get the
variant's complete row (same message-id, number kept), then the articles the target lacks are
copied, numbered after the target's highest number ever used. Its history entries (`DIR/history`,
if present) are re-pointed to the target, the target's threads are rebuilt and its counters set;
the target is made active when any spelling was. After all copies: the variant's
`section_groups`, `user_favorite_groups` and `post_queue` rows move to the target, its database
files and its `newsgroups` row are removed. Its `spam` list rows and `user_spam_flags` are dropped,
not moved: the articles keep their spam/hide counters, but the admin spam list loses those entries
and users can flag them again. Both modes need an explicit `-data`; no other mode runs with it.

There is no backup and no failsafe: take a snapshot first. Every step can run again, so after a
crash or an error run it again. Nothing is removed unless the history committed every write.
Stop every writer first: importers, the fetcher, the web server and the NNTP server. A post or
feed article that reaches a variant after its copy is deleted with it. Do not run expire-news
during the merge. Start them again afterwards. The merge refuses, before any change, while a
variant has history trims of `expire-news -trim-history` pending: run that again after their
24-hour hold, then merge.
