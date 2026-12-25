# Changelog

## v2.1.0

A write mode that doesn't wait for the disk, compaction that can run by itself, and six
data-safety fixes. The two new features are off unless you ask for them, and the on-disk
formats are unchanged, so v2.0.0 databases open as they are.

### Added

- `SyncInterval`, a write mode between `SyncAlways` and `SyncNever`. Writes return without
  waiting for the disk, and a background goroutine fsyncs the log every `SyncEvery` (default
  10 ms). A power cut loses at most the writes from the last `SyncEvery`, plus the time one
  fsync takes. If only the process dies, nothing is lost. If a background fsync fails, later
  writes and `Close` return the error, and `Stats` shows it in `SyncErr`.
- `CompactAfterSegments`, automatic compaction after a flush that leaves at least that many
  segments. It is off by default. Each run blocks reads and writes and rewrites the whole
  database, and point reads are slower afterwards, so read the option's documentation first.
  A failed run doesn't fail the write that triggered it.
- `Stats` reports `Compactions`, `LastCompaction`, `AutoCompactionFailures`,
  `AutoCompactionErr` and `SyncErr`.
- `CompactionResult.Duration`, how long the call blocked everyone else.
- `MaxRecordSize` (64 MiB) and `ErrRecordTooLarge`.

### Fixed

- A crash while `Compact` was deleting old segments could bring a deleted key back. The
  newest segments went first, so a tombstone could go before the value it was hiding. They
  are now deleted oldest first.
- If `Compact` couldn't delete an old segment, it forgot the file was there. A later
  `Compact` could then drop a tombstone while the old value was still on disk, and the key
  came back at the next `Open`. The file now stays part of the database and the next
  `Compact` merges it again.
- A key and value over 64 MiB together were accepted but couldn't be read back from disk, and
  once flushed they made every later `Compact` fail. `Put`, `Delete` and the `Batch` methods
  now return `ErrRecordTooLarge` and write nothing.
- After a log write failed partway, for example on a full disk, later writes returned nil but
  were lost if the program restarted before the next flush. Part of a failed batch could also be
  applied. A failed write is now removed from the log.
- After upgrading a v1 log, the first flush returned an error. On Linux it also left the log
  without a header, so later writes were lost at the next restart. Restarting once after the
  upgrade avoided it.
- On 32-bit builds, segments written more than about 2 seconds apart could be read in the wrong
  order, so `Get` returned an old value. 64-bit builds weren't affected.

### Changed

- The documentation for `SyncNever` said a killed process loses recent writes. It doesn't,
  and there is now a test that kills one. Only a power cut or an OS crash does.
- The older benchmark figures were removed because they didn't reproduce. `bench/` has a new
  harness, and each published run has a written summary.

### Measured

One Windows 11 laptop (Ryzen 5 6600H, NVMe SSD), warm page cache, synthetic data. From
`bench/results/2026-12-25/SUMMARY.md`:

- A `Put` of 1 KB takes 2.37 ms with `SyncAlways`, 21.0 µs with `SyncInterval` at 10 ms and
  20.8 µs with `SyncNever`. The last two are not measurably different (p=0.485).
- In a cache-like workload (95% reads, 2,000 ops/s), read p99 is 3.96 ms with `SyncAlways`,
  1.76 ms with `SyncInterval` and 1.68 ms with `SyncNever`.
- Of five memtable sizes from 256 KiB to 64 MiB, 1 MiB had the best throughput and p99 on a
  half-read, half-update workload. The default stays at 1 MiB.
- A compaction takes 50 to 57 ms with 6.4 MiB of data and 313 to 383 ms with 50.8 MiB.

The reasoning behind these choices is in `docs/DECISIONS.md`.

## v2.0.0

A breaking release. The import path is now `github.com/Adityarya11/StrataKV/v2/engine`, and
v1 data directories are upgraded in place when opened.

### Added

- `Options` and `OpenWith`, atomic `Batch` writes, `Stats`, `Flush` and `Has`.

### Changed

- `Get` returns `(value, found, err)`, so a failed read no longer looks like a missing key.
- `Compact` returns a `CompactionResult`.
- Empty keys are rejected with `ErrEmptyKey`.
- `Open` fails on a corrupt segment.

### Fixed

- A half-written record at the end of the log made the database unopenable. Recovery now cuts
  off the damaged tail, keeps every verified record before it, and reports what it dropped.
- Compaction could read a truncated segment as a shorter one, delete the originals and report
  success. Records and segments now carry checksums, and compaction stops without deleting
  anything if a source can't be read.
- Bloom filters had a fixed size and stopped filtering as segments grew. They are now sized
  from the number of keys and hold about 1% false positives.
