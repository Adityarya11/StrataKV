# Decisions

Six design choices in StrataKV, what they cost, and what would change them.

The numbers come from two runs on the same laptop. **December** is
[`bench/results/2026-12-25/SUMMARY.md`](../bench/results/2026-12-25/SUMMARY.md) (v2.1.0) and
**October** is [`bench/results/2026-10-06/SUMMARY.md`](../bench/results/2026-10-06/SUMMARY.md)
(v2.0.0). Every table uses one run only. File names in brackets are raw files from that run,
which stay on my machine. "Arithmetic" marks a figure worked out from measured ones.

### D1: Why a disk round trip on every Put, and what should a cache use?

Status: Decided (Aditya, 2026-12-25)

Problem: `Put` returning nil should mean the write is safe, and only an fsync makes it safe
from a power cut. An fsync takes milliseconds and the rest of a write takes microseconds. A
cache can rebuild what it loses, so it shouldn't have to pay that on every write.

Options:

| Mode | Costs | A power cut or OS crash loses |
| --- | --- | --- |
| `SyncAlways` (default) | one fsync per Put, and reads wait behind it | nothing that was acknowledged |
| `Batch` under `SyncAlways` | one fsync per group; the caller has to collect the group | nothing that was committed |
| `SyncInterval` | a background goroutine; a write that arrives during its fsync waits, and reads wait behind that write | writes from the last `SyncEvery`, plus the time one fsync takes |
| `SyncNever` | nothing extra | everything since the last flush, `Compact` or `Close`, unless the OS wrote it out first |

If only the process dies, none of these modes loses an acknowledged write. The log write has
already been handed to the OS, and the OS outlives the process.
`TestUnsyncedWritesSurviveProcessKill` in `test/integration/sync_test.go` checks this for
`SyncNever` and `SyncInterval`: a child process writes 500 keys and is killed before any
background fsync, and all 500 come back from the log. No test cuts the power. The power-cut
column follows from what fsync promises.

Measured:

One writer, 1 KB values:

| | per record | against `SyncAlways` |
| --- | --- | --- |
| `SyncAlways` | 2.37 ms | |
| `SyncInterval`, 1 ms | 36.8 µs | 64x less |
| `SyncInterval`, 10 ms | 21.0 µs | 113x less |
| `SyncNever` | 20.8 µs | 114x less; no measurable difference from 10 ms (p=0.485) |

`bench/results/2026-12-25/SUMMARY.md`, finding 1.

`Batch` under `SyncAlways`: 2.48 ms per record in a batch of 1, 233 µs in a batch of 10,
41.9 µs in 100 and 21.4 µs in 1000. `bench/results/2026-12-25/SUMMARY.md`, finding 2.

The blan workload, 95% reads and 5% inserts of 256 B, held at 2,000 ops/s:

| | read p99 | read p99.9 | write p99 |
| --- | --- | --- | --- |
| `SyncAlways` | 3.96 ms | 4.88 ms | 7.92 ms |
| `SyncInterval`, 10 ms | 1.76 ms | 3.31 ms | 2.85 ms |
| `SyncNever` | 1.68 ms | 2.25 ms | 1.54 ms |

`bench/results/2026-12-25/SUMMARY.md`, finding 3.

Decision: Keep `SyncAlways` as the default, and run blan on `SyncInterval` with the default
10 ms.

Why:

- The default has to suit someone who hasn't read the options, so it is the mode that doesn't
  lose acknowledged writes.
- blan stores compiler output keyed by a hash of the source. Losing an entry costs one
  recompile, so an fsync per write buys it nothing.
- `SyncAlways` also hurts blan's reads. A Put holds the engine's lock through its fsync, so
  cache lookups queue behind it. Their p99 is 2.4x that of `SyncNever`.
- `SyncInterval` against `SyncNever` is close. Read p99 is nearly the same (1.76 against 1.68
  ms), but write p99 is 1.3 ms worse. In blan that wait falls on a background worker that has
  already marked the job complete (only the health check writes inside a request). In return,
  a power cut loses about 12 ms of writes (10 ms plus a 2.3 ms fsync), which at this
  workload's 103 writes/s is one or two entries. With `SyncNever` it could lose a whole
  memtable, about 3,100 entries of this size. (Arithmetic.)
- 10 ms rather than 1 ms, because an fsync on this disk takes 2.3 ms. A 1 ms period can't be
  met, and it costs 77% more per Put than `SyncNever`.

What would change it:

- blan's write latency starting to matter to a user, or a wish for one less moving part:
  `SyncNever`. It is a reasonable choice for a cache.
- blan storing something it can't recompute: `SyncAlways`, with `Batch` where writes arrive
  together.
- A failed background fsync makes every later write fail until the database is reopened. If
  that ever happened in practice, blan would need to handle it.

### D2: Why 1 MiB, and should it move with traffic?

Status: Decided (Aditya, 2026-12-25)

Problem: The memtable is flushed to a segment when it reaches `MemTableSize`. A small limit
means many flushes and many segments. A big one means longer pauses, more memory, more log
to replay after a crash, and bigger segments to scan. I first took 1 MiB as a convention and
hadn't measured it.

Options:

- Smaller (256 KiB): less memory and faster recovery, but more flushes and more segments.
- Keep 1 MiB.
- Bigger (4 MiB and up): fewer flushes and faster bulk loads, but slower reads.
- Adaptive: move the limit with the write rate. It needs a control loop to write, tune and
  test, and flush pauses and recovery time stop being predictable.

Measured:

Cost of one flush and one recovery, 1 KB values:

| memtable | flush pause | allocated by the flush | recovery |
| --- | --- | --- | --- |
| 256 KiB | 17.3 ms | 1.3 MiB | 1.5 ms |
| 1 MiB | 14.6 ms | 6.2 MiB | 5.2 ms |
| 4 MiB | 27.8 ms | 26 MiB | 19.2 ms |
| 16 MiB | 62.1 ms | 99 MiB | 73.1 ms |
| 64 MiB | 179 ms | 392 MiB | 297 ms |

The 256 KiB and 1 MiB pauses are not measurably different (p=0.240), and the 1 MiB cells are
noisy (±79% flush, ±71% recovery). `bench/results/2026-12-25/SUMMARY.md`, finding 4.

Workload A, half reads and half updates, 100k records of 1 KB, 6,000 ops/s asked for:

| memtable | ops/s reached | read p99 | write p99 | flushes in the run |
| --- | --- | --- | --- | --- |
| 256 KiB | 5,980 | 2.52 ms | 6.54 ms | 286 |
| 1 MiB | 5,995 | 2.33 ms | 3.26 ms | 59 |
| 4 MiB | 4,011 | 4.04 ms | 6.48 ms | 7 |
| 16 MiB | 1,728 | 10.9 ms | 16.4 ms | 0 |
| 64 MiB | 395 | 37.8 ms | 54.9 ms | 0 |

`bench/results/2026-12-25/SUMMARY.md`, finding 5. The 16 and 64 MiB runs never flushed, so
their latencies don't include a flush pause.

Loading those 100k records, writes only, in batches of 500:

| memtable | records/s, median of 3 |
| --- | --- |
| 256 KiB | 33,827 |
| 1 MiB | 60,366 |
| 4 MiB | 135,132 |
| 16 MiB | 178,728 |
| 64 MiB | 193,098 |

`bench/results/2026-12-25/` [`d2-a-mt*-r*.txt`, the `load` line]. A batch of 500 is about
540 KiB, so the 256 KiB row flushes once per batch.

Decision: Keep 1 MiB, fixed, and don't build an adaptive limit.

Why:

- Going smaller gains little. The flush pause doesn't shrink below 1 MiB, and at 256 KiB the
  write p99 doubled. What improves is recovery, by about 4 ms, and memory.
- Going bigger made the mixed workload slower. At 4 MiB it reached two thirds of the target
  load, and at 64 MiB under a tenth. The likely cause is that a segment has no index, so a
  read that passes the Bloom filter scans it, and a bigger memtable writes bigger segments.
  That comes from reading the code. I didn't profile it.
- 4 MiB did have a better write p99.9 than 1 MiB (9.5 against 16.3 ms), which fits its fewer
  flushes, but it was also handling a third less load.
- An adaptive limit would grow under heavy writes. That helps while loading: 4 MiB loaded 2.2x
  faster than 1 MiB. But the bigger segments stay on disk after the burst, and every later
  read that lands on them pays. It would shrink when traffic is light, where there is no pause
  left to save. In the mixed workload 1 MiB already had the best throughput and p99 of the
  five sizes, so there was little left for it to find.
- A program that knows it is bulk loading can set `MemTableSize` itself.

What would change it:

- An index inside segments. Reads would no longer scan, the main cost of a big memtable
  would go, and I would run this again expecting a larger answer.
- A write-only or load-heavy job: set 4 to 16 MiB for that database.
- A different value size or disk. This is 1 KB values on one NVMe laptop with a warm cache.

One limit of the current rule: the memtable counts distinct keys, so overwriting a key
doesn't bring a flush closer, but it does add to the log. A 64 MiB memtable would take about
930 MiB of these zipfian updates to fill, against under 2 MiB for a 1 MiB one
(simulation, `bench/results/2026-12-25/` [`sim-distinct-keys.txt`]). Until it fills, the log keeps
growing and recovery has to replay all of it. That is one more reason not to go big. If a
program only ever rewrites a few hot keys, no size setting bounds the log. It has to call `Flush`.

### D3: How is auto-compaction triggered?

Status: Decided (Aditya, 2026-12-25)

Problem: Every flush adds a segment, and overwritten values and tombstones stay on disk until
a compaction. In v2.0.0 nothing ran one unless the program called `Compact`. Compaction is a
full merge that blocks every read and write, so when it runs matters.

Options:

- After a flush, or on a timer. The segment count only grows at a flush, so checking there
  needs no goroutine and misses nothing, but one unlucky write pays for the merge. A timer
  could wait for a quiet hour, but it needs a goroutine and wakes up when nothing changed.
- By segment count, or by bytes. A count is simple to explain and needs no bookkeeping, but
  it ignores how big the merge will be. Bytes would track the cost, but total bytes don't
  say how much is garbage, and that is what decides whether a merge is worth it.
- Opt-in, or on by default. On by default saves people who forget. Opt-in means nobody gets
  a pause and slower reads they didn't ask for.
- After a failure, retry at the next flush, or wait. Retrying at once would make one damaged
  segment cause a full read of the database at every flush.

Measured:

The pause grows with the database. One manual `Compact`, which runs the same merge code:

| data | segments merged | pause, three runs |
| --- | --- | --- |
| 6.4 MiB | 6 | 50, 52, 57 ms |
| 12.7 MiB | 12 | 74, 79, 81 ms |
| 25.4 MiB | 23 | 151, 151, 161 ms |
| 50.8 MiB | 46 | 313, 322, 383 ms |

`bench/results/2026-12-25/SUMMARY.md`, finding 8.

Automatic costs the same as calling `Compact` at the same threshold: 1,401 against
1,413 ops/s, and read p99 12.3 against 12.0 ms.
`bench/results/2026-12-25/SUMMARY.md`, finding 6.

Reads get slower afterwards. The blan workload, unthrottled, with a threshold of 8, compacted
once in each 60 s run. These are medians of the per-second rows on each side of it, leaving
out the two seconds around the merge:

| run | reads/s before, after | read p50 before, after | read p99 before, after |
| --- | --- | --- | --- |
| 1 | 5,420, 830 | 0.65, 4.65 ms | 1.83, 9.78 ms |
| 2 | 5,328, 878 | 0.68, 4.39 ms | 1.84, 9.39 ms |
| 3 | 5,735, 850 | 0.62, 4.38 ms | 1.75, 9.49 ms |

`bench/results/2026-12-25/` [`d3-blan-r1.csv`, `d3-blan-r2.csv`, `d3-blan-r3.csv`].

What it buys is disk space. On a workload with many overwrites and deletes, one compaction
took 35.6 MiB down to 8.5 MiB. `bench/results/2026-10-06/SUMMARY.md`, finding 6.

Decision: Check after a flush that added a segment, compact when the count reaches
`CompactAfterSegments`, and leave it off by default.

Why:

- A flush is what adds a segment, and the lock is already held at that point. A program
  that wants quiet hours can still call `Compact` from its own timer.
- A count is simple and easy to check. It limits the number of segments and promises nothing
  about the pause. The cost is that the same threshold gets more expensive over time.
  After a merge there is one big segment, so with a threshold of 8 every 7 flushes
  rewrite the whole database. At 50.8 MiB, that rewrites 50.8 MiB for about 7 MiB of new
  data. (Arithmetic.)
- It is off by default because a merge is a pause that grows with the data, and it makes
  point reads slower. It also keeps v2.0.0 programs behaving as they did.
- A failed run doesn't fail the write that triggered it, which is already in a segment. It is
  reported in `Stats`, and the next try waits for another `CompactAfterSegments` segments.
  A successful `Compact` clears the wait.

For blan I would leave it off. Its keys are hashes of the source, so nearly every key is
written once and a merge has almost nothing to reclaim. The merges in the first table wrote
back every record they read. blan would pay for the pause and then for slower reads.

What would change it:

- An index inside segments, so that a merge stops slowing reads down. Then on by default
  would be worth measuring.
- Databases big enough that the pause hurts. That needs a merge of a few segments at a time,
  and then tombstones can't simply be dropped, because an older segment outside the merge may
  still hold the value.
- A count of overwritten and deleted records per segment, which would allow a trigger on
  garbage instead of on the segment count.

### D4: Why no group commit?

Status: Decided (Aditya, 2026-12-25)

Problem: When several goroutines call `Put` at once under `SyncAlways`, each waits for its own
fsync, one after another. Group commit would let them share one.

Options:

- Group commit: concurrent durable Puts share an fsync with no change for the caller. It
  needs a redesign of the locking, described below.
- `Batch`: one fsync for a group the caller puts together. Already there.
- `SyncInterval`: one background fsync for everything written in the period. Already there,
  but not durable when `Put` returns.

Measured:

At 2,000 ops/s, 4 clients, 5% writes, which is about 100 writes/s:

| workload | mode | read p99 | write p99 |
| --- | --- | --- | --- |
| B | `SyncAlways` | 3.29 ms | 7.20 ms |
| B | `SyncInterval`, 10 ms | 1.39 ms | 2.37 ms |
| B | `SyncNever` | 1.26 ms | 1.09 ms |
| blan | `SyncAlways` | 3.96 ms | 7.92 ms |
| blan | `SyncInterval`, 10 ms | 1.76 ms | 2.85 ms |
| blan | `SyncNever` | 1.68 ms | 1.54 ms |

`bench/results/2026-12-25/SUMMARY.md`, finding 3; the write rate is in [`d1-b-*.txt`,
`d1-blan-*.txt`]. The median `SyncAlways` write took 2.58 ms in B and 2.85 ms in blan, about
one fsync. Finding 1 there has a `SyncAlways` Put at
2.37 ms, so one at a time the engine tops out near 420 durable Puts/s (arithmetic).

Decision: Don't build group commit. Use `Batch` when the writes are durable and arrive
together, and `SyncInterval` when a few milliseconds of loss is fine.

Why:

- It isn't a small change. Today a Put holds `db.mu` while it writes the log, fsyncs and
  updates the memtable. To share an fsync, that lock has to be released during the fsync.
  Then another writer could fill the memtable, flush it and reset the log while the first
  Put's record is in the log but not yet in the memtable, and that record would be lost. The
  log and the memtable could also apply two writes to one key in a different order. Both can
  be solved, with a commit queue and a rule for when a flush may run, but that is a new
  concurrency design for the most delicate part of the engine.
- This load has little to share. 100 writes/s at 2.37 ms each keeps the log busy about a
  quarter of the time (arithmetic), so a write would often have nobody to share with. A lone Put
  would still wait for a whole fsync.
- What `SyncAlways` costs here is mostly reads waiting behind the lock: read p99 is 2.6x that
  of `SyncNever` in B and 2.4x in blan. Freeing the lock during the fsync would help with
  that, and `SyncInterval` already removes most of it.
- When durable writes do arrive together, `Batch` gets a record from 2.48 ms down to 41.9 µs
  at 100 per batch. `bench/results/2026-12-25/SUMMARY.md`, finding 2.

What would change it: Many independent goroutines that each need their own write durable
before they continue, at a combined rate near or above 420 writes/s. A server handling
unrelated requests is the usual case. I haven't measured that load, so I would start there.

### D5: Why a hash map memtable, not a skip list?

Status: Decided (Aditya, 2026-12-25)

Problem: The memtable takes every write and answers every read first. LSM engines usually use
a skip list there because it keeps keys sorted. StrataKV uses a Go `map`.

Options:

- Hash map: O(1) reads and writes on average, in the standard library, nothing to write or
  debug. It has no key order.
- Skip list: O(log n) reads and writes, and keys stay sorted, so range scans and sorted
  flushes come easily. I would have to write and test it, because the standard library
  doesn't have one. [Pebble](https://github.com/cockroachdb/pebble/blob/master/mem_table.go)
  and [Badger](https://github.com/dgraph-io/badger/blob/main/memtable.go) both use one.

Measured: I haven't benchmarked a map against a skip list, so O(1) against O(log n) is theory
here. What I have measured is that the time goes elsewhere:

| read that finds its key in a segment, 1 KB values | time |
| --- | --- |
| across 10 segments | 585 µs |
| after merging them into one | 5.6 ms |

`bench/results/2026-10-06/SUMMARY.md`, finding 7.

Decision: Keep the hash map.

Why:

- The API only looks keys up by exact match, so nothing uses an order. The price is that there
  are no range scans, prefix scans or iteration.
- A 1 MiB memtable holds about 950 records of 1 KB. A skip list needs something like 10 to 20
  comparisons to find one, so the gap between the two structures should be small next to a
  segment read of hundreds of microseconds.
- A skip list can let readers and writers in at the same time. StrataKV wouldn't gain from
  that, because `db.mu` already keeps reads out during a write.

The map does have one side effect. A flush writes records in Go's map order, which is random,
so segments are unsorted and a read has to scan. A skip list isn't needed to fix that. The
flush could sort its keys first, which should be cheap for a buffer this small, and then write a
sparse index.

What would change it: Range scans or iteration. Those need the memtable in order while it is
still being written, and sorting it for every scan would be wasteful. Faster point reads alone
wouldn't change it, since sorting at flush is enough for those.

### D6: Why `(value, found, err)` instead of an `ErrNotFound` sentinel?

Status: Decided (Aditya, 2026-12-25)

Problem: A `Get` ends in one of three ways: here is the value, the key isn't there, or the read
failed. v1 returned `(value, bool)`, so a failed read looked like a missing key. The
API has to keep those two apart.

Options:

- `(value, found, err)`: a miss is a normal result and `err` always means trouble. It is one
  more value to handle on every call.
- `(value, err)` with an `ErrNotFound` sentinel: the usual two-value shape, and one error to
  pass up through layers. Every caller has to remember to check for the sentinel.

Three well-known Go stores chose the sentinel:

| Store | Signature | On a miss |
| --- | --- | --- |
| [Pebble](https://pkg.go.dev/github.com/cockroachdb/pebble/v2#DB.Get) | `Get(key []byte) ([]byte, io.Closer, error)` | `ErrNotFound` |
| [Badger](https://pkg.go.dev/github.com/dgraph-io/badger/v4#Txn.Get) | `Get(key []byte) (item *Item, rerr error)` | `ErrKeyNotFound` |
| [goleveldb](https://pkg.go.dev/github.com/syndtr/goleveldb/leveldb#DB.Get) | `Get(key []byte, ro *opt.ReadOptions) (value []byte, err error)` | `ErrNotFound` |

Measured: Nothing. This is about how easy the API is to misuse, and speed doesn't come into it.

Decision: Keep `(value, found, err)`.

Why:

- StrataKV's own user is a cache, where a miss is expected and leads to a compile. That is
  normal control flow, like `value, ok := m[key]` on a map.
- `if err != nil` then means the read itself went wrong (or the key was empty), so log it and
  don't trust the result. No caller needs `errors.Is` to tell a miss from corruption.

The sentinel is just as defensible, because the two designs fail differently when a caller is
careless:

- With a sentinel, forgetting the special case turns a miss into a reported error. That is
  noisy, but it is safe.
- With `found`, forgetting to look at it means using a nil value as if it were real, which is
  quiet. And writing `value, found, _ :=` turns corruption back into a miss.
- In a database where a missing key usually is a problem for the caller, the sentinel is the
  better fit. In Pebble, `Get` already returns an `io.Closer`, so `found` would be a fourth
  value.

What would change it: A v3 where most users keep primary data and pass errors up through
several layers. Changing it inside v2 would break every caller.
