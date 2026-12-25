//go:build !v1

package bench

import (
	"fmt"
	"os"
	"testing"

	stratakv "github.com/Adityarya11/StrataKV/v2/engine"
)

// What the memtable size costs. A bigger one flushes less often, but each flush
// blocks writers for longer, and a restart replays more log.

const memtableVal = 1024

type memtableSize struct {
	label string
	bytes int
}

func memtableSizes() []memtableSize {
	sizes := []memtableSize{{"256KiB", 256 << 10}, {"1MiB", 1 << 20}}
	if levelName != "smoke" {
		sizes = append(sizes,
			memtableSize{"4MiB", 4 << 20},
			memtableSize{"16MiB", 16 << 20},
			memtableSize{"64MiB", 64 << 20})
	}

	return sizes
}

// recordsUnder is the most records of valSize that fit in a memtable without
// reaching its flush threshold.
func recordsUnder(threshold, valSize int) int {
	return (threshold - 1) / (keySize + valSize + recordOverhead)
}

// fillMemtable writes records in batches of batchSize. With recordsUnder records
// they all stay in the memtable and the log.
func fillMemtable(db *stratakv.DB, records, valSize, batchSize int) error {
	value := valueOf(valSize)
	key := newSeqKey()
	batch := db.NewBatch()

	for i := range records {
		seqKey(key, i)
		if err := batch.Put(key, value); err != nil {
			return err
		}

		if batch.Len() == batchSize {
			if err := batch.Commit(); err != nil {
				return err
			}
		}
	}

	return batch.Commit()
}

// BenchmarkFlush times one Flush of a memtable filled to just under its
// threshold. Each iteration fills a new database with the timer stopped. The
// fill is fsynced, so the flush doesn't compete with the disk still writing the
// log. MB/s counts the records, and B/op is what the flush allocates.
func BenchmarkFlush(b *testing.B) {
	for _, size := range memtableSizes() {
		b.Run(fmt.Sprintf("memtable=%s/val=%d", size.label, memtableVal), func(b *testing.B) {
			records := recordsUnder(size.bytes, memtableVal)
			guardWrites(b, 2*int64(size.bytes)) // the log, then the segment

			b.SetBytes(int64(records * (keySize + memtableVal + recordOverhead)))
			b.ReportAllocs()

			for b.Loop() {
				b.StopTimer()
				flushOnce(b, size.bytes, records)
				b.StartTimer()
			}
		})
	}
}

// flushOnce is called with the timer stopped and runs it only around Flush.
func flushOnce(b *testing.B, memtableBytes, records int) {
	b.Helper()

	const batchSize = 500

	dir, err := os.MkdirTemp(fixtureRoot(b), "flush-")
	if err != nil {
		b.Fatalf("scratch: %v", err)
	}
	defer os.RemoveAll(dir)

	opts := stratakv.DefaultOptions()
	opts.MemTableSize = memtableBytes

	db, err := stratakv.OpenWith(dir, opts)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer db.Close()

	if err := fillMemtable(db, records, memtableVal, batchSize); err != nil {
		b.Fatalf("fill: %v", err)
	}
	if s := db.Stats(); s.Segments != 0 || s.MemTableKeys != records {
		b.Fatalf("after the fill: %d segments and %d buffered keys, want 0 and %d",
			s.Segments, s.MemTableKeys, records)
	}

	b.StartTimer()
	err = db.Flush()
	b.StopTimer()

	if err != nil {
		b.Fatalf("Flush: %v", err)
	}
	if s := db.Stats(); s.Segments != 1 || s.MemTableKeys != 0 {
		b.Fatalf("after Flush: %d segments and %d buffered keys, want 1 and 0",
			s.Segments, s.MemTableKeys)
	}
}

// buildFullLog leaves records in the write-ahead log and no segment. Batches of
// one make the same log as separate Puts.
func buildFullLog(dir string, memtableBytes, records int) error {
	opts := stratakv.DefaultOptions()
	opts.Sync = stratakv.SyncNever
	opts.MemTableSize = memtableBytes

	db, err := stratakv.OpenWith(dir, opts)
	if err != nil {
		return err
	}

	if err := fillMemtable(db, records, memtableVal, 1); err != nil {
		db.Close()
		return err
	}

	return db.Close()
}

// BenchmarkRecover times OpenWith on a database whose log holds a full memtable
// and which has no segments, so it is all log replay. Replay doesn't change the
// log, so every iteration opens the same fixture. The page cache is warm; after
// a real power cut it wouldn't be.
func BenchmarkRecover(b *testing.B) {
	for _, size := range memtableSizes() {
		b.Run(fmt.Sprintf("memtable=%s/val=%d", size.label, memtableVal), func(b *testing.B) {
			records := recordsUnder(size.bytes, memtableVal)

			// there are no segments here; segs only charges the log to the
			// fixture budget
			segs := (size.bytes + segmentTarget - 1) / segmentTarget
			fx := fixtureKey{segs: segs, val: memtableVal, state: "log", variant: size.label}
			dir := fixtureDir(b, fx, func(dir string) error {
				return buildFullLog(dir, size.bytes, records)
			})

			opts := stratakv.DefaultOptions()
			opts.MemTableSize = size.bytes

			b.SetBytes(int64(records * (keySize + memtableVal + recordOverhead)))
			b.ReportAllocs()

			for b.Loop() {
				db, err := stratakv.OpenWith(dir, opts)
				b.StopTimer()

				if err != nil {
					b.Fatalf("open: %v", err)
				}
				if s := db.Stats(); s.Segments != 0 || s.Recovery.RecordsApplied != records {
					b.Fatalf("recovered %d records with %d segments, want %d with 0",
						s.Recovery.RecordsApplied, s.Segments, records)
				}
				if err := db.Close(); err != nil {
					b.Fatalf("close: %v", err)
				}

				b.StartTimer()
			}
		})
	}
}

func TestRecordsUnderStopsOneRecordShortOfAFlush(t *testing.T) {
	const threshold = 64 << 10

	for _, val := range []int{64, memtableVal, 8192} {
		size := keySize + val + recordOverhead
		n := recordsUnder(threshold, val)

		if n*size >= threshold {
			t.Errorf("val=%d: %d records reach the %d byte threshold", val, n, threshold)
		}
		if (n+1)*size < threshold {
			t.Errorf("val=%d: %d records leave room for another one", val, n)
		}
	}

	// a record that lands exactly on the threshold flushes, so it doesn't count
	size := keySize + memtableVal + recordOverhead
	if got := recordsUnder(10*size, memtableVal); got != 9 {
		t.Errorf("threshold of exactly 10 records: got %d, want 9", got)
	}
}
