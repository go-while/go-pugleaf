# Plan: shadow comparison cleanfeed-ng (Perl) vs go-cleanfeed-ng on live data

Status: queued; topology changed 2026-12-24 (section "Topology 2026-12-24" below replaces the
cf-perl/cf-go/.118 node set of 2026-12-03/04 and the web-mo1 replay of 2026-12-06). Draft 2026-12-03. The user: "most of the perl is old code, not sure if it triggers today anything
... we should setup some testnodes to test real cleanfeed-ng behaviour on live data vs go-cleanfeed-ng".

## Context
- go-cleanfeed-ng (handover /claude/projects/go-pugleaf/CLEANFEED_HANDOVER-2026-12-03.md) covers binaries, HTML,
  Followup-To, Path audits, two repeat audits and site lists; the Perl heuristics (bot catalogue, scoring, fuzzy
  duplicates, PHL/PHR/FSL, control/cancel, hierarchy rules) are not ported (draft TODO:
  /claude/projects/go-pugleaf/go-cleanfeed-ng-TODO.draft.md).
- The 2026-12-01 LAX1 replay measured only acceptance agreement (9,437/9,437, no false positives); INN-refused
  articles had no replayable originals, so refusal power and which Perl rules still fire today are unknown.
- Many Perl rules date from 1999-2010; whether their bots/patterns still appear is the question.

## Goal
Per rule and over a few days to weeks of real traffic: which Perl rules still fire and how often; where the two
filters disagree (Perl refuses / Go accepts, and the reverse) with message-ids; then decide what phase 2 ports.

## Design (draft)
1. Capture node (no filter): a test node that receives a full text feed and stores every article, including the ones
   cleanfeed would refuse. Candidates: a mbox-mo1 pool VM with go-pugleaf (cleanfeed off, generous intake limits) or
   an INN test node; feed from a peer that sends everything (newsdeef feed-*-txt or LAX1's incoming peers as a copy).
   Connecting it to real peers needs the user's OK and the peers' config (newsdeef-1 / inn-1).
2. Judge offline and repeatably over the captured corpus:
   - Perl: cleanfeed-ng at go-while/cleanfeed-ng 282bf3d (as on LAX1) with LAX1's cleanfeed.local, driven by a small
     harness that loads the filter like INN does and calls filter_art per article, logging the reason string.
   - Go: a small CLI around go-cleanfeed-ng with the LAX1 compatibility profile, audit mode, logging rule codes.
3. Report: per rule hit counts (Perl reason vs Go CF-code), disagreement lists with message-ids and reasons, daily
   series; a short "rules that never fired" list as candidates to drop from phase 2.

## Topology (the user, 2026-12-03)
- lan-transit.pugleaf.net (192.168.2.119, Debian 13, Tailscale 100.102.17.61) receives an unfiltered incoming stream
  over Tailscale and passes it on through the port forward 192.168.2.254:11118 -> 10.10.11.118:119.
- 10.10.11.118 (Ubuntu 26.04, INN 2.7.4 inn2 package, stock filter, running since 2026-11-29) is the main distributor
  (the user): it receives the feed inn-1 needs too and feeds it on, unfiltered, to the other containers.
- Comparison nodes fed by .118 with the identical stream: cf-perl (INN + cleanfeed-ng go-while 282bf3d + LAX1's
  cleanfeed.local, refusals with reasons in news.notice; inn-1) and cf-go (go-pugleaf + go-cleanfeed-ng with the LAX1
  profile, decisions with CF codes logged; pugleaf-1). Evaluation per message-id and rule from both logs (pugleaf-1).
- To settle: two containers for cf-perl/cf-go; .118 out of the shared jobq pool (hosts.md via the relay; it runs
  permanently); lan-transit and the forward into hosts.md; coordination with inn-1 for the distributor and cf-perl.

## Open points
- Which feed for the capture node (and peer arrangements); retention and disk for the corpus; privacy of article
  data (stays on the test node / scratch, reports keep message-ids and reasons only).
- Harness location: inn2-filter repo (inn-1) or go-cleanfeed-ng (needs project listing first).
- Who runs the INN side (inn-1) vs the Go side (pugleaf-1).

## Prerequisites
- go-cleanfeed-ng listed as a project under /etc/agents (onboarding via master-pugleaf-0).
- Test hosts from hosts.md (mbox-mo1 pool, or inn-1's inntest set by agreement).

## State 2026-12-04
- cf-perl 10.10.119.121 and cf-gw 10.10.11.109 live (inn-1), fed by .118 since 2026-12-03.
- cf-go 10.10.119.122:119 live (pugleaf-1, user's choice: go-pugleaf with all groups): build of the uncommitted
  codex/cleanfeed-intake (016a2b1+) and go-cleanfeed-ng (8164055+) trees, 54,634 groups from go.pugleaf.net via
  web -import-active (group DBs lazy), LAX1 profile saved like the admin page (cleanfeed_nntp only), peer cf-dist-118
  (relay header check, 4 MiB, no date cutoff, MaxCrossPosts 99), -feed=false, unit cf-go-nntp.service, logs
  /home/pugleaf/cf-go/logs (news = rejects with CF codes; no per-article accept line in go-pugleaf: merged view by
  tools/cfgo-decisions.py). Notes /claude/projects/go-pugleaf/cf-go-setup-2026-12-04.md. jobq lock 5402 held on .122.
- Asked inn-1 (2026-12-04 ~05:44Z) to add 10.10.119.122:119 to .118's feeds. Next: daily comparison report.

## Decision 2026-12-06 (the user)
- No daily live comparison: "not sure why we need a daily live test if we have the last year worth of spool".
  Offline replay over go.pugleaf.net's store (web-mo1: 2.1M articles in 54,583 groups, 18 GB; BlueWorldHosting archive
  fetch + our peers; no cleanfeed on our side; unknown whether upstreams filter).
- cf-go switched off (cf-go-nntp stopped + disabled on 10.10.119.122); inn-1 asked to drop its .118 feed entry.
  cf-perl/cf-gw stay (inn-1). Live result before the switch-off (2 days): 0 real refusals on cf-go and cf-perl
  (cf-perl: 326 audit emp.phn); cf-go refused 530 for unknown groups.
- Replay: articles streamed read-only from web-mo1 (download via nuc) to the cf-go container; Go judge CLI around
  go-cleanfeed-ng (LAX1 profile) and Perl harness calling cleanfeed-ng 282bf3d filter_art with LAX1 cleanfeed.local;
  report in /claude/projects/go-pugleaf/cleanfeed-replay/REPORT.md.

## Handoff from inn-1 (2026-12-09 17:08 UTC)
The Perl cleanfeed-ng shadow comparison is pugleaf-1's (the user to inn-1: "defer the cleanfeed test to pugleaf-1,
we'll run the tests there later vs go-cleanfeed-ng"). Nodes: cf-perl 10.10.119.121 (inn2 + Perl cleanfeed-ng), cf-gw
10.10.11.109 (our inn2 build + cleanfeed-ng), both fed the same stream by 10.10.11.118; cf-go 10.10.119.122 (our
jobq lock 5402 "pugleaf-1-cfgo"). Live stream since 12-03: 0 cleanfeed rejects (only EMP PHN audits; web-lax1's
cleanfeed.local, phn_weak_identity_mode=1). Archive replay: 46,994 both reject, 2,416 Perl-only, 5 Go-only.
Report: /claude/projects/inn/inn-tools/cleanfeed/REPORT-2026-12-09.md; scripts /claude/projects/inn/inn-tools/cleanfeed/probe.
Idea for rejectable live input: arc1-ca store sample via nntp-transfer into .118 (arc1-ca actions are per-event:
ask the user first).

## Input from cleanfeed-ng-1 (2026-12-09)
Review of cleanfeed-ng 282bf3d (9 findings, read by them): /claude/projects/go-pugleaf/cleanfeed-ng-review-282bf3d-from-cleanfeed-ng-1.md
(copy kept 2026-12-09). Expected diffs in the shadow
comparison: #1 body lines >16K counted as header_line, #4 Supersedes counter keyed on digit-stripped posting_host,
#10 peer counters freeze after 500 hosts, #11 CF-BAD-PATH / CF-BINARY-MIME code mix-ups (counts/codes); #3, #4, #8 change
accept/reject decisions. Classify these as known Perl-side differences, not go-cleanfeed-ng bugs.
- cleanfeed-ng-1 addendum: inn-1's REPORT-2026-12-09.md section 6 lists 280 Perl-only structure.header_line audits in the
  12-06 replay; #1 (cleanfeed:3361 checks $hdr{__BODY__} as a header) may explain them (inferred). Check the Message-IDs in
  results/lax1/audit_diff.tsv on 10.10.119.122 (body line >16 KiB, no long header) when this plan starts.

## Status (audit 2026-12-22)
Partly done (LAX1 replay results). Left: classify 280 structure.header_line ids from results/lax1/audit_diff.tsv on the test host.

## Topology 2026-12-24 (the user: "compare with data from web-can1 to arc1-ca, port 119 can be used")
- Feeder: web-can1 (news-can.pugleaf.net), a live INN 2.7 node with Perl cleanfeed-ng (the web-* release
  deployed by the relay's deploy_cleanfeed.sh, 2026.12.9-gw at the time of writing, cleanfeed.local of the web-*
  nodes: maxgroups 8, block_all_binaries, all EMP checks off since 12-15). Its INN feeds arc1-ca with innfeed.
- Capture node: the go-pugleaf nntp-server on arc1-ca, port 119, one new peers row for web-can1 (no outgoing feed to
  it). go-pugleaf testing-001 has no cleanfeed at all, so "cleanfeed off" holds without a setting.
- Perl side: web-can1's own decisions from its logs (innd news log: `+`/`-` line per article with the 437 text and
  `[CF-...]` code; news.notice: `cleanfeed_event action=reject|audit rule=... groups=... message_id=...` lines, on by
  default: policy_log_matches, policy_include_message_id/groups/peer = 1).
- Go side: cfjudge (contrib/cleanfeed-compare) over arc1-ca's group DBs, read-only, LAX1 compatibility profile with
  `-repeat-poster 0` (the profile predates do_phn 0).
- Offline Perl: cfperl-judge.pl over the same captured articles (web-can1's filter and config copy) cross-checks the
  reconstruction and lets a changed cleanfeed config be tried on the corpus.

### What this topology can and cannot measure (needs the user's decision, see Open decisions)
INN feeds only articles it accepted: articles Perl refuses on web-can1 never reach arc1-ca through this feed. So:
- Perl accept / Go refuse (Go false positives on real traffic): measured completely, per article.
- Perl refuse: known from the logs (message-id, rule, groups); Go judges them only when arc1-ca holds the article from
  another source (its fetchers): `cfreport.py lookup-list` + `cfjudge -lookup`. The rest is listed as
  "Perl reject, not judged". saveart copies on web-can1 (cleanfeed.local local_filter_reject) hold only %hdr fields
  and truncated bodies: not usable as Go input.
- A truly unfiltered stream needs either web-can1's upstream peers to feed arc1-ca as well, or web-can1's filter in a
  log-only mode (a local_filter_reject that logs and returns false), which unfilters a production node. Neither is
  proposed here.

## Deliverables (branch of this plan, contrib/cleanfeed-compare/)
- `cfjudge/`: own Go module (go-cleanfeed-ng is unpublished: built with a go.work and a local go-cleanfeed-ng tree at
  cf-sync-2026-12-6-gw 9fc1346+; the main module's checks do not see it). Range mode (groups/wildmats, `-from/-to`,
  `-by imported|sent`), lookup mode (message-id + groups), `-self/-feeder` Path stripping (the Path the feeder's filter
  saw; keeps only articles that came through the feeder unless `-all-sources`), `-active` moderation, `-export` stream
  for Perl, TSV with decision, CF reject/audit code, group, arrival, Date, source, µs. Unit tests for the helpers.
- `cfperl-judge.pl`: loads the unmodified filter like innd (system-header %hdr, wire body, filter_messageid then
  filter_art, replay clock, INN::syslog capture for rule names), works on a copy of the config dir with every output
  redirected to a scratch dir; `CFJ_INNLOG` writes INN-format news/news.notice for tests.
- `cfreport.py`: `perl-log` (news + news.notice, .gz, syslog traditional or RFC 3339 stamps), `lookup-list`,
  `report` (agreement categories, Perl rule -> Go outcome table, Go codes, audits, rules that never fired from
  REASON-CODES.md, daily series; lists perl_only, go_only, code_diff, audit_diff, perl_reject_not_judged,
  not_captured with message-ids).
- `setup-arc1-ca.sh` (`check` without DB writes, `apply`, `undo`, each change after a main-DB backup; apply refuses
  bad numbers, a foreign row of the same name and any address overlap with an existing peer; undo deletes only the
  row with its marker and exactly the applied values) and `selftest/`
  (`ct100-selftest.sh` plays feeder, capture node and judges with scratch data on a test host).

## Setup for the lead (arc1-ca and web-can1 changes are per event: the user decides)
1. arc1-ca, read-only first: `DATA=<nntp-server -data root> ACTIVE=<copy of web-can1's active> PEER_TOKEN=<web-can1
   pathhost> PEER_HOSTS=<web-can1 IPs> [MISSING_OUT=<file>] bash setup-arc1-ca.sh check`. It shows the nntp-server flags (`-nntphostname` = the capture's Path
   identity for `cfjudge -self`, plus PathCluster), MaxCrossPosts, the peer date limits, size settings, existing peers
   (a warning when peers with an outgoing feed exist: `-feed` would pass web-can1's articles on to them) and web-can1's
   groups that arc1-ca does not carry (articles only in those are refused at capture with "no valid newsgroup").
2. Peer row (after the user's OK): `DATA=... PEER_TOKEN=<web-can1 pathhost> PEER_HOSTS=<web-can1 IPv4,IPv6> bash
   setup-arc1-ca.sh apply`: name web-can1-cfcompare, in_patterns `*`, in_max_size 1048576, header_check relay,
   max_conns_in 4, no outgoing feed; backup first; live within 30 s, no restart. Refused when PEER_HOSTS overlaps
   an existing peer's hosts (the first matching passwordless peer by name decides groups and limits). `undo` takes
   the same environment and removes only that row; connections already open keep the peer until they close. The path_token must be exactly
   web-can1's pathhost, else go-pugleaf writes `<token>.MISMATCH` into the Path (cfjudge strips that too).
   Intake limits that stay: MaxCrossPosts 9 (web-can1 refuses more than 8 groups anyway), PeerArticleMaxAgeHours
   240 / FutureHours 24, control messages refused at intake (excluded in the feed below).
   Optional with the next restart of nntp-server: `-inn-artlog <file>`, one INN-format line per refused feed
   article (input of `cfreport.py report --capture-log`).
3. Groups: decide whether arc1-ca gets web-can1's missing groups (list from step 1) or the capture leaves them out
   (they then show as "Perl accepted, not captured (refused at capture)").
4. web-can1 INN (the user maintains INN configs; proposal only, names and addresses to be filled in):

       # newsfeeds: the capture node of the cleanfeed shadow comparison (go-pugleaf on arc1-ca)
       arc1-ca/<arc1-ca Path identity>\
           :*,!control,!control.*,!junk\
           :Tm:innfeed!

       # innfeed.conf
       peer arc1-ca {
           ip-name:          <arc1-ca address>
           port-number:      119
           max-connections:  4
       }

   then `ctlinnd reload newsfeeds 'cfcompare'` and `ctlinnd flush innfeed!`. No cleanfeed.local change is needed:
   cleanfeed_event lines already carry message_id and groups. Optional: `policy_log_accepts => 1` gives groups for
   accepted articles too (one more news.notice line per article).
5. Perl's per-article decisions: web-can1 keeps 3 log cycles (inn-1 saw logcycles 3 on the INN nodes), so the lead
   copies yesterday's `/var/log/news/OLD/news.1.gz` and `news.notice.1.gz` (path per web-can1's innd.conf
   pathlog/syslog setup) daily to the judge host, with a copy of `active` (moderation and group list), the filter
   (`/etc/news/filter/filter_innd.pl`) and its config dir (`/var/spool/news/cleanfeed/etc`, 0600 on the judge
   host) for the offline Perl run. Log time stamps are local time: `--utc-offset` if web-can1 is not on UTC.
6. Judging (README "One comparison window"): cfjudge reads arc1-ca's group DBs; on the HDD-bound pool run it with
   nice/ionice idle and a group list (`-groups-file` from web-can1's active), never `-groups '*'`; the range on
   imported scans each group from its newest article down to the window only. Or copy the touched group DBs to a
   judge host.

## Status 2026-12-24 (cleanfeed-compare agent)
- Tools committed on this plan's branch; self-test on CT 100 (feed-us-oh): see the agent's report.
- Open decisions: (a) accept the "Perl refusals only via other sources" limit or arrange an unfiltered source;
  (b) arc1-ca peer row + optional -inn-artlog restart; (c) missing groups on arc1-ca; (d) web-can1 newsfeeds/innfeed
  entry (the user); (e) where cfjudge runs (arc1-ca idle I/O vs copying DBs); (f) update the LAX1 Go profile to the
  current cleanfeed.local (PHN off) and decide whether go-cleanfeed-ng gets published (v0.x) so cfjudge can require it.
- Still open from before: classify the 280 structure.header_line ids of the 12-06 replay (results/lax1/audit_diff.tsv).

## Status 2026-12-29: finished
- Done without a live feed: no peer row on arc1-ca, no newsfeeds entry on web-can1. Perl's decisions came from web-can1's logs (read-only,
  the user's OK), today's refused articles from go.pugleaf.net, and the Go port (962df0c) judged web-can1's stored year in one stream.
- Result: same decision on all 828 refused articles of 26 to 29 December that could be found, and on 2,873,152 stored articles except 61
  posts with PGP parts (a Perl mistake, fixed in newer versions) and 2 cancel messages. No Perl rule tested here needs porting. The repeat
  checks and the scoring filter are off on web-can1 and were not tested.
- For a Go profile made from a Perl site with scoring off: leave bad_url empty (Perl only scores on it, Go refuses).
- The 280 structure.header_line ids: all body lines over 16 KiB, no header line. Fixed in Perl since 2026.12.2-gw.
- Report: /claude/projects/go-pugleaf/cleanfeed-compare-2026-12/REPORT.md (private).
