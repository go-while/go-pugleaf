# Plan: bulk settings for selected newsgroups in /admin?tab=newsgroups

## Context
The user (2026-12-09): in /admin?tab=newsgroups, when at least one newsgroup is selected, show actions for the
selected ones: set expiry (expiry days + max articles), set moderation, set max article size.

Today (testing-001 e4d4ef54, 0.6.33): web/templates/admin_newsgroups.html has a bulk form `bulkActionsForm` with
per-row checkboxes `name="newsgroups"` (form="bulkActionsForm"), "Select All", a live "N selected" badge
(updateSelectedCount) and three buttons posting to /admin/newsgroups/bulk-enable, bulk-disable, bulk-delete
(internal/web/web_admin_newsgroups.go: handleBulkNewsgroupAction, adminBulkDeleteNewsgroups;
internal/database/queries.go BulkUpdateNewsgroupActive: one transaction, `name IN (?,...)`). The single-group edit
(adminUpdateNewsgroup) validates expiry_days, max_articles, max_art_size (ints >= 0) and status (y, m, n, j, x or
=group.name) and writes them with UpdateNewsgroupExpiry/MaxArticles/MaxArtSize/Status.

## Design
- UI: a "Settings for selected" block inside the bulk panel, hidden until at least one group is selected (the
  existing updateSelectedCount shows/hides it; without JS it stays visible, the server rejects an empty
  selection). Fields, each optional, blank = leave unchanged:
  - Expiry days (number, min 0; 0 = keep forever, as in the single edit), Max articles (number, min 0; 0 = no limit);
  - Moderation / posting status: select with "(unchanged)", y (posting allowed), m (moderated), n (no posting);
  - Max article size in bytes (number, min 0; 0 = server default).
  One submit button "Apply to selected" posting to /admin/newsgroups/bulk-settings?tab=newsgroups with a confirm
  like the other bulk buttons. Labels and help text explain 0 and blank.
- Handler adminBulkNewsgroupSettings: requireAdminAuth (and the CSRF handling every admin POST already has);
  names from PostFormArray("newsgroups"), trimmed, empty dropped, de-duplicated; none -> error; more than 1000 ->
  error (one page never holds more). Parse each field as the single edit does (int >= 0, sane upper bound:
  no overflow into SQLite, reject > 2^31-1); status only y, m, n. No field set -> error "nothing to change".
  Redirect back with buildNewsgroupAdminRedirectURL (keeps search and page) and a success message naming the
  fields and the number of groups changed.
- DB: one new function, e.g. BulkUpdateNewsgroupSettings(names []string, s NewsgroupBulkSettings) (pointer or
  "set" flags per field), one transaction, one UPDATE ... SET only the given columns ... WHERE name IN (...),
  rollback on every error path, returns rows affected. Unknown names are simply not counted. Use the retry
  helpers of internal/database/sqlite_retry.go where the existing bulk code does (or the same pattern as
  BulkUpdateNewsgroupActive). No change to the single-group edit.
- No migration (the columns exist).

## Waves
### Wave 1
- slice `admin-bulk-group-settings`. Owned files: web/templates/admin_newsgroups.html (bulk panel + its script),
  internal/web/web_admin_newsgroups.go (new handler), internal/web/webserver_core_routes.go (one POST route),
  internal/database/queries.go (new bulk function), possibly internal/web/static/css/admin css for the block,
  tests: a new internal/web/admin_bulk_settings_test.go and internal/database test for the bulk function,
  httpx_test.go route list if it enumerates routes.

## Checks
gofmt -l internal/web internal/database; go vet ./...; go build ./...; full go test -race list of CLAUDE.md, on a
test host only.
Tests: non-admin and anonymous POST rejected (no change in DB); empty selection; nothing to change; each field
alone changes only its column for exactly the selected groups (others untouched); combined fields; status other
than y/m/n rejected; negative, non-numeric and huge numbers rejected; duplicate and unknown names; 1001 names
rejected; redirect keeps search/page; template: the settings block exists inside the bulk form with the four
fields and posts to /admin/newsgroups/bulk-settings. One test must fail on the base (the route does not exist).

## End-to-end
On a test host: build_webserver.sh, scratch -data ./data-test-bulk-settings, non-default port, -webhost 127.0.0.1,
seed groups and an admin (usermgr), log in, POST bulk-settings for two of three groups, check the DB values
(through the admin page HTML or a read-only query) and that the third group is unchanged.

## Outcome (audit 2026-12-22)
Done: defc4971 + 1d3eedf2, merged e335a081. Leftover (tiny): the bulk form refuses more than 1000 names (web_admin_newsgroups.go:579-581) while the page can show 5000; raise the cap to the page size.
