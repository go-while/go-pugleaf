# Plan: web small fixes (create-user checkboxes, default search, post queue drain)

> 2026-11-23: the user assigned these fixes to Codex. Do not run this plan; it stays as reference for reviewing Codex's changes.

## Context
Codex review 2026-11-23, triage reports/codex-review-2026-11-23-triage.md (#7, #8, #9), confirmed by reading at 02f2a29.
- #7: adminCreateUser (internal/web/web_admin_userfuncs.go:47-56) compares verified/disabled/no_posting with
  "on"; the create form (web/templates/admin_users.html:318,328,338) sends value="1". A user the admin marks
  Disabled or No Posting is created able to log in and post. The edit handler (:165-173) compares "1" and is fine.
- #8: web_searchPage.go:93 `case "all":` is empty (no fallthrough in Go), and "all" is the default searchType
  (:28), so a default search shows "No results found".
- #9: PostQueue.Stop (internal/processor/PostQueue.go:36-47) only closes stopCh; cmd/web/main.go:425-435 then
  closes proc and the DB. Posts already acknowledged and still in the channel (cap 100) can be lost.
  Not covered by small-fixes-postrun D1 (that was cmd/post-queue).

## Design
- #7: compare `!= ""` (or "1") in adminCreateUser; a handler test that posts the template's real values.
  Separate small commit (auth/policy).
- #8: `case "all", "groups":` sharing the groups branch (the two branches are identical copies today).
- #9: worker gets a done channel; Stop closes stopCh, the worker drains the channel non-blocking, persists,
  then closes done; Stop waits on done. Shutdown order stays: server.Shutdown, Stop (drain+join), proc.Close,
  teardownDB.

## Waves
### Wave 1
- slice `web-admin-create`: owned internal/web/web_admin_userfuncs.go + test.
- slice `web-search-postqueue`: owned internal/web/web_searchPage.go, internal/processor/PostQueue.go,
  cmd/web/main.go + tests (search "all" finds a group; queued posts persisted after Stop).

## Checks
CLAUDE.md checks on a test host via jobq.sh.

## End-to-end
Test VM with `-data ./data-test-web-small-fixes`: create a disabled user via the form -> login refused;
`/search?q=<existing group>` finds it.

Review council applies to #7 (admin pages); #8/#9 one reviewer + tests.

## Outcome (2026-11-29)

Implemented by Codex as part of 6334167 (on v0.6.21), ported onto testing-001 05747ad and split by plan
(branch worktree-agent-a0b7d6c177bd3814a, worktree /claude/trees/go-pugleaf/agent-a0b7d6c177bd3814a), round-0 and
council fixes on top; merged into testing-001 as 5b7b8c9. User decisions 2026-11-29: empty XHDR windows do not
advance progress; bad XHDR records are skipped; fetch retries never park (per provider, retried each run); intake
rejects are not retried; history writer errors stay non-fatal; -trim keeps refs of groups without a readable DB
file; unparseable mbox tails stay failed. Reviews: /claude/projects/go-pugleaf/council-codexport-2026-11-29/
(round 0 Haiku 6, Sonnet 8, Luna 7, Astra 8; council r1 Sonnet 8, Sol 7; council r2 Sol 9, Sonnet 9). Not
deployed yet.
