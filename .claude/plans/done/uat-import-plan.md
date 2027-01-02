# Plan: before the UAT imports (mbox-importer, UAT archives)

Status: done 2026-12-29, see Outcome at the end (queued by the user, 2026-11-29: "note the uat issue ... so we do it before we run the uat imports").
Do this before any large UAT (`.usenet`, `.usenet.xz`, `.usenet.7z`) import run on arc1-ca.

## Context

The `-workers N` pipeline (plan done/importer-parallel-parse.md, testing-001 08d2e4d) reads each input with one
reader, N parsing workers and one in-order submitter. Council round 2 found that the UAT path counted oversized
records (skipped inside the UAT library, `p.TooBig`) past a stop point; fixed in 0aff428: each job records
`p.TooBig` at read time (`tooBigSeen`), the submitter remembers the first article where it stops (`cutAt`), and
`importUAT` counts only the oversized records up to that point (`readerTooBigAtCut`).

Open points the reviewers left for the UAT path (accounting of stopped inputs only; no article is lost and a
stopped input is never marked done):

1. **Plain-stop cut is not tested.** `TestMboxPipelineUATTooBigStop` covers the cut at an article the sink refuses
   because of the stop. The other cut (SIGINT while the sink is not blocked: the first job the submitter drops) is
   covered by reasoning only (same `cutAt` call). Add a deterministic test: stop the input while the submitter is
   between articles (test hook), with oversized records before and after the cut; counts must equal `-workers 1`.
2. **Parser skips after a stop.** Messages the reader passes as parser-skipped after the stop point are still counted
   on the reader side (all reader types, UAT included), so after a stop `parser-skipped` can differ from `-workers 1`.
   Either make them pre-decided jobs counted by the submitter (as the too-big skips of mbox/spool already are) or
   document the difference.
3. **Reader-side too-big skips in UAT.** In mbox/spool a too-big article is a pre-decided job counted in file order;
   UAT oversized records never reach the callback, which is why the `tooBigSeen` snapshot exists. Re-check after (1)
   and (2) that a stopped UAT input reports the same Read / skipped / too-big as `-workers 1`.

## Checks

gofmt -l cmd/mbox-importer; go vet ./...; go build ./...; go test -race ./cmd/mbox-importer/... with zstd installed on
the test host (UAT tests skip without it). Builds and tests only on test hosts via jobq.sh (guard G1).

## End-to-end

One real UAT archive (small) on a mbox-mo1 pool VM with `-workers 1` and `-workers 4`, stopped once with SIGINT in the
middle: summary lines and tracking rows must match; then a full run of both must store the same set.

## Outcome (2026-12-29)

A stopped UAT input reports the same counts with several workers as with one.

1. `TestMboxPipelineUATStopBetweenArticles` covers both places where the submitter drops the first article after the
   stop (after the parse, during the lookup ahead), with oversized records before and after it. It fails when either
   `cutAt` call is taken out. The code was right already.
2. Fixed for mbox and spool inputs (about 10 lines in `pipeline.go`): after a stop, read and parser-skipped come from the
   last article that was handed over or skipped (`TestMboxPipelineStopParserSkips`). UAT inputs have no parser skips:
   the package reader steps over oversized records only, so point 2 of the list above was wrong about them. Still counted
   as read ahead after a stop: near-misses, the file counts of a spool, the UAT `re-encoded-fields` line (README).
3. The test of point 1 compares every count for `-workers 1` and `-workers 4`.

End to end: `rec.games.corewar.usenet.7z` of the archive.org item usenet-uat-pc-games (20 MB, 22945 messages), with the
default article limit and with 3000 bytes. The full runs with 1 and 4 workers gave the same counts, tracking rows and
stored Message-IDs (22876 and 19497). Two runs stopped by a signal end at different articles, so each was compared with a
count of the same number of messages one at a time: all four agree.
