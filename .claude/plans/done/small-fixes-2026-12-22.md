# Plan: tiny and small open issues + web theme "386" (2026-12-22)

## Context
The user, 2026-12-22, after the audit (issues.md "Status (audit 2026-12-22)"): "go ahead with them. the theme 386
next to the actual". Scope: the tiny and small open issues, plus the 386 theme as an extra theme next to the
existing ones (bootstrap, rocksolid). Not in scope: history v3, group search cache, the medium/large issues,
history-v3 notes (they belong to the v3 landing), review-1215 #5/#6 (cosmetic, "none").

## Task (rules Rev 4.37, large tasks)
- Owner pugleaf-1. Deliverable: each slice on its own branch with a test that fails on the base, reviewed (one
  Astra 6.3 high run per slice, at most two rounds), merged into testing-001, released as the next 0.6.x and
  deployed on go.pugleaf.net (arc1-ca stays off by the user's order).
- Stop: all slices merged and deployed, or a finding the user must decide.
- Budget: 6 hours wall clock; checkpoint at 3 hours with a report to the user.
- Base: testing-001 81db0738. Implementers: pugleaf-implementer, Opus high, one worktree each.
  Checks on the test hosts only (G1), through jobq.sh.

## Slices (disjoint files; expected size in changed lines incl. test)
1. `xhdr-cap` (~25): internal/nntp/nntp-client-commands.go XHdr reads with readMultilineResponseMax("xhdr",
   end-start+1) like XOver; test in internal/nntp: a server sending more rows than the range is cut off.
2. `standby-ack` (~40), issues.md 11: internal/feed/sender_conn.go readResult: on errChan, first take a reply
   already queued on respChan (non-blocking) and pair it, only then return the error; test: 239 for A queued, then
   EOF, A is Done and only B is deferred.
3. `transfer-start` (~60), issues.md 10 and review-1215 #3: cmd/nntp-transfer: wait until BootConnWorkers has
   filled the check queues before the first batch; a job that finds no worker fails the run with a non-zero exit;
   skip overview-only rows (BodyMissing) in the transfer instead of sending a blank body. Tests in cmd/nntp-transfer.
4. `date-bst` (~20): internal/processor/proc-utils.go gmtOffsetRe takes every zone abbreviation followed by a
   numeric offset, the numeric offset wins; date_parse_test.go:60 expects the corrected time.
5. `msgid-sweep` (~25): internal/history MsgIdItemCache sweep: recheck Response and CachedEntryExpires under
   item.Mux while holding the shard lock, skip items no longer expired; test with a claim between read and delete.
6. `mbox-misc` (~120), cmd/mbox-importer + .github/workflows/release.yml: (a) commit barrier with -parallel: a
   per-input pending counter (ProcessArticle +1, settle -1) that endInput waits on; (b) the -drop-empty-groups
   summary label `files-removed` renamed to `file-only-removed` (README and tests); (c) Windows build: process
   group and kill plus the PID probe into disc_unix.go / disc_windows.go (Process.Kill, probe unknown), drop the
   GOOS != windows guard for mbox-importer in release.yml. One commit per part.
7. `web-386` (~250): internal/web/static/theme-386.css (own CSS from the palette and idea in issues.md: #000084
   background, #bbbbbb panels, hard black shadows, CGA colours, blinking cursor honoring prefers-reduced-motion),
   the "386" option in the picker of web/templates/base.html and base_chat.html and theme-init.js; monospace font
   stack only (no bundled font until the Fixedsys Excelsior licence is checked); plus the admin bulk form cap
   (internal/web/web_admin_newsgroups.go:579-581) raised to the largest admin page size. Tests: the template test
   that lists theme options, and the bulk cap.
8. `analyze-label` (~10), review-1215 #4: internal/processor/analyze.go labels the GROUP count as the server's
   estimate in the report.

## Checks (test hosts only)
gofmt -l on touched dirs; go vet ./...; go build ./...; go test -race for the touched packages; a new test fails
on 81db0738 and passes on the head. Final: the full CLAUDE.md -race list once on the merged tree.

## Order after the wave
Lead reads each report, checks the diff, one Astra 6.3 high review per slice, fixes, merge each into testing-001,
full suite once, final gate, bump, push, deploy go.pugleaf.net, update issues.md.

## Outcome (2026-12-22)
Merged into testing-001 as 0ab67df0, released as 0.6.50 (b3a38983), deployed on go.pugleaf.net. Slices 1, 2, 3, 5, 6 (b, c), 7, 8 done; 4 (date-bst) dropped after review (interior comment regression), 3 without the overview-only skip, 6a left open; see issues.md 12/13. Reviews: one Astra 6.3 high per slice in reviews/small-fixes-2026-12-22/, r2 for msgid-sweep, mbox-misc, transfer-start. Full suite 34/34 on 8b50226d, LockLive proof on 4e630fae. Worktrees /claude/trees/go-pugleaf/wf_15090c80-aa2-1..8, plan-small-fixes.
