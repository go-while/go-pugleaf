# Plan: copy/xref mode (keep the source's original Xref, send it on with nntp-transfer)

## Context
An INN operator (via inn-1, ask inn1-xref-1) wants to repack a CNFS spool (~343M history, much spam): fetch
the old INN spool into pugleaf, drop spam there, feed the rest into a fresh INN with `xrefslave: true`, which
takes article numbers from each article's Xref and refuses articles without one. Today pugleaf strips the
received Xref at intake (internal/processor/intake.go:295-298, threading.go:255, :320-327) and drops it on
relay (internal/common/relay_headers.go:209-210; ReconstructHeaders skips it via common/headers.go:41
IgnoreHeadersMap). Answer file: /claude/projects/go-pugleaf/reviews/inn1-xref-1/README.md.

Design by the user (2026-12-19): a copy/xref mode that can only be switched on for a fresh DB, so nobody
can switch an active DB into it; pugleaf keeps its own article numbering (intake pipeline unchanged); the
original Xref is kept in the stored header block (headers_json).

## Design
- Main DB config key `CopyXrefMode` ("true"/absent), a hard bit:
  - set only when the main DB has 0 newsgroups or every newsgroup is empty (user 2026-12-19; check the
    main DB counters, e.g. no newsgroup with message_count > 0 or last_article > 0, no group DB opens); never cleared by any code path (no off switch).
  - set from the web admin settings page (operator settings go to DB + admin, no new CLI flag): a checkbox
    shown enabled only while that holds; once set it is shown read-only as "on (permanent)". The
    handler re-checks it server-side inside the same request (refuse otherwise).
  - every tool reads it once at start (processor construction / nntp-transfer start) and logs it when on.
    Changing it needs a restart of running tools; document that.
- Intake (processor): when the bit is on, do not strip Xref in the three stored-header sites; the whole
  original `Xref:` line (with continuations) stays as received. Everything else (numbering, history, Path)
  is unchanged. Crossposts: the source's Xref already lists every group, so the article stored once
  through crosspost reuse carries all numbers.
- Serving: out of scope (user 2026-12-19: this mode is not for serving, only to export and reimport into
  INN). Do not touch or test the reader path.
- nntp-transfer: when the bit is on, the relayed headers keep the stored Xref unchanged (both the verbatim
  relay path in relay_headers.go and the ReconstructHeaders fallback), and articles with hide > 0 are not
  sent (spam removed in pugleaf by hiding). Articles without a stored Xref are sent as before (INN logs and
  refuses them; count them in the transfer summary). Peer feeds of nntp-server are NOT changed.
- Docs: a short section in docs/ (e.g. docs/copy-xref-mode.md) with the INN xrefslave use case.

## Waves
### Wave 1 (one slice)
- slice `copy-xref`: everything above. Owned files: internal/database/db_config.go (helpers
  IsCopyXrefMode / EnableCopyXrefMode with the 0-group check), internal/processor/intake.go,
  internal/processor/threading.go, internal/processor/processor.go (read the bit at start),
  internal/common/relay_headers.go, internal/common/headers.go (only if the fallback needs a keep option),
  cmd/nntp-transfer/*.go, internal/web/web_adminPage.go, web/templates/admin_settings.html,
  docs/copy-xref-mode.md (new), tests next to the touched code.
  Keep the change small: a bool passed down, no new subsystem.

## Checks
gofmt -l on touched dirs; go vet ./...; go build ./...; go test -race on internal/database, internal/processor,
internal/common, internal/web, cmd/nntp-transfer, internal/nntp, cmd/nntp-server. Only on test hosts (G1).
Tests that must exist: enable refused with >= 1 group and accepted with 0; bit never cleared by a second
call; intake keeps the original Xref with the bit on and strips it with the bit off; relay keeps Xref with
the bit on (both paths) and drops it with it off; transfer skips hide > 0 with the bit on.

## End-to-end
On a test host with `-data ./data-test-copyxref`: enable the bit on the fresh DB, fetch or import a few
articles carrying `Xref: srchost a.b:12 c.d:34`, run nntp-transfer -dry-run (or against a scratch
nntp-server on a non-default port) and confirm the outgoing header block holds that Xref line unchanged.

## Outcome
Merged into testing-001 as ac663e86 (branch worktree-agent-ab39634e1cd8ab7ae, worktree /claude/trees/go-pugleaf/agent-ab39634e1cd8ab7ae, commits a693a8ad..60132665 + route ceb32813), version 0.6.46 (6478cc74), pushed and deployed on arc1-ca and web-mo1 2026-12-19. Review: Astra 6.3 high r1 3 findings, r2 3 findings, all fixed; lead check of r2 fixes and the lookup memo. E2E on 10.10.30.117 passed. Records: /claude/projects/go-pugleaf/reviews/copy-xref-mode/. Pre-existing transfer startup race: issues.md 10.
