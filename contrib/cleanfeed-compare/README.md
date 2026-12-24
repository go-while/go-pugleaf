# cleanfeed-compare: Perl cleanfeed-ng vs go-cleanfeed-ng on a captured feed

Tools of plan `.claude/plans/queued/cleanfeed-shadow-compare.md`. Topology (2026-12-24): the INN
node web-can1 (news-can.pugleaf.net, Perl cleanfeed-ng) feeds the go-pugleaf nntp-server on
arc1-ca port 119 (the capture node, no cleanfeed in go-pugleaf). Perl's decisions come from
web-can1's logs; go-cleanfeed-ng judges the captured articles offline. Nothing here runs on a
live INN; the judges open the go-pugleaf databases read-only.

| File | What |
|---|---|
| `cfjudge/` | Go CLI around go-cleanfeed-ng: judge (or `-export` for Perl) the articles of a data root by group + date range, or by message-id (`-lookup`) |
| `cfperl-judge.pl` | loads cleanfeed-ng's `filter_innd.pl` like innd and calls `filter_art` per article of an `-export` stream |
| `cfreport.py` | `perl-log` (INN news + news.notice -> Perl decisions), `lookup-list`, `report` (per-rule counts, disagreement lists with message-ids, daily series) |
| `setup-arc1-ca.sh` | `check` / `apply` / `undo` of the capture peer on the go-pugleaf side (apply refuses address overlaps and foreign rows; undo removes only its own row) |
| `selftest/` | `ct100-selftest.sh`: the whole chain on a test host with scratch data |

## Build cfjudge (test or judge host only, never nuc)

go-cleanfeed-ng is not published: build in workspace mode with a local tree at
`cf-sync-2026-12-6-gw` (9fc1346) or later (it needs `Article.Control`):

    cd contrib/cleanfeed-compare/cfjudge
    go work init . /path/to/go-cleanfeed-ng      # go.work is git-ignored
    go test -race ./... && go build -o cfjudge .

## The Go policy

`-profile` takes the admin-page profile format `{"Policy": <cleanfeed.Config>, "Lists": {...}}`,
e.g. the private LAX1 compatibility profile (`/claude/projects/go-pugleaf/web-lax1-cleanfeed-profile-compat.json`,
mode 0600, never in a commit). It predates 2026-12-15: the web-* nodes' cleanfeed.local has
`do_phn => 0` since then, so pass `-repeat-poster 0` (and keep `RepeatBody` 0) until the profile
is updated.

## One comparison window (all runs read-only)

    # 1. Perl decisions from web-can1's logs (news: + and - lines; news.notice: cleanfeed_event)
    python3 -I cfreport.py perl-log --news news news.1.gz --notice news.notice news.notice.1.gz -o perl.tsv
    # 2. the captured stream: what reached the capture node through web-can1
    cfjudge -data $DATA -self <capture Path identity> -feeder <web-can1 Path identity> \
        -profile lax1.json -repeat-poster 0 -active web-can1.active \
        -groups-file web-can1.groups -from 2026-12-25 -to 2026-12-26 -out go-range.tsv
    # 3. Perl refusals never reach the capture node through web-can1 (INN feeds only what it
    #    accepted): judge those the capture node got from another source (fetchers)
    python3 -I cfreport.py lookup-list --perl perl.tsv -o lookup.tsv
    cfjudge <same flags> -lookup lookup.tsv -out go-lookup.tsv
    # 4. optional: copies the capture node had before web-can1 offered them (435 at capture)
    cfjudge <same flags> -all-sources -by sent -from 2026-12-24 -to 2026-12-27 -out go-sent.tsv
    # 5. report
    python3 -I cfreport.py report --perl perl.tsv --go go-range.tsv go-lookup.tsv go-sent.tsv \
        --capture-log capture-artlog --codes cleanfeed-ng/docs/REASON-CODES.md --out report-2026-12-25

Memory: cfjudge streams the articles (one in memory at a time) and keeps one md5 key per distinct
message-id it reads in the window (judged or skipped as not via the feeder) for the crosspost
dedup, about 50 bytes each (1 M message-ids ~ 50 MB per run).
setup-arc1-ca.sh's address-overlap check resolves host names in existing peers once, when it
runs (a DNS snapshot); nntp-server resolves them again later, so re-run `check` with PEER_HOSTS
after DNS changes.
cfperl-judge.pl wants a new or empty scratch dir (not a link) and runs the filter with the
caller's permissions: run it as an unprivileged user.

Cross-check of the reconstruction (Perl over the captured articles must repeat web-can1's verdicts,
apart from state-dependent rules):

    cfjudge <range flags> -export - | perl cfperl-judge.pl filter_innd.pl <web-can1 config dir copy> <scratch> web-can1.active > perl-capture.tsv

`report` writes `report.md` and the lists `perl_only.tsv`, `go_only.tsv`, `code_diff.tsv`,
`audit_diff.tsv`, `perl_reject_not_judged.tsv` and `not_captured.tsv` (message-ids, groups, both
decisions, reasons). Article texts stay on the judge host; reports keep message-ids and reasons.
