# recover-db

Checks and repairs the group databases (`-repair`, `-rebuild-threads`, `-parsedates` /
`-rewritedates`, `-scan-out-of-order-overview`, `-reorder-by-datesent`, `-convert-pagesize`)
and merges case-variant newsgroups (`-merge-case-variants`). Run `recover-db -h` for every
flag. The write modes need `-force` and an explicit `-data`: always pass a scratch root such as
`-data ./data-test-<name>` when testing, the default `-data ./data` is the live data directory.

## Merging case-variant newsgroups (`-merge-case-variants`)

```bash
recover-db -data DIR -merge-case-variants [-group 'net.*']          # list only
recover-db -data DIR -merge-case-variants -force [-group 'net.*']   # merge
```

Every name that exists in more than one spelling (`net.general`, `NET.general`, `Net.General`)
is merged into its lowercase spelling, which is created when missing. Names with one spelling
(`digitalmars.D`) are not touched. `-group` is `$all`, `prefix*` or one name, compared lowercased.

Per variant: its articles are copied into the target (`INSERT ... SELECT` over `ATTACH`, numbered
after the target's highest number; message-ids the target has are skipped), its history entries
(`DIR/history`, if present) are re-pointed to the target, the target's threads are rebuilt and
its counters set. After all copies: the variant's `section_groups`, `user_favorite_groups` and
`post_queue` rows move to the target, its database files and its `newsgroups` row are removed
(with its `spam` and `user_spam_flags` rows; the spam/hide counters travel with the articles).

There is no backup and no failsafe: take a snapshot first. Every step can run again, so after a
crash or an error run it again. Stop the importers and the fetcher first; restart the web server
and the NNTP server afterwards.
