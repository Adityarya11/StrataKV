# StrataKV benchmark results, 2026-12-25 (v2.1.0)

One measurement run, written up by hand, for the three v2.1 decisions: the write
path, the flush threshold and automatic compaction. The raw output isn't published;
the file names in brackets are the raw files behind each number, kept on the machine
that ran them. The data is synthetic (SHA-256 keys, fixed byte values), as in YCSB.
Nothing here is compared with the October run.

## Machine and conditions

| | |
| --- | --- |
| Machine | Lenovo 82SB, Ryzen 5 6600H (6 cores / 12 threads), 15.2 GB RAM |
| Disk | Micron MTFDKCD512TFK, 477 GB NVMe SSD, fixtures on the repo's drive |
| OS, Go | Windows 11 build 26300, Go 1.27.0 |
| Power | plugged in (battery 79%), Balanced power plan |
| Preflight | passed first time: no browser running, 7.5 GB RAM free, 9.4 GB disk free |
| Defender | real-time protection on (exclusions unreadable without admin) |
| System timer | 15.6 ms, so workload latencies use the performance counter |
| Code | commit `3164f4e`, clean tree |
| Cost | 29 min 37 s, 8.1 GiB written to the drive |

[`env.txt`, `preflight.txt`, `steps.log`]

Microbenchmarks ran six times (`-count=6`), and the tables show the `benchstat` median
and p-value. Workloads ran three times, interleaved, and the tables show the median,
with the range in brackets when the runs differ by more than 20%. Workloads are
YCSB-style: 4 clients, zipfian keys, closed loop, so tails are a lower bound. A max of
about 20 ms is noise on this laptop: `SyncNever` runs that barely flush show 15 to 19 ms.

## D1: write path

**1. `interval` makes a Put 64x cheaper than `always` at 1 ms and 113x at 10 ms, where
it costs the same as `never`** (`Put`, 1 KB values).

| mode | per Put | against `always` | against `never` |
| --- | --- | --- | --- |
| `always` | 2.37 ms | | |
| `interval` 1 ms | 36.8 µs | -98.45% (p=0.002) | +77% (p=0.002) |
| `interval` 10 ms | 21.0 µs | -99.11% (p=0.002) | no difference (p=0.485) |
| `interval` 100 ms | 20.8 µs | -99.12% (p=0.002) | no difference (p=0.699) |
| `never` | 20.8 µs | -99.12% (p=0.002) | |

[`benchstat-put-vs-always.txt`, `benchstat-put-vs-never.txt`]

- One 100-byte write plus fsync has a p50 of 2.30 ms [`benchstat-fsync.txt`], so an
  `always` Put is nearly all fsync. For the same reason a 1 ms period can't be met on
  this disk: the next fsync is due before the last one ends.
- These Puts include their flushes, about one per 950 records. At about 15 ms per flush
  (finding 4) that is roughly 15 µs of the 21 µs. This is arithmetic, not a profile.
- The 100 ms rows lasted only about 6 periods per sample. The 10 ms rows lasted 63.

**2. Batching gets most of the way without giving up durability** (`Batch`, `always`,
1 KB values).

| batch | per commit | per record | against batch of 1 |
| --- | --- | --- | --- |
| 1 | 2.48 ms | 2.48 ms | |
| 10 | 2.33 ms | 233 µs | -90.60% (p=0.002) |
| 100 | 4.19 ms | 41.9 µs | -98.31% (p=0.002) |
| 1000 | 21.4 ms | 21.4 µs (116x less) | -99.14% (p=0.002) |

A durable record in a batch of 1000 costs about the same as a `never` Put.
[`benchstat-batch.txt`]

**3. At the same load, `interval` sits between the other two, and `always` slows reads
as well** (20k records, all at 2,000 ops/s, which every run reached).

| workload, mode | read p50 / p99 / p99.9 (ms) | write p50 / p99 / p99.9 (ms) |
| --- | --- | --- |
| B, `always` | 0.23 / 3.29 / 4.96 | 2.58 / 7.20 / 11.4 [10.9-16.7] |
| B, `interval` 10 ms | 0.15 [0.03-0.15] / 1.39 [1.32-1.77] / 2.52 [2.22-2.73] | 0.27 [0.03-0.28] / 2.37 [2.27-2.89] / 4.48 [3.43-5.86] |
| B, `never` | 0.02 [0.02-0.04] / 1.26 / 1.71 | 0.03 [0.03-0.17] / 1.09 / 1.67 |
| blan, `always` | 0.61 / 3.96 / 4.88 | 2.85 / 7.92 / 12.1 [10.2-13.5] |
| blan, `interval` 10 ms | 0.51 [0.48-0.62] / 1.76 / 3.31 [2.78-3.57] | 0.39 [0.30-0.56] / 2.85 / 4.21 [3.85-4.92] |
| blan, `never` | 0.67 / 1.68 / 2.25 | 0.53 [0.35-0.53] / 1.54 / 1.87 |

- At 5% writes, `always` still multiplies the read p99 by 2.6 (B) and 2.4 (blan) over
  `never`. A Put holds the engine's lock through its fsync and reads wait for it.
- The sub-millisecond p50s swing between runs, so I draw nothing from them.
- Only about 3,000 writes per run, so the write p99.9 rests on three samples.

[`d1-b-*.txt`, `d1-blan-*.txt`, medians in `analysis.txt`]

## D2: flush threshold

**4. Flush pause and recovery time grow with the memtable** (`Flush`, `Recover`, 1 KB
values, memtable filled to just under its limit, warm page cache).

| memtable | flush pause | allocated by one flush | recovery |
| --- | --- | --- | --- |
| 256 KiB | 17.3 ms (p=0.240, no difference) | 1.3 MiB | 1.5 ms |
| 1 MiB | 14.6 ms | 6.2 MiB | 5.2 ms |
| 4 MiB | 27.8 ms (p=0.004) | 26 MiB | 19.2 ms |
| 16 MiB | 62.1 ms | 99 MiB | 73.1 ms |
| 64 MiB | 179 ms | 392 MiB | 297 ms |

p-values are against 1 MiB; p=0.002 where not shown. Below 1 MiB the pause stops
shrinking. The 1 MiB cells are noisy (±79% for flush, ±71% for recovery): the first
flush sample was 26.1 ms and the other five 13.6 to 17.7 ms.
[`benchstat-d2.txt`, `d2-flush-*.txt`, `d2-recover.txt`]

**5. In workload A, a bigger memtable made throughput worse** (100k records of 1 KB,
`never`, 6,000 ops/s asked for, 30 s).

| memtable | ops/s | read p50 / p99 / p99.9 (ms) | write p50 / p99 / p99.9 / max (ms) |
| --- | --- | --- | --- |
| 256 KiB | 5,980 | 0.21 / 2.52 / 14.3 | 0.31 / 6.54 / 17.3 / 45 [28-53] |
| 1 MiB | 5,995 | 0.27 / 2.33 / 4.90 [4.75-9.06] | 0.27 / 3.26 / 16.3 / 29 [22-56] |
| 4 MiB | 4,011 | 0.14 [0.09-0.14] / 4.04 / 6.14 | 0.67 / 6.48 / 9.51 / 32 |
| 16 MiB | 1,728 | 0.02 / 10.9 / 15.5 | 0.28 [0.21-0.36] / 16.4 / 22.3 / 30 |
| 64 MiB | 395 | 2.88 [2.31-3.16] / 37.8 / 52.5 | 8.23 / 54.9 / 73.8 / 86 |

| memtable | flushes | segments, start to end | peak heap |
| --- | --- | --- | --- |
| 256 KiB | 286 | 200 to 486 | 11 MiB |
| 1 MiB | 59 | 100 to 159 | 16 MiB |
| 4 MiB | 7 | 25 to 32 | 36 MiB |
| 16 MiB | **0** | 7 to 7 | 32 MiB, no flush in it |
| 64 MiB | **0** | 2 to 2 | 17 MiB, no flush in it |

- From 4 MiB up the target load wasn't reached, so those latencies are at a lower load
  than the first two rows. Their p99s are still worse. The write p99.9 at 4 MiB is
  better than at 1 MiB (9.5 ms against 16.3), which fits 7 flushes against 59, but the
  lower load helps it too.
- The likely cause is segment size, not flushing: a bigger memtable writes bigger
  segments, and a segment has no index, so a read that passes the filter scans it. The
  16 and 64 MiB runs were slow without flushing once. Reasoned from the code, not profiled.
- **The 16 and 64 MiB runs never flushed inside the window.** The memtable counts
  distinct keys, and zipfian updates mostly overwrite. By simulation, 64 MiB needs about
  930 MiB of updates to fill, far over the run's 256 MiB cap, and 16 MiB about 55 MiB
  [`sim-distinct-keys.txt`]; the runs wrote 6.5 and 28 MiB. The 64 MiB one did
  fill once, during the load. So their peak heap leaves out the flush, and the cost of
  one is in finding 4.
- The 256 KiB run starts with 200 segments, not 400, because the load commits 500
  records (about 540 KiB) at a time and each commit flushes.

[`d2-a-mt*.txt`, `d2-a-mt*.csv`, medians in `analysis.txt`]

## D3: automatic compaction

**6. Automatic compaction costs the same as calling `Compact` at the same threshold**
(workload A, 20k records, threshold 8, 6,000 ops/s asked for).

| | ops/s | read p50 / p99 / p99.9 / max (ms) | write p50 / p99 / p99.9 / max (ms) |
| --- | --- | --- | --- |
| driver calls `Compact` at 8 | 1,413 | 0.27 / 12.0 / 17.9 / 106 | 0.69 / 18.6 / 25.0 / 120 |
| `CompactAfterSegments: 8` | 1,401 | 0.27 / 12.3 / 18.0 / 116 | 0.73 / 19.0 / 26.8 / 124 |

- Each run compacted twice after the load; the automatic runs also did two during it.
  An automatic one took 84 to 99 ms and wrote
  21.0 MiB, and every read and write waits for it. That is the ~120 ms max.
- Neither run got near 6,000 ops/s. After a merge nearly all the data is in one segment
  without an index, so reads that miss the memtable scan it.
- No run without compaction was made, so this doesn't show what compaction itself costs.

[`d3-a-manual-r*.txt`, `d3-a-auto-r*.txt`]

**7. The 60 s cache-fill run compacted once, so it can't show a trend by itself**
(workload blan, threshold 8, unthrottled).

| run | seen at | duration | size after |
| --- | --- | --- | --- |
| 1 | +20 s | 56.1 ms | 8.4 MiB |
| 2 | +21 s | 53.5 ms | 8.4 MiB |
| 3 | +19 s | 52.0 ms | 8.4 MiB |

That is every automatic compaction after the load. The merge slowed reads, the closed
loop then inserted more slowly, and the segment count never reached 8 again. Over the
whole window: 2,511 ops/s, read p99 8.4 ms, max 74 ms. [`d3-blan-r*.txt`]

**8. A full merge costs more as the database grows.** Added to answer what finding 7
couldn't: the same workload loaded at four sizes, then one manual `Compact`, which runs
the same merge code.

| records | data | segments merged | duration (three runs) |
| --- | --- | --- | --- |
| 20k | 6.4 MiB | 6 | 50, 52, 57 ms |
| 40k | 12.7 MiB | 12 | 74, 79, 81 ms |
| 80k | 25.4 MiB | 23 | 151, 151, 161 ms |
| 160k | 50.8 MiB | 46 | 313, 322, 383 ms |

Data is records x 333 bytes, computed. Past 40k records, doubling the data roughly
doubles the pause. These merges reclaim nothing, because every key is unique. [`d3-merge-*.txt`]

## Notes on the run

- All 63 steps exited 0, no benchmark was skipped, and every row the plan asked for is
  in the raw output. The harness wasn't changed, so nothing is superseded.
- `flushes` is the segment count at the end minus the count after the load, so it covers
  the 2 s warm-up too.
- WhatsApp (with its embedded web view), the Zed editor and other small background
  programs were open. No browser was.
- Not measured: a flush at 16 or 64 MiB under workload load, the number of fsyncs
  `interval` really issued, workload A without compaction at 20k records, data lost in a
  power cut, cold-cache reads, databases over about 180 MiB on disk, other machines.
