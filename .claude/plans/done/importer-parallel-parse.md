# Plan: mbox-importer parallel parsing within one input (`-workers N`)

## Context

The user (2026-11-29): "stop the gmane importer and add the parallel parsing". On arc1-ca the gmane
`.tar.gz` import runs at about 255 articles/s; `gmane.comp.tar.gz` (181.5 GiB) would take about 4 days.
A CPU profile (mbox-mo1 VM 10.10.30.109, 2 vCPU, 100,790 gmane articles, 2026-11-29) shows the import
of one input is bound by ONE goroutine: the reader loop reads, parses, checks and submits every article
(`readTarSpool -> readMember -> readArticleFile -> handleMessage -> handleLines -> sink.Handle`); the
batch writer is idle half the time and the block profile shows no reader/writer waiting. `-parallel`
only splits work across inputs. CPU split of the reader path: header checks, rewriteHead, targetGroup,
buildArticle (`nntp.ParseLegacyArticleLines`), `CheckBulkArticle` (regexp, ToLower,
CheckHeaderBlockDefects) are pure CPU and roughly a third of the time; readBody/decompression and the
sink's group lookup, history reservation and `ProcessImportedArticle` stay serial.

The user's model: like the fetcher (N connections fetch a batch in parallel, the batch is passed on
when all arrived). Expected gain: about 2-3x per input on arc1-ca; more would need the serial part in
parallel too (giving up file order) and is out of scope.

## Design

- New flag `-workers N` (1-64). Default: `min(runtime.NumCPU(), 8)`. `-workers 1` runs today's code
  path exactly (no goroutines, no queue). README: flag row + a paragraph in "Throughput".
- One ordered pipeline per input (new file `cmd/mbox-importer/pipeline.go`), built in the place that
  calls the reader loop for an input (importInput / the spool, UAT and mbox readers share it through
  handleLines), started before the reader loop and drained before the input's counters are read,
  its commit marks are waited for (`endInput`), the summary line is written or the tracking row is set.
- The reader loops stay as they are up to the body read: `readBody`, the too-big skip, mboxrd unquote
  stay in the reader (they consume the stream). Where handleLines today runs the checks and calls the
  sink, it instead creates a job `{rawHead, body, isBinary, opts snapshot}` and hands it to the
  pipeline. The opts snapshot is a copy of the fields the per-article functions read (at least
  `sourceDir`, `sourceGroup`, `group`, `strictMsgID`, `foreign` mode, `groupFromName`): the spool walker
  changes `opts.sourceDir`/`sourceGroup` per directory/member while workers run.
- Workers (N goroutines) run the pure part of handleLines and of `processorInput.Handle` for a job:
  `messageIDFromHeaders`, isBinary / no-body, `rewriteHead`, `targetGroup`, `buildArticle`,
  `proc.CheckBulkArticle`. They write the outcome into the job (skip reason, msgid, group, built
  article, check error) and close the job's done channel. Nothing shared is written by a worker
  (verify every function they call: no counters, no maps, no opts writes).
- Order and counting: the reader also puts every job into an order queue (bounded channel, e.g.
  `4*N` or 1024 entries, so memory stays bounded). ONE submitter goroutine takes jobs from the order
  queue in file order, waits for each job's done channel, then does everything that touches shared
  state, exactly as today's code does it and in the same order: counters (`c.Skipped`, `c.routed`,
  `noteOwn`, Stored/Present/Rejected/Errors, foreign counting), `RememberReject` for a refused article,
  group ensure, commit mark, group-DB duplicate lookup, `ReserveArticle`, `ProcessImportedArticle`.
  So article numbers in a group follow the file order as today. The sink interface may get an optional
  "prepared" path (article and check result passed in) so the submitter does not build or check again;
  the dry-run `countingSink` must keep working.
- Counters shared by reader and submitter (`c.Read`, `ParserSkipped`, `noteUnknown`, the too-big skip,
  the progress line) need one small mutex, or the reader-side counts become job outcomes too. No data
  race under `-race`. Progress lines keep their format.
- Stop (SIGINT, `stop` channel, admission stopped): the reader stops reading as today; jobs already in
  the queue are finished by the submitter (each counts as before) or cancelled with a defined count;
  the pipeline always drains, no goroutine leaks, `-commit-timeout`, `endInput` and the
  stopped/unread/mark-done logic stay as they are. An input that stopped never counts as done.
- All-foreign detection (`foreignOnly`, `markAllForeign`) and every other per-input end check runs
  after the pipeline drained.

## Waves

### Wave 1 (one slice)
- slice `parallel-parse`: owned files `cmd/mbox-importer/pipeline.go` (new), `import.go`, `spool.go`,
  `uat.go`, `disc.go` (if it calls the reader loops), `main.go` (flag), `README.md`, new
  `pipeline_test.go` and needed changes in existing `_test.go` files of cmd/mbox-importer. Nothing
  outside cmd/mbox-importer.

## Checks
gofmt -l cmd/mbox-importer; go vet ./...; go build ./...; go test -race ./cmd/mbox-importer/... (and
the full project list from .claude/CLAUDE.md before merge). Builds and tests only on the test hosts
via jobq.sh (guard G1).

## Tests to add
- Same counts and same stored set with `-workers 1` and `-workers 8` over the existing fixtures (mbox,
  .gz, .zip spool, .tar.gz spool, UAT where a fixture exists).
- Order: with `-workers 8` the article numbers of a group follow the file order (a fixture with a few
  hundred articles in one group).
- Stop in the middle of an input with `-workers 8`: no leak, input not done, counts consistent.
- Spool walker with articles in several directories: each article goes to its own directory's group
  (the opts snapshot).
- `-race` clean.

## End-to-end
On a test host: build, import a .tar.gz spool fixture and an mbox.gz fixture into `-data ./data-test-pp`
with `-workers 1` and `-workers 8`; the group article lists (message-id per article number) must match.

## Outcome (2026-11-29)

- Branch worktree-agent-a48dcd8897155067c (worktree /claude/trees/go-pugleaf/agent-a48dcd8897155067c):
  1150bd0, 9e1e701 (implementation), fa03c49 (round-0 notes), 7e052f8 (council r1 notes), 0aff428 (council r2
  fix: UAT too-big count follows the stop point; default workers min(GOMAXPROCS, 8)).
- Merged into testing-001 as 08d2e4d. Full test list green on 10.10.11.102 (0aff428).
- Reviews (folders /claude/projects/go-pugleaf/council-workers-2026-11-29/): round 0 Haiku 8, Sonnet 9, Luna 9,
  Astra 8 (no findings); council r1 Sol 9, Sonnet 9 (no findings); council r2 Sonnet 9 (no findings), Sol 8 (one low,
  raised and fixed); fix check Sonnet 8 (no findings). Target 9.5 not reached; no Med/High finding open, so no round 3
  (approval.md rounds rule); reported to the user.
- Deviation from the plan: article numbers in a group do not follow the file order, also not with -workers 1 and not
  before this change: internal/processor/threading.go hands each article to its own capture goroutine. The pipeline
  keeps the hand-over order. A fix belongs in internal/processor (separate change).
- Benchmark on mbox-mo1 VM 10.10.30.125 (Debian 12, 4 vCPU, gmane.technology 100,790 articles, -no-threading):
  -workers 1 53 s (1,901/s), -workers 4 44 s (2,290/s), CPU ~50% idle: another serial stage (reader or submitter)
  limits next; profiling with -workers 4 not done yet.
- Notes left: parser skips the reader passes after a stop stay counted on the reader side; the plain-stop cut of the
  UAT too-big count is covered by reasoning, not a test.
