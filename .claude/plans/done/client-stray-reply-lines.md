# Plan: client-stray-reply-lines (close a backend connection that still holds unread reply bytes)

## Context
Cross-project finding from nc-cc-1 (NewsCache PR #381, public), 2026-11-14: an NNTP client that keeps a
connection after a reply with the wrong shape reads the leftover lines as the next reply, and every later
reply on that connection is shifted by one.

go-pugleaf (read-only check, 2026-11-14, pugleaf-1): the Pool wrappers in `internal/nntp/nntp-backend-pool.go`
close the connection after almost every error, but put it back after replies they treat as healthy:
- `Pool.GetArticle`: 430 / 451 (`ErrArticleNotFound`, `ErrArticleRemoved`);
- `Pool.SelectGroup`: 411;
- `Pool.XOver`, `streamXHdr`: 423 (`ErrNoArticlesInRange`).
If the server sends lines after such a status line (corpus case `article-430-block`, and the same shape for
411/423), they stay in `TextConn.R` and the next command on that pooled connection reads them. Main callers:
nntp-fetcher (`Pool.GetArticle` in bulk download, `Pool.SelectGroup`), processor `proc_DLArt.go`,
`proc_ImportOV.go`, `analyze.go`. Over-long status lines already fail through the `maxLine` cap and close.
`StatArticle`, `GetHead`, `GetBody`, `ListGroup` have no callers outside tests today.

## Design
- In `Pool.Put`, under `conn.mux`: if `conn.TextConn != nil && conn.TextConn.R.Buffered() > 0`, set
  forceClose (log once with `[NNTP-POOL]`, backend host and byte count). On a COMPRESS connection `R` reads
  inflated bytes, so a trailing deflate flush does not count (same rule as `nntp-client-compress.go:160`).
- Optional, same slice: in the 430/451/411/423 branches, close instead of Put when `R.Buffered() > 0`
  right after the status line (catches it before Put; Put stays the backstop).
- Limit: bytes still on the wire when Put runs are not seen; the reply corpus sends them in one write.

## Waves
### Wave 1
- slice `pool-put-buffered`: the Put check + optional branch checks; owned files
  `internal/nntp/nntp-backend-pool.go`, new `internal/nntp/nntp-client-stray-reply_test.go`; `go.mod`/`go.sum`
  bump nntp-testkit v0.12.0 -> v0.14.1 (ReplyCorpus, Faults.OverrideTimes; v0.14.1: client refuses lines over 64 KiB (Conn.MaxLine), fakeserver raw lines capped at 64 KiB, BlockTime on block reads; check the changelog for API
  changes the existing tests use).
  Test: for each corpus case on the pool paths (article-430-block, group/411 and over/423 shapes if the corpus
  has them, else local fake replies), first reply overridden once, then the next command through the same pool
  gets the right reply.

## Checks
CLAUDE.md list, on the test hosts only (guard G1: nothing builds or runs on this machine); waits for the
shared job queue.

## End-to-end
None needed beyond the test (no binary behaviour change except closing a desynced connection).

## Outcome (2026-11-17)
- Branch stray-reply (worktree /tank0/claude/trees/go-pugleaf/stray-reply), commits 63562b3..e488b71, merged into
  testing-001 (not pushed). nntp-testkit v0.12.0 -> v0.14.1.
- Pool.Put closes a connection whose textproto reader or deflate layer still holds unread bytes; log line once a
  minute with a running count. Tests: 430/411/423 blocks (XOVER, XHDR), clean replies keep the connection, the 430
  block on COMPRESS, direct count test, deterministic Put test. New network tests fail on b910d08, pass on the head;
  full CLAUDE.md check list green on the test hosts with kit v0.14.1.
- Round 0: Haiku 8, Sonnet 8 (XHDR test range; inflated-but-unread octets) - fixed. Council r1: claude-sonnet 9,
  gpt-6.1-sol 9.5; r2: claude-sonnet 9, gpt-6.1-sol 9.5; gpt-6-luna#max (user's request) 9.5. No findings in r1/r2.
  Merge decided by master-pugleaf-0 (nits never start another round).
- Known limit: stray bytes still on the wire, or not inflated yet, when Put runs are not seen.
