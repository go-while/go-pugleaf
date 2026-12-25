# Plan: newsgroups created with an empty status (intake drops their articles)

## Context
Found in the admin-bulk-group-settings review (2026-12-09); master-pugleaf-0: data loss, its own next change.
adminCreateNewsgroup (internal/web/web_admin_newsgroups.go ~L53-157) builds models.Newsgroup without Status;
InsertNewsgroup (internal/database/queries.go:153) writes g.Status as given (""), overriding the column default 'y'
(migration 0002). internal/processor/intake.go intakeGroupDecision accepts only y/m/n, so NNTP intake drops every
article for such a group; the admin tab shows "err!". Other callers: preloader (sets status / "y"), rslight ("y"),
nntp-fetcher main.go:1607 (remoteGroup.Status from the provider's list: may be empty if the list had no status).

## Design
1. Admin "Add Newsgroup": a Status select (y posting allowed [default], m moderated, n no posting) like the edit
   form; the handler validates like adminUpdateNewsgroup (y, m, n, j, x, =group) and defaults to "y" when blank.
2. InsertNewsgroup: a blank (after trim) Status is stored as "y" (the column default), so no caller can create a
   group intake drops. Documented in the function comment.
3. Repair of existing rows: none needed. Checked 2026-12-09 read-only: arc1-ca 0 of 145,101 groups, go.pugleaf.net 0 of 54,634 with an empty status.

## Waves
- slice `newsgroup-empty-status` (1+2). Owned: internal/web/web_admin_newsgroups.go (create handler),
  web/templates/admin_newsgroups.html (create form only), internal/database/queries.go (InsertNewsgroup),
  tests (new internal/web/admin_create_status_test.go, internal/database test for InsertNewsgroup).

## Checks
gofmt, vet, build, full go test -race list on a test host. Tests: create via the admin form without status -> "y";
with m -> "m"; invalid -> error, no row; InsertNewsgroup with "" -> "y", with "m" kept; an intake test (or
intakeGroupDecision on the stored row) shows an admin-created group now accepts articles. One fails on the base.

## Outcome (audit 2026-12-22)
Done: fad600de, merged 21725cfd. Nothing left.
