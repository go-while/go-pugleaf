# author-convert

The one pass per group database of the From search (`/search?from=<address>`): renumber the
articles by date, rebuild the threads, add the `author_key` column and its index, and build the
group's author bloom filter. Without `<data>/cfg/author-bloom.bin` the web has no From search.

Stop every writer of the data directory first (web, NNTP server, fetcher, importers).

```
author-convert -data <dir> -groups-file batch.txt -dry-run -par 8                       # count only
author-convert -data <dir> -groups-file batch.txt -force -ack-history-rebuild -par 8    # convert
```

- `-group` takes a name, a comma separated list, `prefix*` or `$all`; `-groups-file` one name per line.
- Filters go to `<bloom>.partial`, the selection and the groups done to `<bloom>.partial.json`.
  The bloom file is written only when every group selected since the first unfinished run is
  done; a retry may name only the remaining groups. A failed group exits 1.
- A group database under 64 MiB keeps its page size; larger ones get `-sqlite-page-size` (default 64 KiB). This is
  the minimum of nntp-fetcher `-convert-pagesize` (which also has a maximum): every table and index takes at least
  one page.
- Groups with spam or user spam flag rows, or with pending history trims of expire-news, are refused.

## History after a conversion

The renumbering leaves the history index with wrong article numbers for the converted groups
(Xref, history locations). Before the NNTP server serves them again run:

```
history-rebuild -data <dir> -restart   # a rebuild resumed from an older rebuild.progress would skip groups
history-rebuild -data <dir> -trim      # removes locations of articles no longer in a group (expired crossposts)
```
