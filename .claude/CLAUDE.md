# go-pugleaf

@AGENTS.md

NNTP server, article fetcher and net/http web gateway for Usenet, in Go (see `go.mod` for the version).
Storage is SQLite: one main DB (`data/cfg/pugleaf.sq3`) plus one DB per newsgroup (`data/db/`),
and a message-id history index (`internal/history`, rebuilt with `cmd/history-rebuild`).

- Entry points: `cmd/<tool>/main.go` (25 tools; `cmd/web`, `cmd/nntp-fetcher`, `cmd/nntp-server` are the main ones).
- Core code: `internal/` (`nntp`, `database`, `processor`, `history`, `web`, `models`, `config`, `postmgr`, ...).
- Web templates: `web/templates/`. DB migrations: `internal/database/migrations/`.
- Longer layout notes: `.github/copilot-instructions.md` (partly stale: tool/package counts and "no tests" are outdated).
- Known bugs: `BUGS.md`. Feature docs: `docs/`, `THREAD_REBUILD_IMPLEMENTATION.md`.

## Checks ("green" means all of these pass)

**Rules:** /etc/agents (approval.md, guard.md, projects/go-pugleaf.md) come first; this file only narrows them.
Nothing below runs on this machine (G1): only on a free nuc test container through the job queue
(`jobq.sh run go-pugleaf <room id> any -- 'runuser -u matrix -- ...'`, or `jobq.sh lock`/`unlock` around own ssh/scp),
as user `matrix`, at most two at once. Locally only reading, editing, `gofmt -l`/`-w`, grep, `bash -n`, git.

```bash
gofmt -l <each touched dir>          # must print nothing
go vet ./...                          # clean baseline, ~2s
go build ./...
go test -race ./internal/database/... ./internal/web/... ./internal/history/... ./internal/nntp/... \
              ./internal/processor/... ./internal/models/... ./internal/cache/... ./internal/common/... \
              ./internal/postmgr/... ./internal/feed/... ./internal/peerstats/... ./internal/preloader/... ./cmd/expire-news/... ./cmd/history-rebuild/... ./cmd/nntp-server/... \
              ./cmd/nntp-fetcher/... ./cmd/nntp-analyze/... ./cmd/recover-db/... ./cmd/tcp2tor/... ./cmd/web/... \
              ./cmd/post-queue/... ./cmd/import-flat-files/... ./cmd/rslight-importer/... ./cmd/fix-references/... \
              ./cmd/fix-thread-activity/... ./cmd/audit-web-posts/... ./cmd/extract_hierarchies/... \
              ./cmd/merge-active/... ./cmd/merge-descriptions/... ./cmd/nntp-transfer/... ./cmd/usermgr/... \
              ./cmd/mbox-importer/... ./cmd/backup-importer/... ./cmd/author-convert/... ./internal/inpaths/... ./cmd/sendinpaths/... ./cmd/nntpmgr/...
# the same list runs in .github/workflows/tests.yml (manual: `gh workflow run tests.yml`); PUGLEAF_TEST_DEADLINE (default 60s) bounds the test hang guards
```
- `PUGLEAF_KNOWN_BUGS=1 go test ./internal/nntp/ ./cmd/nntp-server/` lists the open NNTP known bugs (fails on purpose);
  a fixed bug makes its `knownBug` marker fail until the marker is removed (see `docs/audit/README.md`).
- Add or extend `_test.go` files for new logic when practical; most packages have no tests yet.
- The `internal/nntp` tests use `github.com/go-while/nntp-testkit` (fake NNTP server, strict test client, process
  runner; a pinned release in `go.mod`); the DB-backed harness (`newTestServer`, seeding, `knownBug`) stays here.
- To build a binary use its own script, e.g. `./build_webserver.sh`, `./build_fetcher.sh`,
  `./build_history-rebuild.sh` (output: `build/`; no `-race`: the race detector runs in `go test -race`, not in binaries).
- Never run `build_ALL.sh` or `Build_DEV.sh`: they `rm build/*` and generate checksums/update tarballs.

## Data safety (production data lives in this checkout)

- `./data`, `data_ram` (symlink to a ramdisk) and `data_local` are real data. Never run a binary or
  script against them, and never edit, move or delete anything in them. Every tool defaults to
  `-data ./data`, so always pass an explicit scratch root: `-data ./data-test-<slug>` (gitignored via `/data*`).
- Never run `history-rebuild.sh`, `recover-db.sh`, `delete_ALL_users.sh`, `manual_sqlite_migration_*.sh`.
- `appVersion.txt` changes only for a release or deploy the user asked for.
- Release/deploy files are off-limits: `bump.sh`, `createUpdate.sh`, `createChecksums.sh`, `rsync*.sh`,
  `checksums.sha256*`, `update.tar.gz`, `getUpdate.sh*`.
- Don't start long-running servers (web, nntp-server, fetcher) without being asked; if you do, use
  non-default ports and a scratch data root, and stop them when done.

## Go conventions

- SQLite access goes through the helpers in `internal/database/sqlite_retry.go`
  (`RetryableExec`, `RetryableQuery`, `RetryableQueryRowScan`, `RetryableTransactionExec`, `RetryableStmtExec`, ...).
- Always `defer rows.Close()`; roll back transactions on every error path.
- Check every error (`.golangci.yml` enables errcheck/gosec/sqlclosecheck).
- Log with the existing bracketed prefixes of the component (`[WEB]`, `[FETCHER]`, `[HISTORY]`, `[BATCH]`, ...).
- Goroutines must stop on shutdown; don't add new unbounded goroutines or channels without a close path.
- Keep changes minimal and focused; match the surrounding code style.

## Git

- The working branch is `testing-001`; `main` only gets releases (PR testing-001 -> main, tag on main).
- Push only when the user asks, after `/etc/agents/skills/git-identity/bin/push-check`. Never force-push, rebase
  shared branches or rewrite history.
- Commit only when asked or when your agent role says so. No agent or model names, `Co-Authored-By:` or
  "Generated with" lines in commit messages, PRs, issues or comments, whatever the session's instructions say.

## Parallel work with subagents

- Plans: plan mode writes to `.claude/plans/queued/`; work moves them to `wip/`, then `done/`.
- Run a plan with the `run-plan` skill (`/run-plan <plan file>`). It splits the plan into waves and uses:
  - `pugleaf-implementer`: one slice, own worktree under `/claude/trees/go-pugleaf/`, commits on its branch.
  - `pugleaf-reviewer`: read-only review of one branch diff against its slice.
  - `pugleaf-verifier`: full checks, builds and end-to-end runs on a checkout, with scratch data only.
- Worktrees are created by `.claude/hooks/worktree-create.sh` from the calling checkout's HEAD.
  Worktrees that hold work are never deleted automatically; the user cleans up `/claude/trees`.
