# recover-db

Checks and repairs the group databases (`-repair`, `-rebuild-threads`, `-parsedates` /
`-rewritedates`, `-scan-out-of-order-overview`, `-reorder-by-datesent`, `-convert-pagesize`)
and merges case-variant newsgroups (`-merge-case-variants`). Run `recover-db -h` for every
flag. The write modes need `-force` and an explicit `-data`: always pass a scratch root such as
`-data ./data-test-<name>` when testing, the default `-data ./data` is the live data directory.

## Merging case-variant newsgroups (`-merge-case-variants`)

Old importers create groups as their Newsgroups header spells them, so a name can exist in
several spellings (`net.general`, `NET.general`, `Net.General`). `-merge-case-variants` merges
every spelling of a name into one target group:

- the target is the lowercase spelling when that group exists, else the spelling with the most
  articles (a tie goes to the name that sorts last, i.e. the one with lowercase letters first);
- names with a single spelling (`digitalmars.D`, `D.gnu`) are not touched;
- `-group` limits the run to lowercase names, in the usual syntax: `'$all'` (default), `'net.*'`,
  or a name or comma list (`NET.general` and `net.general` select the same name).

```bash
# dry run: lists every name with more than one spelling, the target and the article counts
recover-db -data DIR -merge-case-variants [-group 'net.*']
# merge
recover-db -data DIR -merge-case-variants -force [-group 'net.*']
```

With `-force`, for each variant:

1. its group database is backed up with `VACUUM INTO` (a consistent copy, WAL included) to
   `DIR/case-merge-backup/<UTC time>/db/<md5>/<name>.db`, the layout of `DIR/db`;
2. its articles are copied into the target through the database batch writer, with their stored
   headers, body and spam/hide counters; message-ids the target already stores are skipped (one
   batched lookup per 1000 articles), and every copied article is checked to be in the target;
3. the target's threads are rebuilt from scratch (the code of `-rebuild-threads`), once per name;
4. the history index (`DIR/history`, if it exists) is re-pointed: every article of the variant
   gets the target's `groupID:articleNum` token and loses the variant's; the tokens of articles
   expire-news already deleted from the variant (`expire_history_pending`) go as well;
5. the variant is removed: in one main-database transaction its `section_groups` rows and
   `user_favorite_groups` rows move to the target (unless the target is listed there already),
   its `spam` and `user_spam_flags` rows are copied to the target's article numbers, its
   `post_queue` rows are re-pointed to the target, its `newsgroups` row is deleted and the
   `hierarchies` count of its top level is recounted; before that its rows in `DIR/progress.db`
   (fetch progress, retries, stalls) are deleted; after the commit its database files
   (`.db`, `-wal`, `-shm`) and the empty `db/<md5>` directory are removed.

A variant that fails before step 5 (unreadable database, failed backup, copy, thread rebuild or
history update) is left in place with nothing of it deleted, and the run goes on with the next
one; articles already copied into the target stay there and are skipped by the next run. A
re-run continues where the last one stopped; once everything is merged it is a no-op. SIGINT or
SIGTERM stops between variants. The exit code is 1 when a variant failed, the run was
interrupted, or files of a merged variant could not be removed (the log names them).

Not changed: `group_routes` and the peers' and providers' patterns (wildmat strings that may name
a variant), the outgoing feed queue (`cfg/feed-queue.sq3`, owned by nntp-server; the sender drops
items of a vanished group by age), nntp-transfer's `transfer-progress` statistics and the
nntp-analyze caches.

Stop the importers and the fetcher first (they create mixed-case groups as written); restart the
web server and the NNTP server afterwards, so their caches drop the removed groups.
