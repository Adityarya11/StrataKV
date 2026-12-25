// This is AI generated Code, I recently got Claude Code and hence using it to
// the fullest.

// Package integration tests StrataKV through its public API only, the way an
// application would use it. Tests that need unexported names sit next to the
// code they test.
package integration

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Adityarya11/StrataKV/v2/engine"
)

func open(t *testing.T, dir string) *engine.DB {
	t.Helper()

	db, err := engine.Open(dir)
	if err != nil {
		t.Fatalf("Open(%s): %v", dir, err)
	}

	return db
}

func mustPut(t *testing.T, db *engine.DB, key, value string) {
	t.Helper()

	if err := db.Put([]byte(key), []byte(value)); err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
}

func mustGet(t *testing.T, db *engine.DB, key string) (string, bool) {
	t.Helper()

	value, found, err := db.Get([]byte(key))
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}

	return string(value), found
}

// segments lists the segment files in a data directory.
func segments(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".seg") {
			out = append(out, e.Name())
		}
	}

	return out
}

// fillSegments writes enough data to force at least n memtable flushes.
func fillSegments(t *testing.T, db *engine.DB, n int) {
	t.Helper()

	payload := strings.Repeat("x", 4096)
	for i := range n * 300 {
		mustPut(t, db, fmt.Sprintf("key%05d", i), payload)
	}
}

func TestPutGetDelete(t *testing.T) {
	dir := t.TempDir()
	db := open(t, dir)
	defer db.Close()

	mustPut(t, db, "user:101", "aditya")

	if got, found := mustGet(t, db, "user:101"); !found || got != "aditya" {
		t.Fatalf("Get = %q, %v; want \"aditya\", true", got, found)
	}

	mustPut(t, db, "user:101", "arya")
	if got, _ := mustGet(t, db, "user:101"); got != "arya" {
		t.Errorf("after overwrite Get = %q, want \"arya\"", got)
	}

	if err := db.Delete([]byte("user:101")); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, found := mustGet(t, db, "user:101"); found {
		t.Error("deleted key still reads as present")
	}

	if _, found := mustGet(t, db, "never-written"); found {
		t.Error("absent key reads as present")
	}

	mustPut(t, db, "present", "value")
	for key, want := range map[string]bool{"present": true, "never-written": false} {
		got, err := db.Has([]byte(key))
		if err != nil {
			t.Fatalf("Has(%q): %v", key, err)
		}
		if got != want {
			t.Errorf("Has(%q) = %v, want %v", key, got, want)
		}
	}
}

func TestEmptyKeyRejected(t *testing.T) {
	db := open(t, t.TempDir())
	defer db.Close()

	if err := db.Put(nil, []byte("v")); !errors.Is(err, engine.ErrEmptyKey) {
		t.Errorf("Put(nil) = %v, want ErrEmptyKey", err)
	}
	if _, _, err := db.Get([]byte("")); !errors.Is(err, engine.ErrEmptyKey) {
		t.Errorf("Get(\"\") = %v, want ErrEmptyKey", err)
	}
	if err := db.Delete([]byte("")); !errors.Is(err, engine.ErrEmptyKey) {
		t.Errorf("Delete(\"\") = %v, want ErrEmptyKey", err)
	}
}

// checkOversizedWriteLeftNothing reopens dir after a rejected write to key and
// checks that the database is still healthy. dir must already hold a segment,
// so that Compact has something to merge.
func checkOversizedWriteLeftNothing(t *testing.T, dir, key string) {
	t.Helper()

	db := open(t, dir)
	defer db.Close()

	if _, found := mustGet(t, db, key); found {
		t.Errorf("rejected key %q is present after reopen", key)
	}

	mustPut(t, db, "after", "value")
	if _, err := db.Compact(); err != nil {
		t.Errorf("Compact after a rejected write: %v", err)
	}

	for _, normal := range []string{"before", "after"} {
		if got, found := mustGet(t, db, normal); !found || got != "value" {
			t.Errorf("Get(%q) = %q, %v; want \"value\", true", normal, got, found)
		}
	}
}

func TestOversizedPutRejected(t *testing.T) {
	dir := t.TempDir()
	db := open(t, dir)

	mustPut(t, db, "before", "value")
	if err := db.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// one byte over the limit once the key is counted
	value := make([]byte, engine.MaxRecordSize)
	if err := db.Put([]byte("k"), value); !errors.Is(err, engine.ErrRecordTooLarge) {
		t.Errorf("Put of an oversized record = %v, want ErrRecordTooLarge", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	checkOversizedWriteLeftNothing(t, dir, "k")
}

func TestOversizedBatchPutRejected(t *testing.T) {
	dir := t.TempDir()
	db := open(t, dir)

	mustPut(t, db, "before", "value")
	if err := db.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	batch := db.NewBatch()
	if err := batch.Put([]byte("batched"), []byte("value")); err != nil {
		t.Fatalf("Batch.Put: %v", err)
	}

	value := make([]byte, engine.MaxRecordSize)
	if err := batch.Put([]byte("k"), value); !errors.Is(err, engine.ErrRecordTooLarge) {
		t.Errorf("Batch.Put of an oversized record = %v, want ErrRecordTooLarge", err)
	}
	if got := batch.Len(); got != 1 {
		t.Errorf("Len = %d after a rejected Put, want 1", got)
	}

	// the write staged before the rejected one still commits
	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if _, found := mustGet(t, db, "batched"); !found {
		t.Error("a rejected Put lost the write staged before it")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	checkOversizedWriteLeftNothing(t, dir, "k")
}

func TestOversizedDeleteRejected(t *testing.T) {
	db := open(t, t.TempDir())
	defer db.Close()

	key := make([]byte, engine.MaxRecordSize+1)

	if err := db.Delete(key); !errors.Is(err, engine.ErrRecordTooLarge) {
		t.Errorf("Delete of an oversized key = %v, want ErrRecordTooLarge", err)
	}

	batch := db.NewBatch()
	if err := batch.Delete(key); !errors.Is(err, engine.ErrRecordTooLarge) {
		t.Errorf("Batch.Delete of an oversized key = %v, want ErrRecordTooLarge", err)
	}
	if got := batch.Len(); got != 0 {
		t.Errorf("Len = %d after a rejected Delete, want 0", got)
	}
}

func TestDurabilityAcrossReopen(t *testing.T) {
	dir := t.TempDir()

	db := open(t, dir)
	mustPut(t, db, "persisted", "value")
	mustPut(t, db, "removed", "value")
	if err := db.Delete([]byte("removed")); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened := open(t, dir)
	defer reopened.Close()

	if got, found := mustGet(t, reopened, "persisted"); !found || got != "value" {
		t.Errorf("after reopen Get = %q, %v; want \"value\", true", got, found)
	}
	if _, found := mustGet(t, reopened, "removed"); found {
		t.Error("a delete did not survive the reopen")
	}
}

func TestOpenSurvivesTornWAL(t *testing.T) {
	// a crash mid-Put leaves a record cut off at the end of the log. The
	// database must still open, keep everything before it, and accept new
	// writes. Open used to return an error here.
	dir := t.TempDir()

	db := open(t, dir)
	for i := range 20 {
		mustPut(t, db, fmt.Sprintf("key%02d", i), "value")
	}
	db.Close()

	wal := filepath.Join(dir, "0001.wal")
	info, err := os.Stat(wal)
	if err != nil {
		t.Fatalf("stat WAL: %v", err)
	}
	if err := os.Truncate(wal, info.Size()-5); err != nil {
		t.Fatalf("truncate WAL: %v", err)
	}

	reopened, err := engine.Open(dir)
	if err != nil {
		t.Fatalf("Open after a torn WAL write: %v", err)
	}
	defer reopened.Close()

	survived := 0
	for i := range 20 {
		if _, found := mustGet(t, reopened, fmt.Sprintf("key%02d", i)); found {
			survived++
		}
	}
	if survived < 19 {
		t.Errorf("%d of 20 keys survived; only the torn record should be lost", survived)
	}

	if stats := reopened.Stats(); stats.Recovery.DiscardedBytes == 0 {
		t.Error("Stats does not report the discarded tail")
	}

	mustPut(t, reopened, "after-recovery", "ok")
	if _, found := mustGet(t, reopened, "after-recovery"); !found {
		t.Error("database is not writable after recovery")
	}
}

func TestCompactionMergesAndPurges(t *testing.T) {
	dir := t.TempDir()
	db := open(t, dir)
	defer db.Close()

	fillSegments(t, db, 3)

	// overwrite the first quarter of the keys so the merge has old versions to
	// drop
	payload := strings.Repeat("y", 4096)
	for i := range 225 {
		mustPut(t, db, fmt.Sprintf("key%05d", i), payload)
	}

	mustPut(t, db, "survivor", "keep me")
	mustPut(t, db, "doomed", "delete me")
	if err := db.Delete([]byte("doomed")); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	before := len(segments(t, dir))
	if before < 2 {
		t.Fatalf("only %d segments; the workload did not force enough flushes", before)
	}

	result, err := db.Compact()
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if after := len(segments(t, dir)); after != 1 {
		t.Errorf("%d segments after compaction, want 1", after)
	}
	if result.TombstonesPurged < 1 {
		t.Error("compaction purged no tombstones")
	}
	if result.RecordsWritten >= result.RecordsRead {
		t.Errorf("wrote %d of %d records; compaction reclaimed nothing",
			result.RecordsWritten, result.RecordsRead)
	}

	if got, found := mustGet(t, db, "survivor"); !found || got != "keep me" {
		t.Errorf("Get(survivor) = %q, %v after compaction", got, found)
	}
	if _, found := mustGet(t, db, "doomed"); found {
		t.Error("a purged tombstone let the old value come back to life")
	}

	t.Logf("merged %d segments, %d records in, %d out, %.1f%% of bytes reclaimed",
		result.SegmentsMerged, result.RecordsRead, result.RecordsWritten,
		100*float64(result.BytesBefore-result.BytesAfter)/float64(result.BytesBefore))
}

func TestCompactionRefusesToDestroyData(t *testing.T) {
	// A truncated segment used to go unnoticed: compaction merged what was left,
	// wrote it out and deleted the originals, losing 128 of 600 keys while
	// returning success. It has to stop and leave every source file alone.
	dir := t.TempDir()

	db := open(t, dir)
	fillSegments(t, db, 3)
	db.Close()

	names := segments(t, dir)
	if len(names) < 2 {
		t.Fatalf("only %d segments; need at least 2 to compact", len(names))
	}

	victim := filepath.Join(dir, names[0])
	intact, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read segment: %v", err)
	}

	if err := os.WriteFile(victim, intact[:len(intact)/2], 0o644); err != nil {
		t.Fatalf("truncate segment: %v", err)
	}

	// a truncated segment has no trailer, so Open refuses it
	if _, err := engine.Open(dir); err == nil {
		t.Fatal("Open accepted a database containing a truncated segment")
	}

	// restore the real bytes, then flip one in place. Open can't see this
	// (header and trailer still check out), so Compact has to catch it on the
	// record checksum
	damaged := append([]byte(nil), intact...)
	damaged[64] ^= 0xFF
	if err := os.WriteFile(victim, damaged, 0o644); err != nil {
		t.Fatalf("write segment: %v", err)
	}

	reopened, err := engine.Open(dir)
	if err != nil {
		t.Fatalf("Open with an intact trailer: %v", err)
	}
	defer reopened.Close()

	if _, err := reopened.Compact(); err == nil {
		t.Fatal("Compact reported success over a corrupt segment")
	}

	// every source file must still be on disk. Compact flushes the memtable
	// first, so the segment count can grow; what must not happen is a source
	// going missing
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("a failed compaction removed source segment %s: %v", name, err)
		}
	}
}

func TestReadsSpanMemtableAndSegments(t *testing.T) {
	dir := t.TempDir()
	db := open(t, dir)
	defer db.Close()

	// written first, so it lands in an early segment
	mustPut(t, db, "old-key", "original")
	fillSegments(t, db, 2)

	// overwritten last, so the newest version is still in the memtable
	mustPut(t, db, "old-key", "updated")

	if got, _ := mustGet(t, db, "old-key"); got != "updated" {
		t.Errorf("Get = %q, want \"updated\"; the read path served a stale version", got)
	}

	if err := db.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// both versions are now on disk in different segments, so only
	// newest-first ordering picks the right one
	if got, _ := mustGet(t, db, "old-key"); got != "updated" {
		t.Errorf("after flush Get = %q, want \"updated\"", got)
	}
}

func TestStatsReflectDatabaseShape(t *testing.T) {
	dir := t.TempDir()
	db := open(t, dir)
	defer db.Close()

	mustPut(t, db, "buffered", "value")

	stats := db.Stats()
	if stats.MemTableKeys != 1 {
		t.Errorf("MemTableKeys = %d, want 1", stats.MemTableKeys)
	}
	if stats.Segments != 0 {
		t.Errorf("Segments = %d before any flush, want 0", stats.Segments)
	}

	fillSegments(t, db, 2)

	if stats = db.Stats(); stats.Segments == 0 {
		t.Error("Segments is still 0 after the buffer should have flushed")
	}
	if stats.LegacySegments != 0 {
		t.Errorf("LegacySegments = %d for a freshly created database", stats.LegacySegments)
	}
}

func TestBatchAppliesAllWrites(t *testing.T) {
	dir := t.TempDir()
	db := open(t, dir)
	defer db.Close()

	batch := db.NewBatch()
	for i := range 500 {
		if err := batch.Put(fmt.Appendf(nil, "key%03d", i), []byte("value")); err != nil {
			t.Fatalf("Batch.Put: %v", err)
		}
	}
	if err := batch.Delete([]byte("key000")); err != nil {
		t.Fatalf("Batch.Delete: %v", err)
	}

	if got := batch.Len(); got != 501 {
		t.Errorf("Len = %d, want 501", got)
	}

	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if got := batch.Len(); got != 0 {
		t.Errorf("Len = %d after Commit, want a reset batch", got)
	}

	// the last write to a key wins, as it would with separate writes
	if _, found := mustGet(t, db, "key000"); found {
		t.Error("a delete staged after a put did not win")
	}
	for i := 1; i < 500; i++ {
		if _, found := mustGet(t, db, fmt.Sprintf("key%03d", i)); !found {
			t.Fatalf("key%03d missing after Commit", i)
		}
	}
}

func TestBatchSurvivesReopen(t *testing.T) {
	dir := t.TempDir()

	db := open(t, dir)
	batch := db.NewBatch()
	for i := range 100 {
		if err := batch.Put(fmt.Appendf(nil, "key%03d", i), []byte("value")); err != nil {
			t.Fatalf("Batch.Put: %v", err)
		}
	}
	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	db.Close()

	reopened := open(t, dir)
	defer reopened.Close()

	for i := range 100 {
		if _, found := mustGet(t, reopened, fmt.Sprintf("key%03d", i)); !found {
			t.Fatalf("key%03d did not survive the reopen", i)
		}
	}
}

func TestBatchIsAtomicAcrossACrash(t *testing.T) {
	// a batch is logged as one group with every record but the last marked
	// pending. Cutting the tail simulates a crash mid-write; recovery should
	// apply none of the batch, not a prefix of it
	dir := t.TempDir()

	db := open(t, dir)
	mustPut(t, db, "before", "batch")

	batch := db.NewBatch()
	for i := range 50 {
		if err := batch.Put(fmt.Appendf(nil, "batched%02d", i), []byte("value")); err != nil {
			t.Fatalf("Batch.Put: %v", err)
		}
	}
	if err := batch.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	db.Close()

	wal := filepath.Join(dir, "0001.wal")
	info, err := os.Stat(wal)
	if err != nil {
		t.Fatalf("stat WAL: %v", err)
	}
	// cut into the committing record so the batch has no commit marker
	if err := os.Truncate(wal, info.Size()-10); err != nil {
		t.Fatalf("truncate WAL: %v", err)
	}

	reopened, err := engine.Open(dir)
	if err != nil {
		t.Fatalf("Open after a torn batch: %v", err)
	}
	defer reopened.Close()

	// the write before the batch was committed and must survive
	if _, found := mustGet(t, reopened, "before"); !found {
		t.Error("a committed write before the batch was lost")
	}

	// none of the uncommitted batch may be applied
	for i := range 50 {
		if _, found := mustGet(t, reopened, fmt.Sprintf("batched%02d", i)); found {
			t.Fatalf("batched%02d was applied from a batch that never committed", i)
		}
	}
}

func TestOptionsAreHonoured(t *testing.T) {
	dir := t.TempDir()

	opts := engine.DefaultOptions()
	opts.MemTableSize = 8 << 10 // tiny, so a small workload still flushes
	opts.Sync = engine.SyncNever

	db, err := engine.OpenWith(dir, opts)
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}

	value := make([]byte, 512)
	for i := range 200 {
		mustPut(t, db, fmt.Sprintf("key%03d", i), string(value))
	}

	if stats := db.Stats(); stats.Segments < 2 {
		t.Errorf("Segments = %d; an 8 KiB buffer should have flushed repeatedly", stats.Segments)
	}

	// SyncNever still has to be durable after Close
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened := open(t, dir)
	defer reopened.Close()

	for i := range 200 {
		if _, found := mustGet(t, reopened, fmt.Sprintf("key%03d", i)); !found {
			t.Fatalf("key%03d lost across a clean Close in SyncNever mode", i)
		}
	}
}

func TestInvalidOptionsRejected(t *testing.T) {
	for name, opts := range map[string]engine.Options{
		"zero memtable":     {MemTableSize: 0, FilterFalsePositiveRate: 0.01},
		"negative memtable": {MemTableSize: -1, FilterFalsePositiveRate: 0.01},
		"rate of zero":      {MemTableSize: 1 << 20, FilterFalsePositiveRate: 0},
		"rate of one":       {MemTableSize: 1 << 20, FilterFalsePositiveRate: 1},
		"unknown sync mode": {MemTableSize: 1 << 20, FilterFalsePositiveRate: 0.01, Sync: 99},
	} {
		t.Run(name, func(t *testing.T) {
			// a default nobody asked for would be worse than an error: the caller
			// would get durability they didn't choose
			if _, err := engine.OpenWith(t.TempDir(), opts); !errors.Is(err, engine.ErrInvalidOptions) {
				t.Errorf("OpenWith = %v, want ErrInvalidOptions", err)
			}
		})
	}
}
