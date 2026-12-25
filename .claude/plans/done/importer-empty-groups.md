# Plan: mbox-importer creates no group for a rejected article; cleanup of the empty ones

## Context
arc1-ca (2026-11-22): 410 of 50,737 groups are empty, all created by the running mbox-importer for articles that
ProcessArticle then rejected (import logs: 547,741 "control messages not accepted", 3,488 "invalid header block",
1,464 "missing mandatory header", 965 "invalid date", 132 "article contains NUL", 3 "too many newsgroups").
Examples: comp.sys.cbm.ctl (B-News cancel groups, 303 *.ctl), comp.grapFrom / bFrom (truncated archive articles
where the next message's "From " line was glued onto the Newsgroups header; mixed case passes the lenient group
name check), rec.boats.sailing (only a newgroup control so far), alt.binaries.* (only cancels so far). The web
hierarchy page sorts by activity, so they show at the top of e.g. /hierarchy-groups/comp.
Cause: cmd/mbox-importer/import.go processorInput.Handle calls s.ensure(group) (EnsureNewsgroup) and
GetGroupDB(group) before the article is built and before ProcessArticle's bulk checks
(internal/processor/threading.go: NUL, header block, Message-ID, control, Newsgroups/crosspost limit,
Subject/From, date, future date). The user approved fix + cleanup (terminal, 2026-11-22).

## Design
1. Processor: move the article-only bulk checks of ProcessArticle (the bulkmode block plus the Subject/From and
   bulk date checks: everything that depends on the article alone, not on a group or history) into one function,
   and export a side-effect-free precheck for bulk callers, e.g.
   `func (proc *Processor) CheckBulkArticle(article *models.Article) error` returning the same
   ErrIntakeRejected-wrapped reasons. ProcessArticle keeps calling the shared checks (behaviour, reasons, logs,
   rememberBulkReject/setCaseDupes unchanged). The precheck must not touch history, MsgIdCache, the capture
   limiter or any DB; if a check needs DB config (MaxCrossPosts), read it the same way.
2. Importer (processorInput.Handle): build the article first, run CheckBulkArticle; on rejection return
   errRejected WITHOUT ensure/GetGroupDB (so no group and no group DB file is created) and keep the existing
   rejected counter/log line. Only then ensure(group), the per-group message-id lookup, ProcessArticle.
   ProcessArticle still runs its own checks (rememberBulkReject stays its job). Keep the cheap "already present"
   lookup semantics: an article already present in the group still counts as present (now after the precheck; say
   in the report if the order change alters counts, e.g. a present article that would fail the precheck).
3. Control messages: since they are ~99% of the rejects, the importer may skip them before building (a skip
   reason "control" in the counters, from the head lines, same rule as bulkControlHeader incl. what it treats as
   a control header). Only if it uses the processor's rule (export or share it), not a second copy.
4. Cleanup mode: `mbox-importer -drop-empty-groups FILE` (honours -dry-run; runs instead of an import): FILE has
   one group name per line. For each: skip (and report) unless the newsgroups row exists with message_count 0
   (or NULL) AND its group DB has no articles (open read-only only if the file exists; a missing file counts as
   empty). Then delete in one go: set active=0 and BulkDeleteNewsgroups(names) (same dependent rows as the web
   admin), then remove the group DB files (<db>.db, -wal, -shm) and the md5 directory if it became empty.
   Print a summary (deleted, skipped with reason). Never touches a group with articles. Must not run while
   another importer uses the same -data (say so in -h; the tracking DB lock or a pid check if one exists).

## Waves
### Wave 1
- slice `importer-empty-groups`: all of the above. Owned files: internal/processor/threading.go (+ a new
  internal/processor file for the shared checks if cleaner), internal/processor/*_test.go (new tests),
  cmd/mbox-importer/{import.go,article.go,main.go, a new file for the cleanup mode, *_test.go},
  cmd/mbox-importer/README.md (if it exists; document the flag and the order change).

## Checks
gofmt -l touched dirs; go vet ./...; go build ./...; go test -race ./internal/processor/... ./cmd/mbox-importer/...
then the full CLAUDE.md package list (test hosts via jobq.sh only).

## Tests
- Importer: a rejected article (control message, invalid header block, missing Subject, bad date, NUL) in a new
  group creates no newsgroups row and no group DB file; a good article still creates its group; a crosspost
  input-group rule unchanged; counters (rejected/skipped/stored/present) as documented.
- Processor: CheckBulkArticle returns the same reasons as ProcessArticle for each reject case and nil for a good
  article; ProcessArticle results unchanged (existing tests stay green).
- Cleanup: dry-run changes nothing; apply deletes only empty groups from the list (row + dependent rows + files),
  skips a group with articles, a missing row, an active non-empty group; missing DB file handled.

## End-to-end
On a test host with -data ./data-test-importer-empty: import a small mbox with one control message for a new
group, one truncated "From"-glued article, and good articles; no empty groups afterwards. Then create an empty
group the old way (e.g. a group row with no articles) and drop it with -drop-empty-groups (dry-run first).

## Deploy (lead, after council; user approved fix + cleanup)
arc1-ca: stop screen pugleaf-import cleanly, build/install 0.6.21 per the deploy notes, build the drop list =
empty groups (message_count 0) whose names appear as rejected group= in logs/import-*.log, run
-drop-empty-groups with -dry-run, then for real, restart run-import.sh in the screen. mbox-mo1 gets the version
too (no cleanup there unless its empty groups are importer leftovers).

## Progress
- Branch importer-empty-groups (worktree /claude/trees/go-pugleaf/importer-empty-groups, base e41a4e1): bf68b3b
  implementation, ba00d93 round-0 fixes, 3772ce9 council-r1 notes.
- round 0: Haiku 8 (7 after cross-check), Sonnet 8, Luna 7 (6), Astra 8. Fixed: refuse on any unfinished run
  (-force-stale-runs), restore prior active on failed chunk, per-chunk verify + file-only re-run cleanup, explicit
  -data. Refuted 2:2: history hiding for stored-but-now-refused articles (README note only).
- council r1 (ba00d93): Sonnet 8, Sol 9, no findings; notes closed in 3772ce9 (tests, dry-run precheck).
- council r2 (3772ce9): Sonnet 9, Sol 9, no findings.
- Checks green on test hosts .114, .101 (full -race list); new tests -count=10. Decision asked of master-pugleaf-0.
- arc1-ca drop list prepared: /tank0/go-pugleaf/tmp/dropgroups/drop-list.txt (410 = all empty groups, all seen as
  rejected targets in logs/import-*.log); only the running run 8 is unfinished in the tracking DB.
- Decision (b) done by master-pugleaf-0 (2026-11-22 04:07).

## Outcome
- Merged into testing-001 as 677de14, version 0.6.21 (7a37a24), pushed 2026-11-22; no GitHub release.
- arc1-ca: import stopped clean 04:13 UTC (run 8 finished), 0.6.21 installed (*.prev-0.6.20), web/nntp stopped
  for the drop. Backup /tank0/go-pugleaf/tmp/dropgroups/backup-20261122 (pugleaf.sq3, group-dirs.tar of the 410,
  group-dirs-2.tar of rec.gardens.ctl), kept until the user says otherwise. Dry run listed=410 empty=410 skipped=0;
  drop deleted=410, 0 errors; rec.gardens.ctl (created by the old run after the list) dropped the same way.
  50375 groups, 0 empty. web/nntp up, import restarted 04:15 in screen pugleaf-import.
- mbox-mo1 on 0.6.21.
- Public pages on arc1-ca are served from the nginx cache (proxy_cache_valid 1h/1d), so old lists can show for up
  to a day.
- Leftover: the summary field files-removed counts only file-only cleanups (normal deletes remove the files too);
  label is misleading -> issues.md.
- Worktree /claude/trees/go-pugleaf/importer-empty-groups; harness worktree agent-ab4bcf71fd88de375 unchanged.
