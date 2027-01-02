# Plan: Message-ID whitespace bug + opt-in lax message-ids (-laxmid)

## Context
arc1-ca fetcher (user's run in screen gmane, 2026-11-27) logs `proc.Pool.GetArticle '<id>' err='nntp: invalid command
argument: message-id ...' ... continue!` (internal/nntp/nntp-client-validate.go:29 validMessageIDArg ->
common.ValidMessageID, internal/common/intake.go:62). Two causes seen in 41 errors of the scrollback:
1. Bug: IDs from the server's overview/XHDR data with a leading space (`" <erih4t$1bs$1@sea.gmane.org>"`) are not
   trimmed, so a valid ID is refused and the article is skipped (and progress moves past it: FU-progress-cut).
2. IDs without '@' on news.php.net (old mailing-list gateway articles): `<12799969_70875456>`,
   `<00000003501CE2A1085223638>`, `<20010303112347.31041.>` (php.mirrors, php.install, php.g, ...). RFC 3977 allows them
   on the NNTP layer (message-id = "<" 1*248(A-NOTGT) ">", A-NOTGT = %x21-3D / %x3F-7E), RFC 5536 (msg-id with '@')
   does not. go-pugleaf validates RFC 5536 everywhere (like INN's default without laxmid).
User decisions (2026-11-27): fix 1; for 2 an opt-in lax mode like INN's `laxmid`, default strict.

## Design
- A: trim surrounding whitespace (SP/HT) of message-ids parsed from XHDR/XOVER/OVER responses (find the parser(s) in
  internal/nntp client code and the fetcher's use in internal/processor proc_DLArt.go); do not alter other fields. Test:
  an XHDR/OVER line with " <id@host>" fetches the article.
- B: `common.SetLaxMessageID(bool)` / a package-level atomic set once at program start by `-laxmid` (default false).
  ValidMessageID: strict as today unless lax, then RFC 3977 syntax: starts with '<', ends with '>', 3..250 octets,
  inner octets %x21-7E except '>' (no '@' needed). Everything that calls ValidMessageID follows (client argument checks,
  intake/header checks, server command parsing for ARTICLE/HEAD/BODY/STAT <id>, IHAVE/CHECK/TAKETHIS). Find callers that
  do their own '@' checks and route them through ValidMessageID or document why not.
- Flags: nntp-fetcher `-laxmid`, nntp-server `-laxmid` (and mbox-importer `-laxmid` if it is one line; otherwise later).
  Log once at start when lax is on. README/help rows.
- Out of scope: changing the default; re-fetching skipped articles (the admin uses -download-start-date).

## Waves
### Wave 1
- slice `laxmid`: owned internal/common/intake.go (+ new laxmid test), internal/nntp/nntp-client-validate.go and the
  XHDR/OVER parser file(s), internal/processor/proc_DLArt.go only for the trim if needed, cmd/nntp-fetcher/main.go,
  cmd/nntp-server/main.go (flags), cmd/mbox-importer/main.go optional, docs (README rows), tests.

## Checks (test hosts only, guard G1)
gofmt -l; go vet ./...; go build ./...; go test -race ./internal/common/... ./internal/nntp/... ./internal/processor/...
./cmd/nntp-fetcher/... ./cmd/nntp-server/...; PUGLEAF_KNOWN_BUGS=1 go test ./internal/nntp/ ./cmd/nntp-server/ lists only
the known markers. Tests: strict default unchanged (an id without '@' still refused everywhere); with lax: client ARTICLE
<id-without-@> is sent, intake stores it, server ARTICLE <id-without-@> finds it; '>' inside, control chars, >250 octets
still refused; whitespace trim test fails on the base.

## End-to-end
Test VM with nntp-testkit fake provider holding an article with Message-ID <12345_67890> and one whose XHDR value has a
leading space: fetcher without -laxmid stores only the second; with -laxmid both; nntp-server -laxmid serves ARTICLE
<12345_67890>.

Review council applies (intake, NNTP client and server commands).

## Outcome (2026-11-27)
- Worktree /claude/trees/go-pugleaf/agent-a2d52c93adc51db7e, branch worktree-agent-a2d52c93adc51db7e: c0f3d43 (trim),
  6087aaf (-laxmid), 31eafb7 (vet fix), d329849 (round-0 fixes H1 POST strict, H2 defer lax-only ids in a strict process,
  H3 per-article 501 for lax-only ids, README). Merged into testing-001.
- Review: round 0 Haiku 6 / Sonnet 9 / Luna 9->4 / Astra 9->7 (cross-check on H1-H3); council r1 Sol 9, Sonnet 8.5, no
  findings; accepted by the user. Reports: /claude/projects/go-pugleaf/council-laxmid-2026-11-27/.
- Issue list (low): 501 refusals of lax ids not counted as Rejected in peer stats (sender.go record()); IHAVE comment
  "nothing was written but the command" inaccurate for a post-article 501; analyze GetCachedMessageIDs reads untrimmed
  ids (no caller); process-global lax switch vs future t.Parallel tests; mbox-importer has no -laxmid.
