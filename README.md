# StrataKV

An embedded key-value store for Go, built like an LSM tree: a write-ahead log, an in-memory buffer, immutable checksummed segment files with a Bloom filter each, and compaction. No dependencies outside the standard library.

[![Go Reference](https://pkg.go.dev/badge/github.com/Adityarya11/StrataKV/v2.svg)](https://pkg.go.dev/github.com/Adityarya11/StrataKV/v2)

**Status: finished.** v2.1.0 is the last feature release. See the [changelog](CHANGELOG.md).

I wrote it to understand how engines like LevelDB and RocksDB work, then used it as the cache for my compiler backend, [Blan](https://github.com/Adityarya11/blan-backend). Once something depends on it, the crash and corruption cases matter, so most of v2 is about those.

## Install

```bash
go get github.com/Adityarya11/StrataKV/v2@latest
```

The `/v2` is part of the import path. Without it you get the old v1 API.

```go
package main

import (
	"fmt"

	stratakv "github.com/Adityarya11/StrataKV/v2/engine"
)

func main() {
	db, err := stratakv.Open("./data")
	if err != nil {
		panic(err)
	}
	defer db.Close()

	db.Put([]byte("user:101"), []byte("aditya"))

	val, found, err := db.Get([]byte("user:101"))
	if err != nil {
		panic(err) // the read failed, which is different from a missing key
	}
	fmt.Println(string(val), found) // aditya true

	db.Delete([]byte("user:101"))
}
```

`Get` returns an error separately from `found` on purpose. A checksum failure or an I/O error is not a cache miss, and treating it as one hides corruption.

## How it works

```
engine.DB
  ├── MemTable          recent writes, in memory
  ├── WAL (0001.wal)    every write is logged here first
  └── Segments (*.seg)  immutable files, newest first, one Bloom filter each
```

- **Write.** The record goes to the WAL and is fsynced (by default), then into the MemTable. At 1 MiB the MemTable is flushed to a new segment (written to a temp file, fsynced, renamed into place).
- **Read.** MemTable first, then segments from newest to oldest. A segment whose Bloom filter says "not here" is skipped without touching disk.
- **Delete.** Writes a tombstone. The key is physically removed at the next compaction.
- **Recovery.** Every record has a CRC-32C. On open, the WAL is replayed up to the first record that does not verify, and the rest is truncated and reported in `Stats().Recovery`. A segment is only accepted if its trailer is present and valid; the trailer is written last.
- **Compaction.** `Compact()` merges every segment into one, keeping the newest version of each key and dropping tombstones. It aborts without deleting anything if a segment fails to read. It runs when you call it, or by itself if you set `CompactAfterSegments`.

[`docs/DESIGN.md`](docs/DESIGN.md) explains each part from the beginning. [`docs/DECISIONS.md`](docs/DECISIONS.md) has six design choices, what I measured for them, and what would change my mind.

## Options

```go
opts := stratakv.DefaultOptions()
opts.MemTableSize = 4 << 20            // flush at 4 MiB instead of 1
opts.FilterFalsePositiveRate = 0.001   // bigger filters, fewer wasted segment scans
opts.Sync = stratakv.SyncInterval      // fsync in the background, see below
opts.CompactAfterSegments = 8          // compact by itself, see below

db, err := stratakv.OpenWith("./data", opts)
```

| Option | Default | |
| --- | --- | --- |
| `MemTableSize` | 1 MiB | Larger means fewer, bigger segments, more memory and slower reads. |
| `Sync` | `SyncAlways` | `SyncAlways` fsyncs before each write returns. `SyncInterval` fsyncs in the background every `SyncEvery`. `SyncNever` fsyncs on a flush, `Compact` and `Close` only. |
| `SyncEvery` | 10 ms | The period for `SyncInterval`. The other modes ignore it. |
| `CompactAfterSegments` | 0 (off) | Compact after a flush that leaves at least this many segments. 0, or 2 and up. |
| `FilterFalsePositiveRate` | 0.01 | About 9.6 bits per key at 0.01, 14.4 at 0.001. |

`SyncInterval` and `SyncNever` are for data you can regenerate, like a compile cache. If the machine loses power or the OS crashes, `SyncInterval` loses at most the writes from the last `SyncEvery`, plus the time one fsync takes. `SyncNever` can lose everything since the last sync. If only the process dies, neither loses anything, and a clean `Close` loses nothing.

`CompactAfterSegments` has a cost. Each run blocks every read and write, rewrites the whole database, and makes point reads slower afterwards. It is worth it when you overwrite or delete a lot and want the disk space back.

## Batches

```go
batch := db.NewBatch()
for _, item := range items {
	batch.Put(item.Key, item.Value)
}
if err := batch.Commit(); err != nil {
	return err
}
```

A batch is one write and one fsync, and it is all or nothing: if the process dies mid-write, recovery drops the whole batch.

## Performance

One Windows laptop (Ryzen 5 6600H, NVMe SSD, Go 1.27), plugged in, Balanced power plan, Defender on. Warm page cache, synthetic data (SHA-256 keys, 64 B to 8 KB values). v2 is compared with my own v1.0.3, and nothing here compares StrataKV with another database.

The numbers come from two runs: **October** ([summary](bench/results/2026-10-06/SUMMARY.md), v2.0.0 and v1.0.3) and **December** ([summary](bench/results/2026-12-25/SUMMARY.md), v2.1.0). Each row uses one run. Don't compare a row from one with a row from the other. "Source" is the run and the finding in its summary.

| What | Result | Setup | Source |
| --- | --- | --- | --- |
| fsync | 2.3 ms median, over 99% of the time for a small durable write | 100 B write | October, 1 |
| Batched writes | 346 to 45,867 records/s (133x) | 1,000 records per batch vs one, 1 KB values, `SyncAlways` | October, 2 |
| Startup | 825 ms (v1.0.3) to 2.9 ms (v2) | 25 segments, 64 B values | October, 3 |
| Missing-key lookup | 59 µs vs 6.2 ms with a saturated filter (105x) | 10 segments, 1 KB values | October, 5 (raw `v2-filter.txt`) |
| Compaction | 35.6 MiB to 8.5 MiB, median 70 ms | 36 segments, a workload with many overwrites | October, 6 |
| Point read after compaction | 585 µs to 5.6 ms (9.6x slower) | 10 segments merged into one, 1 KB values | October, 7 |
| `Put` by sync mode | 2.37 ms `SyncAlways`, 21.0 µs `SyncInterval`, 20.8 µs `SyncNever` | one writer, 1 KB values, `SyncEvery` 10 ms | December, 1 |
| Read p99 by sync mode | 3.96 ms `SyncAlways`, 1.76 ms `SyncInterval`, 1.68 ms `SyncNever` | 95% reads, 5% inserts of 256 B, 4 clients, 2,000 ops/s | December, 3 |
| Memtable size, one flush | 14.6 ms at 1 MiB (noisy, ±79%), 179 ms at 64 MiB | 1 KB values | December, 4 |
| Memtable size, throughput | 5,995 ops/s at 1 MiB, 4,011 at 4 MiB, 395 at 64 MiB | half reads, half updates, 1 KB values, 6,000 ops/s asked for | December, 5 |
| Compaction pause | 50 to 57 ms at 6.4 MiB of data, 313 to 383 ms at 50.8 MiB | 6 and 46 segments, nothing to reclaim | December, 8 |

The main weakness is that point reads get slower after a compaction. A segment has no index, so a hit scans its segment, and compaction turns many small segments into one large one. Space comes back, reads get slower. The fix would be sorted segments with a sparse index, which needs a new file format, so it isn't in v2.

In October v2 was faster than v1.0.3 on most reads (finding 4), but slower on some with 8 KB values, probably because it reads and checksums every value in a segment it scans.

The harness and a YCSB-style workload driver are in [`bench/`](bench). The summaries have the full tables and caveats. The raw output isn't published. The method, and the commands to run it again, are in [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md).

## Limitations

- No index inside a segment, so reads scan linearly (see above).
- Nothing compacts unless you ask. Set `CompactAfterSegments`, or call `Compact()` yourself, using `Stats()` to decide when.
- Every compaction rewrites the whole database, blocks all reads and writes while it runs, and needs memory for at least twice the live data.
- No TTL, eviction, range scans or iteration. Single node, one process per directory, no file lock.
- A key and its value can't be over 64 MiB together (`ErrRecordTooLarge`).
- With `SyncAlways`, fsync dominates write cost, and reads wait behind it. Use batches, or `SyncInterval` if losing the last few milliseconds in a power cut is fine.

None of these are planned. [`docs/DESIGN.md`](docs/DESIGN.md#9-what-stratakv-doesnt-do-and-why) says why.

## Documents

- [`docs/INTEGRATION.md`](docs/INTEGRATION.md): using StrataKV in another project, with the whole API and the known issues
- [`docs/DESIGN.md`](docs/DESIGN.md): how it works and why it is built this way
- [`docs/DECISIONS.md`](docs/DECISIONS.md): the choices I weighed, with measurements
- [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md): how the numbers were measured
- [`CHANGELOG.md`](CHANGELOG.md): what changed in each release

## Layout

```
engine/            the public API (Open, Put, Get, Delete, Batch, Compact, Stats)
internal/storage/  record codec, WAL, segment files
internal/filter/   Bloom filter
internal/memtable/ in-memory buffer
test/integration/  tests through the public API
bench/             benchmark harness, workload driver, results
docs/              integration guide, design, decisions, benchmark method
```

Apache 2.0, see [LICENSE](LICENSE).
