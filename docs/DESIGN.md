# Design

How StrataKV works and why it is built this way. No knowledge of databases is assumed. Terms
are defined where they first appear, and again in the [glossary](#10-glossary).

The code described is v2.1.0. The choices I weighed against alternatives are in
[`DECISIONS.md`](DECISIONS.md), and this page links to them as D1 to D6.

The numbers come from two benchmark runs on the same laptop:

- **December** is [`bench/results/2026-12-25/SUMMARY.md`](../bench/results/2026-12-25/SUMMARY.md),
  run on v2.1.0.
- **October** is [`bench/results/2026-10-06/SUMMARY.md`](../bench/results/2026-10-06/SUMMARY.md),
  run on v2.0.0.

"December, finding 4" means that heading in that file. The two runs shouldn't be compared with
each other. "Arithmetic" marks a figure I worked out and didn't measure.

## The whole thing in one minute

StrataKV is a key-value store that runs inside a Go program. A database is a directory of files.

```
 Put(k, v) ──1──> log file (0001.wal)        so the write survives a crash
           ──2──> memtable (a map in RAM)    so reads can find it
                       │
                       │ 3. at 1 MiB: write it all to a new file, then empty the log
                       v
               segments (*.seg files)        never changed after they are written
                       │
                       │ 4. Compact: merge every segment into one, drop dead records
                       v
                 one segment

 Get(k)    ──> memtable, then the segments from newest to oldest; the first hit wins
```

This is the shape of a log-structured merge tree, or LSM tree: writes are collected in memory,
written out in one go as files that never change, and merged later. "Inspired by" is the honest
phrase here, because the files in a real LSM tree are sorted by key and these aren't.

| Package | Job |
| --- | --- |
| `engine` | the public API, the lock, flushing and compaction |
| `internal/memtable` | the in-memory map |
| `internal/storage` | the record format, the log and the segment files |
| `internal/filter` | the Bloom filter |

## 1. API and data model

### What it is

Keys and values are byte strings. StrataKV never looks inside them. A key has at most one
current value, and the only way to find it is to ask for the exact key.

| Call | What it does |
| --- | --- |
| `Open(dir)`, `OpenWith(dir, opts)` | open a database, creating the directory if needed |
| `Put(key, value)` | store or overwrite |
| `Get(key)` | returns `(value, found, err)` |
| `Has(key)` | `Get` without the value; it does the same work |
| `Delete(key)` | remove |
| `NewBatch()`, then `Put`, `Delete`, `Commit` | several writes that apply together or not at all |
| `Flush()` | write the memtable to a segment now |
| `Compact()` | merge all segments into one |
| `Stats()` | segment count, memtable size, compactions, errors, what recovery found |
| `Close()` | make the log safe on disk and close it |

There are two rules about sizes. A key can't be empty (`ErrEmptyKey`), and a key and its value
together can't be over 64 MiB (`MaxRecordSize`, `ErrRecordTooLarge`). A record of exactly 64 MiB
is accepted.

### How the code does it

- `engine/db.go` has `DB`, `Open`, `OpenWith`, `Put`, `Get`, `Delete`, `Flush`, `Stats` and
  `Close`. `engine/batch.go` has `Batch`. `engine/compaction.go` has `Compact`.
- `engine/options.go` has `Options` and `DefaultOptions`. `Options.validate` rejects bad values
  with `ErrInvalidOptions`. It doesn't swap in a default the caller didn't ask for.
- `Put`, `Delete` and the `Batch` methods check the two size rules before touching the log.
- `OpenWith` loads the segments (`loadSegments`), then opens the log and replays it into an
  empty memtable. It starts the background sync goroutine last, if the mode needs one.

`Close` does not flush. The memtable's contents are already in the log, so the next `Open` gets
them back from there.

### Why it's built this way

- `Get` has three results because there are three outcomes: found, not there, and "the read
  failed". The reasoning, and the case for an `ErrNotFound` error instead, is D6.
- Exact lookups are all the API offers, which is what lets the memtable be a plain map (D5).
- The empty key is banned because the file format needs it. A key length of zero means "these
  bytes are not a record" ([section 3](#3-record-format-checksums-and-recovery)).
- The size limit exists because the decoder has one. Garbage bytes often claim to be a huge
  record, and the decoder has to refuse them before it allocates memory.

### What would break otherwise

- If `Get` hid errors, a damaged file would look like a missing key. A cache would recompute
  and carry on, and nobody would learn that the disk is failing. v1 did this.
- If writes weren't checked against the limit, `Put` would accept a record that can never be
  read back. That was a bug in v2.0.0 ([section 8](#8-the-three-v200-bugs)).

A value returned by `Get` must not be modified. If it came from the memtable, it is the
memtable's own slice, not a copy.

### The numbers

- A `Put` of a 1 KB value takes 2.37 ms in the default mode and 20.8 µs in the fastest one.
  (December, finding 1)
- A `Get` that finds a 1 KB value in one of 10 segments takes 585 µs. (October, finding 7)

## 2. Write path

### What it is

The order of steps for a write, and how much of it is safe when the call returns.

Some terms first:

- The **page cache** is memory the operating system uses to hold file contents. A normal file
  write only copies bytes there. The OS puts them on the disk later, when it likes.
- An **fsync** is a system call that waits until a file's data is really on the disk. It is
  slow.
- The **write-ahead log**, or WAL, is a file that only grows at the end. Every write goes into it
  before anything else happens.

There are two kinds of crash. If only the process dies, the page cache is still there, because it
belongs to the OS. If the machine loses power or the OS crashes, the page cache is gone and only
fsynced data can be relied on.

### How the code does it

`DB.Put` in `engine/db.go` does this:

1. Check the key and the size.
2. Take the write lock `db.mu`.
3. `appendLogLocked` calls `WAL.Append` (`internal/storage/wal.go`), which writes the record to
   the log. In the default mode it also fsyncs.
4. Put the record in the memtable.
5. `maybeFlushLocked` flushes if the memtable has reached its limit.

`Delete` is the same, with a record that says "deleted".

`Options.Sync` picks when the fsync happens:

| Mode | When the log is fsynced | What a power cut can lose |
| --- | --- | --- |
| `SyncAlways` (default) | before every write returns | nothing that was acknowledged |
| `SyncInterval` | every `SyncEvery` (default 10 ms), by a background goroutine, if anything was written | the writes from the last `SyncEvery`, plus the time one fsync takes |
| `SyncNever` | only at a flush, `Compact` or `Close` | everything since the last of those |

None of the modes loses an acknowledged write when only the process dies.
`TestUnsyncedWritesSurviveProcessKill` in `test/integration/sync_test.go` checks this by killing
a real child process. No test cuts the power, so the last column follows from what fsync promises.

A **batch** is a group of writes that apply all together or not at all. `Batch.Commit` hands the
whole group to one `WAL.Append` call, so it is one write and at most one fsync. `Append` sets a
**pending** flag on every record except the last:

```
[ put a | pending ] [ put b | pending ] [ delete c | - ]
                                          the unflagged record commits the group
```

When the log is replayed after a crash, `WAL.replay` holds pending records back until it reads one
without the flag. If the log ends first, it drops them. A single `Put` is a group of one, so its
record has no flag and commits itself. `TestBatchIsAtomicAcrossACrash` cuts the end off a batch
and checks that none of it was applied.

### Why it's built this way

- **Log before memory.** The memtable can be rebuilt from the log. The log can't be rebuilt from a
  memtable that died with the process.
- **One buffer per append.** `Append` builds the whole group in memory and makes one write call,
  which is cheaper and leaves a smaller window for a crash to split it.
- **The pending flag** reuses a spare bit in the record header, so batches needed no new record
  type. Records written without it still mean "committed".
- **Three sync modes**, because a cache and a primary store need different promises. Which one to
  use, and why the default is the slow one, is D1. Why concurrent Puts don't share an fsync is D4.

`SyncInterval` never retries after a failed background fsync. The OS may have thrown away the
pages it couldn't write, so a second fsync could report success without them. Every later write
returns the error, `Stats` shows it in `SyncErr`, and reads keep working until the database is
reopened.

### What would break otherwise

- With memory before log, a failed log write would leave a value that readers can see and a
  restart forgets.
- If a write that failed partway, on a full disk for example, stayed in the log, recovery would
  stop there and drop every later write. `WAL.undoAppend` cuts it off and moves back to where it
  started. `TestFailedAppendKeepsLaterWrites` covers it.
- Without the pending flag, a crash halfway through a batch would apply the first half.
- If the background goroutine cleared its "something was written" flag after the fsync and not
  before, a write landing during the fsync could be forgotten. That is why `syncPeriodically`
  clears it first. `TestSyncIntervalSyncsWriteThatLandsDuringSync` covers this.

### The numbers

One writer, 1 KB values, from December, finding 1:

| Mode | Time per Put |
| --- | --- |
| `SyncAlways` | 2.37 ms |
| `SyncInterval`, 10 ms | 21.0 µs |
| `SyncNever` | 20.8 µs, no measurable difference from 10 ms (p=0.485) |

A small write plus an fsync takes 2.30 ms at the median, so nearly all of a `SyncAlways` Put is
the fsync. (December, finding 1)

Batches under `SyncAlways`, per record: 2.48 ms in a batch of 1, 41.9 µs in a batch of 100 and
21.4 µs in a batch of 1000. (December, finding 2)

## 3. Record format, checksums and recovery

### What it is

How one write looks on disk, how damage is noticed, and what `Open` does with the log after a
crash.

A **checksum** is a small number computed from some bytes and stored next to them. If the bytes
change, the number no longer matches. StrataKV uses CRC-32C, a 32-bit checksum. It catches
accidents such as a flipped bit or a half-finished write. It is no defence against someone
editing the file on purpose.

The log and the segments use the same record layout. Numbers are little-endian, meaning the
lowest byte comes first:

```
+--------+-------+--------+--------+-----+-------+
| crc32c | flags | keyLen | valLen | key | value |
|   4B   |  1B   |   4B   |   4B   |  n  |   m   |
+--------+-------+--------+--------+-----+-------+

flags: bit 0 = deleted, bit 1 = pending
```

The header is 13 bytes and the checksum covers everything after itself. The log file is a 10-byte
header (`STRATAWL` and a version number) followed by records.

### How the code does it

`AppendRecord` and `ReadRecord` in `internal/storage/record.go` write and read one record.
`ReadRecord` ends in one of four ways:

| Result | Meaning |
| --- | --- |
| a record | it was complete and its checksum matched |
| `io.EOF` | the data ended exactly between two records |
| `ErrTorn` | the data ended inside a record |
| `ErrCorrupt` | the record is all there but wrong: a zero key length, a length over 64 MiB, or a checksum that doesn't match |

`WAL.Recover` in `internal/storage/wal.go` replays the log when the database opens:

1. Read records in order and apply each committed one to the memtable.
2. At the first record that is torn or corrupt, stop.
3. Cut the file off after the last committed record.
4. Report what was dropped, in `Stats().Recovery`: `RecordsApplied`, `DiscardedBytes` and
   `TruncationCause`.

A segment is treated differently. A bad record there is an error and nothing is cut off.

A log or segment from before v2 has no header and no checksums. `WAL.recoverLegacy` replays an old
log and rewrites it in the current format, through a temp file and a rename. Old segments stay
readable (`Segment.loadLegacy`) and the first compaction rewrites them.

### Why it's built this way

- **CRC-32C** has its own instruction on amd64 and arm64, and Go's standard library has it.
- **The zero key length marker.** Some filesystems leave a run of zeros at the end of a file after
  a crash. Zeros decode as a record with an empty key. Real keys are never empty, so `ReadRecord`
  can say "this isn't a record" straight away. `TestRecoverZeroFilledTail` covers it.
- **A torn log tail is normal.** The log is being written when the crash happens, so a
  half-finished last record is what a crash looks like. Refusing to open because of it would
  defeat the point of having a log.
- **A damaged segment is not normal.** A segment is fsynced under a temporary name and gets its
  real name only when it is complete. If one is broken, a file that was once fine has changed.
- **Stop at the first bad record.** Records have no marker between them, so the only way to find
  the next one is to trust this one's length, and a bad record's length can't be trusted.

The last point has a cost. Recovery can't tell a torn tail from a flipped bit in the middle of the
log. It treats both as the end, so every record after the damage is dropped, even good ones. It
does report the number of bytes.

### What would break otherwise

- Without checksums, a flipped bit would be served as data. `TestRecoverDetectsBitFlip` checks
  that it isn't.
- If a torn tail were an error, one crash would make the database impossible to open. v1 did
  that ([section 8](#8-the-three-v200-bugs)).
- If a damaged segment were cut off the way the log is, reads would return "not found" for keys
  that were safely stored, or an older value from another segment.

### The numbers

Recovery replays the whole log, and the log is emptied at each flush, so a bigger memtable means
a slower start after a crash. With 1 KB values it takes 5.2 ms for a full 1 MiB memtable and
297 ms for 64 MiB. The 1 MiB figure is noisy (±71%). (December, finding 4)

I haven't measured the checksum by itself.

## 4. Memtable and flushing

### What it is

The **memtable** holds recent writes in memory. When it reaches a size limit, a **flush** writes
all of it to a new file, called a **segment**, and empties the log.

A **tombstone** is a record that says "this key was deleted". It is needed because older segments
can't be changed. If one of them still holds the key, something newer has to say it is gone.

### How the code does it

`internal/memtable/memtable.go` is a Go `map[string]Entry`, where an `Entry` is a value or a
tombstone.

- **Size accounting.** `replace` keeps a running total: key length, value length and 13 bytes of
  record header for each entry. An overwrite takes the old entry's size off first. The total
  estimates what a flush will write. Go's own memory use is higher.
- **Threshold.** After each write, `maybeFlushLocked` flushes if the total is at or over
  `MemTableSize` (default 1 MiB). The check runs after a whole write, so one large value or batch
  can push the memtable past the limit before it is flushed.
- **Lookup.** `Lookup` returns the entry and whether the memtable knows the key at all, so a
  tombstone and "never heard of it" are different answers.

`DB.flushLocked` in `engine/db.go` does this, in this order:

1. Copy the memtable (`Export`), tombstones included. If it is empty, stop.
2. Pick a name (`nextSegmentName`).
3. `storage.WriteSegment` writes `<name>.seg.tmp`, fsyncs it, closes it and renames it to
   `<name>.seg`.
4. Open the new segment, which checks its header, trailer and filter, and add it to the
   in-memory list.
5. Clear the memtable.
6. Empty the log (`WAL.Reset`).

A **rename** either happens or it doesn't. No reader ever sees a file with the final name and half
the contents.

What a crash of the process leaves at each point:

| Crash | On disk | Next `Open` |
| --- | --- | --- |
| before the rename | the full log, and maybe a `.tmp` file | ignores the `.tmp` file and replays the log |
| after the rename, before the log is emptied | the segment and the log, holding the same records | loads both; replaying the same values again changes nothing |
| while the log is being emptied | the segment, and an empty log | loads the segment and writes a new log header |

**Names.** A segment's name is a 20-digit number, its **sequence**: the current time in
nanoseconds, or one more than the last sequence used if that is larger. A higher number is newer.

### Why it's built this way

- **A hash map** because lookups are by exact key. A sorted structure would allow range scans,
  which the API doesn't have (D5).
- **1 MiB, fixed.** I took it as a convention at first and then measured five sizes. The result,
  and why it doesn't adapt to traffic, is D2.
- **Segment first, log second.** For a moment the data is in two places. The other order would have
  a moment where it is in none.
- **`max(now, last+1)`** because the Windows clock this was built on ticks about every 15.6 ms.
  Two quick flushes could get the same time.

### What would break otherwise

- If `Export` skipped tombstones, a deleted key would come back at the next flush.
- If the read path asked "is there a value?" and not "do you know this key?", a deletion in the
  memtable would be ignored and an older segment would answer with the old value. v1's `Get` had
  this problem. That is why the read path uses `Lookup`.
- If two segments got the same name, the second would replace the first.
- If the log were emptied before the segment was safe, a crash in between would lose the whole
  memtable.

There is one oddity for callers. A flush runs inside the `Put` that triggered it, so if the flush
fails, that `Put` returns an error even though its own write was stored.

### The numbers

1 KB values, from December, finding 4:

| Memtable | Flush pause | Memory allocated by the flush |
| --- | --- | --- |
| 256 KiB | 17.3 ms, no measurable difference from 1 MiB (p=0.240) | 1.3 MiB |
| 1 MiB | 14.6 ms (±79%, noisy) | 6.2 MiB |
| 4 MiB | 27.8 ms | 26 MiB |
| 64 MiB | 179 ms | 392 MiB |

With 1 KB values and 64-byte keys, a 1 MiB memtable holds about 950 records. (Arithmetic:
1,048,576 / (64 + 1024 + 13).)

On a half-read, half-update workload, 1 MiB had the best throughput and p99 of five sizes: 5,995
operations a second out of 6,000 asked for, against 4,011 at 4 MiB. (December, finding 5)

Only distinct keys count towards the limit. Overwriting the same few keys makes the log grow
without ever triggering a flush. D2 has the details.

## 5. Segments, the read path and the Bloom filter

### What it is

A **segment** is one flushed memtable, in a file that never changes. A read may have to look in
several of them, so each has a **Bloom filter**: a small summary in memory that answers "is this
key in here?" with "definitely not" or "maybe".

### How the code does it

The file layout, in `internal/storage/segment.go`:

```
[ "STRATASG" 8B | version 2B ]    header
[ record ] [ record ] ...         the data, in no particular order
[ Bloom filter ]
[ trailer, 28B ]                  filter offset 8B | filter length 4B | record count 4B
                                  | crc32c 4B | "STRATAFT" 8B
```

The **trailer** is the last thing in the file, so a file with a good trailer was completely
written. Its checksum covers the trailer's own fields and the filter. Records have their own
checksums.

Opening a segment (`OpenSegment`) reads the header, the trailer and the filter, and no records.
So damage inside a record isn't noticed at `Open`. It is noticed when something reads that record.

`DB.Get` in `engine/db.go`:

1. Ask the memtable, with `Lookup`. If it knows the key, that is the answer, even if the answer is
   "deleted".
2. Go through the segments from newest to oldest. For each, ask the filter (`MightContain`) and
   skip the segment on "definitely not".
3. On "maybe", `Segment.Get` opens the file and reads records from the start until it finds the
   key. It checks each record's checksum on the way.
4. The first hit is the answer. A tombstone means "not found". A read error is returned as an
   error.

Newest first works because the newest segment holding a key holds its latest version.
`loadSegments` sorts the list by the number parsed from the name.

**How the Bloom filter works** (`internal/filter/bloom.go`). It is an array of `m` bits, all zero
at first. To add a key, turn it into `k` positions with a hash function (a function that maps any
bytes to a number that looks random) and set those bits. To check a key, look at its `k`
positions. If any bit is zero, the key was never added. If all are set, it probably was, but other
keys may have set those bits. That is a **false positive**.

`NewOptimal` picks the size from the number of keys `n` and the wanted false-positive rate `p`:

```
m = -n * ln(p) / (ln 2)^2      bits
k = (m / n) * ln 2             positions per key
```

At the default 1% that is about 9.6 bits and 7 positions per key. For the 950 records of a 1 MiB
segment of 1 KB values, the filter is about 1.1 KiB. (Arithmetic.) No filter is smaller than 512
bits or larger than 2^28 bits (32 MiB), and `k` is at most 16.

**Why h2 is odd.** Computing 7 separate hashes would be slow. `seeds` computes one 64-bit hash
(FNV-1a) and splits it into two 32-bit halves, `h1` and `h2`. Position number `i` is then:

```
(h1 + i * h2) mod m
```

So `h2` is the step between positions, and a bad step visits the same bits again. With `m` = 512
and `h2` = 256 there are only two positions, however many are asked for. With `h2` = 0 there is
one. Fewer positions means a weaker check and more false positives. `seeds` sets the lowest bit of
`h2`, so it is always odd. That rules out zero and every step that shares a factor of 2 with `m`.
It matters most when `m` is a power of two, like the 512-bit minimum, where an odd step visits
every position before it repeats. For other sizes an odd step can still share a factor such as 3
with `m`, but then it repeats only after `m`/3 positions, and a key uses at most 16. Bad steps are
rare for a random `h2` anyway, so this is a cheap guard. I haven't measured it by itself.

### Why it's built this way

- **Segments never change**, so a reader needs no protection from a half-made edit, and a crash
  can't damage old data.
- **The filter is stored in the file.** Otherwise every `Open` would have to read every record to
  build it again.
- **The filter is sized from the real key count**, which is known at the moment a segment is
  written.
- **There is no index**, meaning nothing says where in the file a key is. Records are written in
  Go's map order, which is random, so a read has to scan. This is the engine's main weakness. The
  usual fix is to sort the keys at flush and store a sparse index, which is every Nth key and its
  position. That changes the file format, so v2.1.0 left it out.

### What would break otherwise

- If names were compared as text, `9.seg` would sort as newer than `10.seg` and reads would return
  old values. Current names are padded with zeros, but v1's weren't, so the code parses the number.
- If a filter ever said "no" for a key it holds, that key would vanish. A damaged filter could do
  that, which is why the trailer's checksum covers it and `filter.Unmarshal` checks its length.
- With a filter that is too small, every bit ends up set and it says "maybe" to everything. v1 had
  that bug ([section 8](#8-the-three-v200-bugs)).

### The numbers

All from October:

- With a working 1% filter, looking up a missing key is 96 to 132 times faster than with a
  saturated one at 64 B and 1 KB values, and 23 to 27 times faster at 8 KB. (Finding 5)
- `Open` takes 0.37 ms with 1 segment, 1.4 ms with 10, and 2.7 to 2.9 ms with 25, whatever the
  value size. (Finding 3)
- At 8 KB values, 5 of the read configurations were slower than in v1.0.3, by 45% to 172%. The
  likely cause is that v2 reads and checksums every value it passes, where v1 skipped over them.
  That comes from reading the code. I didn't profile it. (Finding 4)

## 6. Compaction

### What it is

Segments pile up, and they hold values that were overwritten and tombstones for keys that are
gone. **Compaction** reads all the segments, keeps the newest version of each key, writes one new
segment and deletes the old ones. A compaction that reads every segment is a **full merge**, and
this is the only kind StrataKV has.

### How the code does it

`DB.Compact` in `engine/compaction.go` takes the write lock and calls `compactLocked`, which times
and counts the run. The work is in `mergeSegmentsLocked`:

1. Flush the memtable, so it is part of the merge. With fewer than two segments, stop.
2. Read every segment, oldest first, into one map. Newer records overwrite older ones. If any
   read fails, **abort**: return the error and touch nothing.
3. Drop the tombstones.
4. Write what is left with `WriteSegment` (temp file, fsync, rename).
5. **Verify** it by opening it. If that fails, delete the new file and keep the sources.
6. Point the in-memory list at the new segment and delete the sources, oldest first.

If a source can't be deleted, step 6 stops there. The files that remain go back into the list, so
the next compaction reads them again. `Compact` returns an error in that case, but the merge itself
stands.

**The automatic trigger.** `Options.CompactAfterSegments` is 0 by default, which means off.
Otherwise `flushAndCheckLocked` checks the segment count after a flush that added a segment, and
`maybeCompactLocked` compacts when the count has reached the option's value. The write that caused
the flush waits for it. A failure doesn't fail that write. It goes to `Stats`
(`AutoCompactionFailures`, `AutoCompactionErr`), and the next attempt waits until that many more
segments exist.

### Why it's built this way

**Why it is safe to drop tombstones.** A tombstone exists to hide an older value in another
segment. A full merge reads every segment, so when it finishes no older value is left anywhere. A
merge of only some segments couldn't drop them, because an older segment outside the merge might
still hold the value.

**Why the oldest goes first.** Say the oldest segment has `k = v1` and the newest has `k`'s
tombstone. The merged segment has nothing about `k`. A crash partway through the deletes leaves:

```
newest deleted first:  [merged] [k = v1]              k is back
oldest deleted first:  [merged] [k's tombstone]       k is still deleted
```

Going oldest first, a value is always gone before the tombstone that hides it.

**Why it reads everything before deleting anything.** The old copy is only given up once the new
one is on disk and has been opened successfully.

Why the trigger is a segment count checked at a flush, and why it is off by default, is D3.

### What would break otherwise

- Deleting newest first brings deleted keys back after a badly timed crash.
  `TestCompactionCrashDuringCleanupKeepsDeletesDeleted` stops the cleanup at each point.
- Forgetting a source that couldn't be deleted does the same thing later on.
  `TestCompactionKeepsUndeletedSegmentsTracked` covers it.
- Carrying on after a read error would delete the only good copy of the records that weren't
  read. `TestCompactionRefusesToDestroyData` covers it.
- Without the wait after a failure, one damaged segment would make every flush read the whole
  database again. `TestAutoCompactionRetryWaitsForMoreSegments` covers it.

**Reads get slower after a compaction.** A read opens the one segment the
filter points to and scans about half of it. With ten 1 MiB segments that is a scan of a 1 MiB
file. After the merge it is a scan of a 10 MiB file. In most LSM engines a merge speeds reads up,
because their files are sorted and have an index. Here the reasons to compact are disk space and
the number of segments.

### The numbers

A read that finds its key, 1 KB values, 10 segments: 585 µs before a merge and 5.6 ms after.
(October, finding 7)

One compaction of data with many overwrites and deletes: 35.6 MiB down to 8.5 MiB, in 66 to 85 ms.
The saving depends entirely on how much of the data is dead. (October, finding 6)

The pause grows with the database, from December, finding 8:

| Data | Segments merged | Pause, three runs |
| --- | --- | --- |
| 6.4 MiB | 6 | 50, 52, 57 ms |
| 25.4 MiB | 23 | 151, 151, 161 ms |
| 50.8 MiB | 46 | 313, 322, 383 ms |

A merge needs memory for at least twice the live data: every surviving record, plus the new
segment, which is built in memory before it is written. (From the code, not measured.)

## 7. Concurrency

### What it is

Which calls can run at the same time, and what waits for what. Many goroutines (Go's lightweight
threads) can use one `DB`. A `Batch` belongs to one goroutine at a time.

### How the code does it

`DB` has one lock, `db.mu`, a `sync.RWMutex`. Such a lock can be held by many readers together or
by one writer alone.

| Holds it shared | Holds it alone |
| --- | --- |
| `Get`, `Has`, `Stats` | `Put`, `Delete`, `Batch.Commit`, `Flush`, `Compact`, `Close` |

A writer keeps the lock for the whole call, including the fsync, any flush, and any compaction.
No other call runs in that time, which is called **stop-the-world**. In Go, a waiting writer also
blocks readers that arrive after it, so one slow write is felt by reads too.

**The sync goroutine.** Under `SyncInterval` there is one background goroutine,
`syncPeriodically`. On every tick it checks an atomic flag, `unsynced`, and fsyncs the log if the
flag was set. The details that matter:

- It never takes `db.mu`. `Close` holds `db.mu` while it waits for this goroutine to end, so taking
  it would leave each waiting for the other for ever.
- It does take the log's own lock (`WAL.mu`) for the length of the fsync. A write that arrives then
  waits for it. That write already holds `db.mu`, so reads wait behind it.
- Its error has a separate small lock, `syncErrMu`.
- It starts after recovery, because recovering a v1 log replaces the open file.

In the other modes StrataKV starts no goroutines.

### Why it's built this way

One lock is easy to reason about: a write is either completely done or hasn't started, for every
reader. The memtable, the log and the segment list always agree. The cost is that slow writes hold
up reads. Sharing an fsync between writers, or flushing in the background, would mean releasing the
lock partway through a write, and D4 goes through what that would take.

### What would break otherwise

- Without the lock around the log write and the memtable update together, two writes to one key
  could reach the log in one order and memory in the other. A restart would then change the
  answer.
- If another writer could flush between those two steps, it would empty the log while the first
  record was in the log and not yet in the memtable. That record would be lost.
- If `Close` didn't wait for the goroutine, it could return nil before the last background fsync
  had reported a failure, and the goroutine could go on to fsync a closed file.

`TestSyncIntervalWithConcurrentWritersAndFlushes` runs four writers with 1 ms syncs, small flushes
and automatic compaction together, and checks that nothing goes missing.

### The numbers

A cache-like workload, 95% reads, 2,000 operations a second, from December, finding 3:

| Mode | Read p99 | Write p99 |
| --- | --- | --- |
| `SyncAlways` | 3.96 ms | 7.92 ms |
| `SyncInterval`, 10 ms | 1.76 ms | 2.85 ms |
| `SyncNever` | 1.68 ms | 1.54 ms |

Only 5% of the operations are writes, and holding the lock through their fsync still makes the
read p99 2.4 times that of `SyncNever`.

Everything also waits for a compaction. An automatic one on workload A (half reads, half updates)
took 84 to 99 ms, and the slowest read took 116 ms (median of three runs). (December, finding 6)

## 8. The three v2.0.0 bugs

These are the three bugs in v1 that v2.0.0 was released to fix. They have one cause in common: the
code couldn't tell "nothing is there" from "something went wrong".

### A half-written log record made the database impossible to open

- **Symptom:** after a crash in the middle of a `Put`, `Open` returned an error every time. All the
  data was still there, and none of it could be reached.
- **Cause:** v1's `WAL.Recover` returned any read error except a clean end of file. A record cut
  short at the end of the log is not a clean end, and it is exactly what a crash leaves.
- **Fix:** recovery stops at the first record it can't read, cuts the log off there, keeps
  everything before it, and reports what it dropped. Checksums let it recognise a bad record.
  (`WAL.replay` in `internal/storage/wal.go`)
- **Test:** `TestRecoverTornTail` tries every cut from 1 to 12 bytes. `TestOpenSurvivesTornWAL`
  does it through the public API.

### Compaction deleted data and reported success

- **Symptom:** `Compact` returned no error, and keys were gone.
- **Cause:** v1's `ReadSegment` returned success when a segment ended inside a record's header or
  key. The merge took the short segment as the whole one, wrote the result and deleted the
  originals. v1 could also produce such a file itself, because it wrote segments directly under
  their final name.
- **Fix:** every record has a checksum, and every segment has a trailer that shows it was finished.
  Any read error stops the compaction before a file is deleted. New segments are written to a temp
  file and renamed. (`Segment.ForEach` and `WriteSegment` in `internal/storage/segment.go`,
  `mergeSegmentsLocked` in `engine/compaction.go`)
- **Test:** `TestCompactionRefusesToDestroyData` cuts a segment in half and checks that `Open`
  refuses it. Then it flips one byte, which `Open` can't see, and checks that `Compact` fails and
  every source file is still there.

### Bloom filters stopped filtering

- **Symptom:** reads opened nearly every segment, as if there were no filter.
- **Cause:** every segment got a filter of 10,000 bits and 3 positions, whatever its size. The
  standard estimate for that filter's false-positive rate, `(1 - e^(-3n/10000))^3`, gives 34% at
  4,000 keys and 86% at 10,000. (Arithmetic.) A 1 MiB segment of small values holds thousands of
  keys.
- **Fix:** `NewOptimal` sizes the filter from the number of keys, and the filter is saved in the
  segment. v1.0.4 already had `NewOptimal` and the odd `h2`, but segments went on using the fixed
  size until v2.0.0. (`internal/filter/bloom.go`, `writeSegmentTo` in
  `internal/storage/segment.go`)
- **Test:** `TestOptimalSizingHoldsTargetRate` measures the rate from 100 to 50,000 keys.

### And the six that v2.0.0 still had

Found later and fixed in v2.1.0:

| Symptom | Cause | Fix | Test |
| --- | --- | --- | --- |
| a deleted key came back after a crash during `Compact` | sources were deleted newest first, so a tombstone could go before the value it hid | delete oldest first | `TestCompactionCrashDuringCleanupKeepsDeletesDeleted` |
| a deleted key came back if `Compact` hadn't been able to delete an old file | the file was dropped from the list, so the next merge left it out and still dropped the tombstone | keep it in the list | `TestCompactionKeepsUndeletedSegmentsTracked` |
| `Put` accepted a record over 64 MiB that couldn't be read back, and once flushed it made every `Compact` fail | the limit was only checked when reading | check when writing too | `TestOversizedPutRejected`, `TestOversizedBatchPutRejected`, `TestOversizedDeleteRejected` |
| writes made after a failed log write were gone after a restart, although they had returned nil | the partial record stayed in the log and recovery stops at the first bad record | cut it off when the write fails | `TestFailedAppendKeepsLaterWrites`, `TestFailedResetKeepsLaterWrites` |
| after upgrading a v1 log, the first flush failed, and on Linux later writes were gone after a restart | the upgraded log was reopened in append-only mode, where the header can't be rewritten | open it normally | `TestResetAfterMigrationKeepsLogUsable` |
| on a 32-bit build, reads could return an old value | segments were sorted by a 64-bit difference squeezed into a 32-bit `int`, which overflows when they are more than about 2 seconds apart | compare the two numbers instead of subtracting | `TestSegmentsFarApartKeepTheirOrder` (fails only with `GOARCH=386`) |

## 9. What StrataKV doesn't do, and why

| It doesn't | Because |
| --- | --- |
| scan ranges or prefixes, or list keys | the memtable is a hash map and segments are unsorted (D5) |
| index its segments | it needs a new file format; most of the read costs above come from this |
| share an fsync between concurrent Puts (group commit) | it needs a new locking design; `Batch` and `SyncInterval` cover the cases I have (D4) |
| change the memtable size by itself | 1 MiB did best of the sizes I measured (D2) |
| merge a few segments at a time | tombstones couldn't simply be dropped any more (D3) |
| compact by default | a compaction is a pause, and reads are slower afterwards (D3) |
| expire or evict old entries | it doesn't know which entries still matter; the program has to call `Delete` |
| run transactions beyond one `Batch`, or keep snapshots | reads see the latest state only, which is what one lock gives for free |
| stop two processes from opening one directory | there is no file lock, so they would overwrite each other's log; keep it to one process |
| talk over a network | it is a library; put a server in front of it if you need one |
| compress or encrypt | values are stored as given; the program can do either before `Put` |

### Gaps I know of

These are weaknesses in the current code, not choices.

- **A failed fsync isn't undone.** A `Put` whose fsync failed returns an error, but its record is
  already in the log and may be back after a restart.
- **A damaged log header loses the log.** If any of the first 8 bytes change, the file looks like a
  v1 log. Nothing in it parses, so it is rewritten empty. `Stats().Recovery` reports the dropped
  bytes.
- **An empty `.seg` file is accepted** as a v1 segment with no records. A current segment cut to
  any other length is rejected.
- **Leftover `.tmp` files are ignored and never removed.** They are safe to delete by hand while
  the database is closed.
- **Power loss on Windows during a rename is untested.** Elsewhere `syncDir` asks the OS to make
  the rename itself durable. Windows has no such call for a directory. If the rename were lost
  after the log had been emptied, the flushed data would be left in a `.tmp` file that `Open`
  ignores.

## 10. Glossary

- **fsync:** a system call that waits until a file's data is on the disk. About 2.3 ms on my
  laptop. (December, finding 1)
- **Page cache:** memory where the operating system keeps file contents. Writes land there first.
  It survives a process crash, but not a power cut.
- **WAL (write-ahead log):** the file every write goes to first. It is replayed at `Open`.
- **Memtable:** the in-memory map of recent writes.
- **Flush:** writing the memtable to a new segment and emptying the log.
- **Segment:** a file of records that never changes after it is written.
- **Tombstone:** a record that says a key was deleted, so that older values stay hidden.
- **Compaction:** merging segments into one and dropping overwritten values and tombstones.
- **Bloom filter:** a small summary of a segment's keys. It answers "definitely not here" or "maybe
  here".
- **Amplification:** doing more work than the request itself needs.
  - *Read amplification:* reading more than the value asked for. Here it is the records scanned on
    the way to the right one.
  - *Write amplification:* writing the same data more than once: to the log, to a segment, and
    again at each compaction.
  - *Space amplification:* files larger than the live data, because of overwritten values and
    tombstones.
- **p50, p99, p99.9:** percentiles of latency (how long one operation takes). A p99 of 4 ms means
  99 of 100 operations took 4 ms or less. p50 is the median, the typical case. The high ones show
  the bad moments, which an average hides.
- **benchstat:** a tool from the Go team that compares benchmark runs. It shows medians, the spread
  (the ± figure) and a **p-value**: how likely a difference this large would be if there were no
  real difference. Below 0.05 is usually taken as real. Above that, I say "no measurable
  difference".
- **64 B, 1 KB, 8 KB values:** the value sizes used in the benchmarks. Keys are always 64 bytes, the
  length of a SHA-256 hash written in hex. Segments stay at about 1 MiB, so the value size decides
  how many records are in one: about 7,400 at 64 B, 950 at 1 KB and 130 at 8 KB. (Arithmetic.)
