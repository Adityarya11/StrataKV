# Benchmarks

How the numbers in the README were produced, and what they leave out. There are two runs, each with its full tables in a summary:

| Run | Code | Question | Summary |
| --- | --- | --- | --- |
| October | v2.0.0 and v1.0.3 | What did v2 change, and what does each part cost? | [`bench/results/2026-10-06/SUMMARY.md`](../bench/results/2026-10-06/SUMMARY.md) |
| December | v2.1.0 | Which sync mode, which memtable size, and what does automatic compaction cost? | [`bench/results/2026-12-25/SUMMARY.md`](../bench/results/2026-12-25/SUMMARY.md) |

The raw output isn't published. The commands to run both again are [at the end](#reproduce).

The two runs answer different questions on different days, so a number from one is never compared with a number from the other. Where v2 is compared with v1.0.3, both were measured in the October run.

An earlier version of this page had figures from an ad-hoc harness (a 2,196x Bloom filter speedup and an 80% disk saving). They came from two different runs on different machine states and did not reproduce, so they were removed.

## Machine

Lenovo 82SB, Ryzen 5 6600H (6 cores), 15 GB RAM, Micron NVMe SSD, Windows 11, Go 1.27. Plugged in, Balanced power plan, Defender real-time protection on. The system timer was 15.6 ms, which is why per-operation latencies use the Windows performance counter instead of `time.Now()`. All of this was the same in both runs. The full machine record is in each `SUMMARY.md`.

## The October run

| Benchmark | What it measures |
| --- | --- |
| `FsyncFloor` | A write plus fsync, with and without the fsync, at 100 B, 4 KB and 1 MiB. The floor under every durable write. |
| `Get` | Point reads (hit and miss) against 1, 10 and 25 segments of 64 B, 1 KB and 8 KB values, fragmented and compacted. Run on v2 and on v1.0.3. |
| `Open` | Startup time for the same fixtures. Run on v2 and on v1.0.3. |
| `GetFilter` | The same reads with a 1% Bloom filter and with a 99% one, which saturates and prunes almost nothing. |
| `Compact` | One compaction of a database with many overwrites and some deletes. |
| `Put`, `Batch` | Write cost with `SyncNever` and `SyncAlways`, by value size and batch size. |
| `workload/` | YCSB-style mixes (A 50/50, B 95/5, C read-only, and a cache-fill mix) with zipfian keys. Per-operation latency percentiles and a per-second series. |

Each benchmark ran 5 or 6 times. v1.0.3 and v2 were compared with `benchstat` on the same machine in the same session. Every read checks its result (a hit must be found, a miss must not), so a broken fixture fails instead of timing an error path.

## The December run

It was made to settle three decisions, D1 to D3 in [`DECISIONS.md`](DECISIONS.md). Values are 1 KB, except in the blan workload, where they are 256 B.

| For | Benchmark | What it measures |
| --- | --- | --- |
| D1 | `Put`, `Batch`, `FsyncFloor` | One write with `SyncAlways`, `SyncNever`, and `SyncInterval` at 1, 10 and 100 ms. Batches of 1 to 1,000 under `SyncAlways`. |
| D1 | `workload/` B and blan | Read and write latency in each sync mode, 20,000 records, held at 2,000 ops/s so that every mode carries the same load. |
| D2 | `Flush` | One flush of a memtable filled to just under its limit, from 256 KiB to 64 MiB. This is how long everything else waits. |
| D2 | `Recover` | `OpenWith` on a log that holds a full memtable and no segments, so it times log replay and nothing else. |
| D2 | `workload/` A | Throughput and latency at the same five memtable sizes, 100,000 records, 6,000 ops/s asked for. |
| D3 | `workload/` A | Automatic compaction at 8 segments, against the driver calling `Compact` at 8. |
| D3 | `workload/` blan | 60 s of cache filling with automatic compaction at 8, to see each pause. |
| D3 | `workload/` blan, `-compact-after-load` | One `Compact` at four database sizes, from 20,000 to 160,000 records. |

How it was done:

- **Checked first.** The run started only on AC power, with no browser open, and at least 2 GB of RAM and 3 GB of disk free. It would have stopped if the laptop had gone onto battery. The code was one commit with no local changes.
- **One thing at a time.** 63 steps ran one after another, with a 2 second gap before each.
- **Microbenchmarks ran six times** (`-count=6`). The tables show the `benchstat` median and p-value. `benchstat` needs six samples for its 95% interval.
- **Workloads ran three times, interleaved:** every configuration once, then all of them again, so a slow spell on the machine doesn't land on one configuration. The tables show the median, with the range when the runs differ by more than 20%.
- **Fixed iteration counts.** The sync modes need different ones, because a `SyncInterval` row has to last many periods before it means anything. The benchmark reports this as `sync-periods`. The 10 ms rows lasted about 63 periods, the 100 ms rows about 6.
- **Fills aren't timed.** `Flush` fills a new database with the timer stopped, and fsyncs it so the flush doesn't compete with the disk still writing the log.
- **Compactions are read from `Stats`** once a second. If two finish between two polls, the driver counts the first as unseen. That didn't happen in this run.

## Data

Synthetic. Keys are the 64-character hex SHA-256 of an integer, which is the shape the compiler cache stores. Values are a fixed byte pattern. A 1 MiB flush holds 7,437 records at 64 B values, 953 at 1 KB and 127 at 8 KB, and that count decides how useful a Bloom filter is.

v1.0.3 fixtures were written directly in its on-disk format, since v1.0.3 fsyncs every `Put` and filling hundreds of segments through it would take hours. The real v1.0.3 engine then opened them.

## What it leaves out

- Warm page cache only. Cold reads would be slower.
- One machine, one disk, one OS. fsync cost varies a lot between setups.
- Small databases: a few dozen MiB in October and up to about 180 MiB on disk in December. Read cost grows with segment size, so larger databases will be slower.
- No comparison with other databases.
- The workload driver is closed loop, so under a stall it issues fewer requests than real clients would, and its tail percentiles are a lower bound. It is a reimplementation of YCSB's workload definitions and zipfian generator, not the YCSB tool.
- A max latency of about 20 ms is noise from the machine. In October four `SyncNever` workloads showed it, including the read-only one, and so did the December runs that barely flush.
- The 99% filter stands in for "no filter". There is no switch to turn the filter off.
- No power was cut, so what each sync mode loses in a power cut is reasoned from what fsync promises, not measured.
- December has no workload A run without compaction, so it doesn't show what compaction costs against never compacting. The 16 and 64 MiB memtables never flushed during their workload runs, so those latencies leave the flush out.

## Reproduce

### The October run

```bash
bash bench/run-report.sh
```

It checks that the machine is on AC power with enough free RAM and disk, runs everything (about 20 minutes), and writes a dated directory under `bench/results/`. `DRY_RUN=1` prints the plan without running it.

### The December run

`run-report.sh` doesn't cover this one. It took 29 min 37 s and wrote 8.1 GiB to the drive. Close browsers and plug in first. These are bash commands, run from the repository root:

```bash
export STRATA_BENCH_LEVEL=report STRATA_BENCH_MAX_MB=512
T="go test ./bench/ -run ^\$ -timeout 0 -count=6"

$T -bench 'FsyncFloor/sync=true/size=(100|4096)$' -benchtime=500x
$T -bench 'Put/sync=always/val=1024$' -benchtime=1000x
$T -bench 'Put/sync=never/val=1024$' -benchtime=30000x
$T -bench 'Put/sync=interval/every/val=1024$' -benchtime=30000x
$T -bench 'Batch$' -benchtime=50x
$T -bench 'Flush$/memtable=(256KiB|1MiB|4MiB)' -benchtime=5x
$T -bench 'Flush$/memtable=16MiB' -benchtime=2x
$T -bench 'Flush$/memtable=64MiB' -benchtime=1x
$T -bench 'Recover$' -benchtime=5x
```

Then the workloads. Run this block three times:

```bash
go build -o workload.exe ./bench/workload
W="./workload.exe -threads 4 -dist zipfian -warmup 2s"

for wl in b blan; do
  for mode in always interval never; do
    $W -workload $wl -records 20000 -duration 30s -target-ops 2000 -sync $mode -sync-every 10ms
  done
done
for kb in 256 1024 4096 16384 65536; do
  $W -workload a -records 100000 -duration 30s -target-ops 6000 -memtable-kb $kb -max-write-mb 256
done
$W -workload a -records 20000 -duration 30s -target-ops 6000 -compact-at 8
$W -workload a -records 20000 -duration 30s -target-ops 6000 -auto-compact 8
$W -workload blan -records 20000 -duration 60s -auto-compact 8
for n in 20000 40000 80000 160000; do
  ./workload.exe -workload blan -records $n -warmup 0s -duration 1s -compact-after-load
done
```

The benchmarks and flags are described in [`bench/README.md`](../bench/README.md).
