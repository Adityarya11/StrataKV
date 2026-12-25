# AGENTS.md

Permanent rules for coding agents working on StrataKV. Written by Aditya Arya.
Agents write the code; I write the specs and review the results.

## Active spec

Current work: **`docs/specs/v2.1.0.md`** (the final release). Don't read the
whole spec at once. For work item `W(n)`, read only:

- §1 Scope and non-goals, and §2 Public API
- the `W(n)` section you were given
- other sections only when your `W(n)` points to them

Do one work item at a time, with fresh context for each (a new session or a
fresh subagent).

## Autonomous runs

Aditya reviews everything after the run, not during it. So don't ask
questions. This overrides the "ask first" and "stop and ask" rules in
`my-code-style` for this repo.

- **When something is unclear:** pick the option that keeps the invariants
  below and stays inside the spec's non-goals. Write the choice and one line of
  reasoning under "Decisions I made" in your report, then carry on.
- **Public API not in the spec:** allowed only if it is additive and the
  smallest change that works. Record it as a decision.
- **A result that contradicts the spec:** report the real number, never adjust
  it to fit. If it changes a proposed decision, change the decision record.
- **A flaky timing test:** make it robust (poll with a generous deadline). Never
  skip or delete it.
- **Hard stops, and the only ones:**
  - the work would need an on-disk format change
  - gates are still red after three honest attempts
  - any push, tag, release, or destructive action outside this repo and
    `../blan-backend`

  On a hard stop, mark the item **Blocked** in the scorecard with the reason.
  Skip the items that depend on it, continue with the ones that don't, and say
  so in the final report.

## How to work

- Read every file you will touch, and the tests covering it. Post a plan of a
  few lines (files, functions, tests) before writing code.
- Test first. Run the new test and confirm it fails _for the reason it
  describes_. A compile error doesn't count, so declare new symbols first. Then
  make it pass. Quote the failing line in your report.
- Evidence over claims. "Tests pass" means you show the output. "Faster" means a
  file under `bench/results/` says so.
- Out-of-scope problems go under "Noticed, not fixed" in your report.
- Run anything longer than a few minutes, such as benchmarks, in the
  background with output going to a file. Poll the file, don't block on it.

## Git

- Commit locally after each finished, tested work item, with a short plain
  message (`compaction: remove old segments oldest first`).
- Author: `Aditya Arya <arya050411@gmail.com>`, with no `Co-Authored-By` trailer.
- Never push, tag, release, force-push or rewrite history.

## Code style

Load the `my-code-style` skill. It is private and lives in my own setup, not in
this repo. If you can't load it, stop and ask. Things specific to this repo:

- Zero dependencies. Standard library only, including in tests and `bench/`.
- Exported names in `engine/` get full godoc in the existing style, since that
  is the pkg.go.dev page. This overrides the skill's one-sentence rule.
- Leave newer idioms already in the code alone (`slices.Backward`, `range` over
  int).
- Add sentinel errors only for conditions a caller can branch on.
- New public API and new files listed in the active spec are pre-approved.
- Use fff skill for the file searches and reading and replace use of grep completely.

## Invariants: do not break these

- **Never destroy the old copy until the new copy is durable.**
  - Flush: write segment, fsync, rename, clear memtable, reset WAL.
  - Segment write: build under `.tmp`, fsync, rename.
  - Compaction: read all sources, write the merge, verify it opens, then delete
    the sources oldest first.
- **Log before memory.** A write reaches the WAL before the memtable.
- **The memtable answers first and finally**, tombstones included. The read
  path uses `Lookup`, not `Get`.
- **Segments are ordered by parsed integer sequence, newest first.** Never
  string-compare filenames.
- **A torn WAL tail is truncated. A damaged segment is an error.**
- **Tombstones are purged only by a full merge.**
- **Empty keys are rejected everywhere.** A zero key length marks "not a record".
- **On-disk formats don't change** without a version bump and a migration path.
  Legacy WALs and segments must keep opening; blan-backend has a live legacy WAL.

## Traps already hit here

- `File.WriteAt` doesn't move the file offset.
- Extending a file with `os.Truncate` pads it with zeros. To restore a damaged
  file in a test, keep the original bytes.
- `time.Now()` on Windows ticks at about 15.6 ms. Segment sequence numbers are
  `max(now, last+1)`, and benchmarks use the performance counter.
- Windows can't fsync a directory, so `syncDir` is best-effort on purpose.
- Windows won't rename over or delete an open file. Close it first.
- `gofmt -l` can flag a file only because of CRLF line endings. If
  `gofmt -d <file>` shows the whole file, it's line endings; leave it.
- `bench/` also builds against v1.0.3 with `-tags v1`. Code using v2-only API
  goes in a `*_v2_test.go` file starting with `//go:build !v1`.
- Heredocs in this shell mangle large Go files. Use the file-writing tool.

## Gates

A work item is done only when all of these are clean:

```bash
go build ./...
go vet ./...
go test ./...
go test -count=5 ./engine/ ./test/...
gofmt -l engine internal test bench
```

After any change involving goroutines, also run
`go test -race ./engine/ ./test/...`. On Windows this needs cgo and a C
compiler. If those are missing, run it in WSL from a copy of the repo on the
Linux filesystem, and say which one you used.

## Report format

After each work item, send:

- what changed and why, in a few lines
- the gate output
- the failing-then-passing test lines
- anything I should read closely
- "Decisions I made"
- "Noticed, not fixed"
