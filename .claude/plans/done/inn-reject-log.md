# Plan: reject reasons in an INN-style article log

## Context
web-lax1's innfeed shows 169 of 3962 articles rejected by mbox-mo1 (~4%, ~740 bytes each). go-pugleaf's
`-inn-log` (internal/peerstats/innlog.go) writes only innd/innfeed checkpoint counters, and the peer-stats
store holds counts only, so the reason of a reject cannot be seen anywhere. The user approved (2026-11-20,
terminal) adding the reject reason to the INN-format logging.

INN keeps per-article outcomes not in news.notice but in its `news` log, written by ARTlog
(inn/innd/art.c:292): `"%.15s.%03d %c %s %s %s"` = ctime+4 with milliseconds, code char (`-` rejected,
`+` accepted, `j` junk, `c` cancelled), Feedsite, Message-ID, text (the reply, e.g. `437 Unwanted ...`).
Putting such lines into the news.notice-style `-inn-log` would make innreport list them as unknown lines,
so the reject lines go to a separate file in INN's `news` format.

## Design
- New nntp-server flag `-inn-artlog <path>` (default "" = off): INN `news`-format article log, reject lines only.
- One line per incoming feed article answered 437 (IHAVE) or 439 (TAKETHIS), duplicates included
  (INN logs those too), from every reject site in internal/nntp/nntp-cmd-posting.go and the CHECK-less paths:
  `Nov 20 15:17:19.123 - <peer label> <message-id> <code> <reason text>`
  - peer label: peerstats logLabel of the peer name (UnknownPeer when none).
  - text: the reply text sent to the peer, without a leading message-id (TAKETHIS texts carry
    "<id> Rejected (...)" from intakeReply; strip it so the id is not printed twice), single line,
    control characters replaced, capped (e.g. 256 bytes).
  - An invalid or missing message-id prints `(null)` as INN does.
- Implementation in internal/peerstats: the Service owns the file like innLog (O_APPEND, reopen on
  rotation on the checkpoint tick, closed flag, async bounded queue: event methods never block on I/O).
  Reuse innLog where practical (a plain-line writer without the syslog header).
  Collector interface gets one method, e.g. `Article(p PeerRef, messageID string, code int, text string)`;
  Nop and the test fakes implement it. The nntp side calls it through one helper next to peerStatsAdd
  (e.g. a `feedRejected(offer, id, code, size, dup, text)` that counts and logs), so every reject site
  changes the same way.
- Accepted articles are not logged (volume); 436/431/400 deferrals are not rejects and not logged.
- cmd/nntp-server/main.go: flag, Config field, startup log line. A peerstats Service is needed
  when only -inn-artlog is set.

## Waves
### Wave 1
- slice `inn-artlog`: all of the above. Owned files: internal/peerstats/{api.go,collector.go,innlog.go,
  new artlog.go,*_test.go}, internal/nntp/{nntp-peers.go,nntp-cmd-posting.go,nntp-cmd-stream.go,
  nntp-peerstats_test.go, new test file}, internal/feed/sender_peerstats_test.go (fake only),
  cmd/nntp-server/main.go, docs (the doc that describes -inn-log).

## Checks
gofmt -l on touched dirs; go vet ./...; go build ./...; go test -race on the CLAUDE.md package list
(all on test hosts via jobq.sh, never on the workstation).

## Tests
- peerstats: line format byte-exact against the INN format (fixed time), id `(null)`, text sanitising and
  cap, rotation reopen, queue bound, no writes after Stop.
- nntp: IHAVE and TAKETHIS rejects (invalid article, feedCheck refusal, too large, duplicate via TAKETHIS,
  processor reject such as a control message) each produce exactly one Article call with code and text;
  accepted and deferred produce none.

## End-to-end
On a test host: nntp-server with -data ./data-test-inn-artlog -inn-artlog <tmp>/news, a peer row for
127.0.0.1, feed one good article and one control message via TAKETHIS; the file holds one `-` line for
the control message with its reason, none for the good one.

## Progress
- Wave 1: branch inn-reject-log (worktree /claude/trees/go-pugleaf/inn-reject-log, base de8c656): 800252d
  implementation, 554bf31 README (lead), 875762b round-0 fixes, 448b38d council-r1 notes, b83ce7b council-r2 fixes.
- round 0: Haiku 8, Sonnet 9, Luna 8, Astra 8; F2 (invalid TAKETHIS id stripped from text) fixed, same-file
  os.SameFile added, F1 (failed write drops batch) refuted by all four -> README note.
- council r1 (875762b): Sonnet 9, Sol 9, no findings; notes closed in 448b38d.
- council r2 (448b38d): Sonnet 8, Sol 8; one Low test-only (real-clock "Nov" assert) + notes, fixed in b83ce7b.
- Checks green on test hosts .117, .102, .107, .115 (full -race package list). Decision r3/done asked of
  master-pugleaf-0 (2026-11-20).
- Decision (b) done by master-pugleaf-0 (no production finding r0-r2; r2's Low was test-only); lead checked b83ce7b.

## Outcome
- Merged into testing-001 as 65414da (branch inn-reject-log, worktree /claude/trees/go-pugleaf/inn-reject-log),
  version 0.6.20 (0090e04), pushed 2026-11-20.
- Deployed on mbox-mo1 18:39 UTC: pugleaf-nntp with -inn-artlog /home/pugleaf/go-pugleaf/logs/news (flags.conf,
  backup /root/flags.conf.bak-0.6.20), logs/news added to /etc/logrotate.d/pugleaf-nntp (copytruncate).
- Leftover worktree: /claude/trees/go-pugleaf/agent-ae887a7d7d4f5920d (harness, unchanged).
