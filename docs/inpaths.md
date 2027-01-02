# Inpaths statistics

Enable `-inpaths` on `nntp-server`, `nntp-fetcher`, or both, or turn on
"Record inpaths (Path statistics)" in the web admin settings for both. Both
default to off; either one turns recording on. The processes read the
setting at start, so restart them after a change. The recorder counts relay identities and adjacent hops in
the Path of newly committed articles. It counts a crosspost at its first
committed group copy, skips local crosspost copies made by the fetcher, and
omits the final Path element. Only stored articles count: a server with
`-pure-transit` stores none and records nothing, and web posts, which the
web process files, are not counted.

Copies of crossposts processed independently in bulk mode are deduplicated
within the most recent 262,144 counted crosspost IDs per process. A copy
arriving after its ID has been evicted or the process has restarted can
count again.

Each enabled process publishes nonempty INN ninpaths 3.1.1 dumps under
`<data>/logs/path` at UTC day rollover and on graceful shutdown. The
directory must be creatable at start: a process with recording on (flag or
setting) refuses to start when it cannot create it. An article whose stored
Path is longer than 1,023 bytes, or has a relay name longer than 127 bytes,
is not counted (storage is not affected); with a local hostname longer than
127 bytes nothing is counted. Files
have distinct names beginning with `inpaths.`. A write failure is logged
and the running process retries the pending dump. A bucket can span
multiple UTC days during an extended write failure. At shutdown, the
process attempts to write both the pending and active buckets and logs
any buckets it could not publish. Each bucket records
up to 16,384 distinct sites and 65,536 distinct links and logs if either
limit is reached.

Use the same local Path identity configured in the article writer when
previewing a report. The command uses the last 24 hours of dumps by
modification time. Set `-r` to select a different number of days.

```sh
sendinpaths -n -data /srv/pugleaf/data -host news.example.org
sendinpaths -n -data /srv/pugleaf/data -host news.example.org -r 7
```

Preview reads the dump files and writes the report to standard output.
It merges them incrementally and accepts up to 65,536 dumps and 2 GiB
of dump input per report, subject to the limits on distinct sites and links.
Remove older dumps according to your retention policy.
Run it as an account with read access to the dumps. Use the same account
if the collector creates its dumps with private file permissions.
