package engine

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Adityarya11/StrataKV/v2/internal/storage"
)

func TestCompactionCrashDuringCleanupKeepsDeletesDeleted(t *testing.T) {
	// the oldest segment holds a value and the newest holds its tombstone. If
	// cleanup stops partway, the old value must not be readable after a reopen
	const sourceSegments = 3

	for removals := range sourceSegments {
		t.Run(fmt.Sprintf("crash after %d removals", removals), func(t *testing.T) {
			dir := t.TempDir()
			db := openWithDeletedKey(t, dir)

			errCrash := errors.New("simulated crash")
			removed := 0
			db.removeFile = func(path string) error {
				if removed == removals {
					return errCrash
				}
				removed++
				return os.Remove(path)
			}

			if _, err := db.Compact(); !errors.Is(err, errCrash) {
				t.Fatalf("Compact = %v, want the simulated crash", err)
			}

			// the compacted segment plus the sources that were not removed
			want := 1 + sourceSegments - removals
			if got := db.Stats().Segments; got != want {
				t.Errorf("%d segments tracked after the failed removal, want %d", got, want)
			}

			if err := db.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			reopened, err := Open(dir)
			if err != nil {
				t.Fatalf("Open after the crash: %v", err)
			}
			defer reopened.Close()

			if got := reopened.Stats().Segments; got != want {
				t.Fatalf("%d segments after the crash, want %d", got, want)
			}

			value, found, err := reopened.Get([]byte("k"))
			if err != nil {
				t.Fatalf("Get(k): %v", err)
			}
			if found {
				t.Errorf("Get(k) = %q after the crash; the deleted key came back", value)
			}
		})
	}
}

func TestCompactionKeepsUndeletedSegmentsTracked(t *testing.T) {
	// if a source can't be removed, the next compaction must still merge it.
	// Otherwise it purges a tombstone while the old value is still on disk
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := db.Put([]byte("k"), []byte("v1")); err != nil {
		t.Fatalf("Put(k): %v", err)
	}
	if err := db.Flush(); err != nil {
		t.Fatalf("Flush the value: %v", err)
	}
	stuck := db.segments[0].Path()

	// a second segment, because Compact does nothing with only one
	if err := db.Put([]byte("unrelated"), []byte("value")); err != nil {
		t.Fatalf("Put(unrelated): %v", err)
	}
	if err := db.Flush(); err != nil {
		t.Fatalf("Flush the unrelated key: %v", err)
	}

	errInUse := errors.New("file in use")
	db.removeFile = func(path string) error {
		if path == stuck {
			return errInUse
		}
		return os.Remove(path)
	}
	if _, err := db.Compact(); !errors.Is(err, errInUse) {
		t.Fatalf("Compact = %v, want the removal error", err)
	}

	db.removeFile = os.Remove
	if err := db.Delete([]byte("k")); err != nil {
		t.Fatalf("Delete(k): %v", err)
	}
	if _, err := db.Compact(); err != nil {
		t.Fatalf("second Compact: %v", err)
	}
	expectMissing(t, db, "k")
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	files, err := filepath.Glob(filepath.Join(dir, "*.seg"))
	if err != nil {
		t.Fatalf("list segments: %v", err)
	}
	if len(files) != 1 {
		t.Errorf("segments on disk = %v, want only the compacted one", files)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	expectMissing(t, reopened, "k")
}

func expectMissing(t *testing.T, db *DB, key string) {
	t.Helper()

	value, found, err := db.Get([]byte(key))
	if err != nil {
		t.Fatalf("Get(%s): %v", key, err)
	}
	if found {
		t.Errorf("Get(%s) = %q, want it to stay deleted", key, value)
	}
}

// openWithDeletedKey builds three segments: k=v1 in the oldest, an unrelated
// key in the middle one, and k's tombstone in the newest.
func openWithDeletedKey(t *testing.T, dir string) *DB {
	t.Helper()

	db, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := db.Put([]byte("k"), []byte("v1")); err != nil {
		t.Fatalf("Put(k): %v", err)
	}
	if err := db.Flush(); err != nil {
		t.Fatalf("Flush the value: %v", err)
	}

	if err := db.Put([]byte("unrelated"), []byte("value")); err != nil {
		t.Fatalf("Put(unrelated): %v", err)
	}
	if err := db.Flush(); err != nil {
		t.Fatalf("Flush the unrelated key: %v", err)
	}

	if err := db.Delete([]byte("k")); err != nil {
		t.Fatalf("Delete(k): %v", err)
	}
	if err := db.Flush(); err != nil {
		t.Fatalf("Flush the tombstone: %v", err)
	}

	return db
}

// openAutoCompacting opens a database that compacts at compactAfter segments.
// The memtable keeps its default size, so only flushKey adds segments.
func openAutoCompacting(t *testing.T, compactAfter int) *DB {
	t.Helper()

	opts := DefaultOptions()
	opts.CompactAfterSegments = compactAfter

	db, err := OpenWith(t.TempDir(), opts)
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	return db
}

// flushKey writes one key and flushes it into its own segment.
func flushKey(t *testing.T, db *DB, key string) {
	t.Helper()

	if err := db.Put([]byte(key), []byte("value")); err != nil {
		t.Fatalf("Put(%s): %v", key, err)
	}
	if err := db.Flush(); err != nil {
		t.Fatalf("Flush after %s: %v", key, err)
	}
}

// damageOldestSegment flips a byte inside the oldest segment's only record.
// Open wouldn't notice; only the record checksum catches it.
func damageOldestSegment(t *testing.T, db *DB) {
	t.Helper()

	oldest := db.segments[len(db.segments)-1]
	data, err := os.ReadFile(oldest.Path())
	if err != nil {
		t.Fatalf("read segment: %v", err)
	}

	position := bytes.Index(data, []byte("damaged"))
	if position < 0 {
		t.Fatal("the oldest segment does not hold the key to damage")
	}
	data[position] ^= 0xFF
	if err := os.WriteFile(oldest.Path(), data, 0o644); err != nil {
		t.Fatalf("damage segment: %v", err)
	}
}

func TestAutoCompactionRetryWaitsForMoreSegments(t *testing.T) {
	// without the wait, one damaged segment would make every flush re-read the
	// whole database
	const compactAfter = 4
	db := openAutoCompacting(t, compactAfter)

	flushKey(t, db, "damaged")
	flushKey(t, db, "key1")
	flushKey(t, db, "key2")
	damageOldestSegment(t, db)
	flushKey(t, db, "key3")

	stats := db.Stats()
	if stats.AutoCompactionFailures != 1 {
		t.Fatalf("AutoCompactionFailures = %d at %d segments, want 1",
			stats.AutoCompactionFailures, stats.Segments)
	}
	if !errors.Is(stats.AutoCompactionErr, storage.ErrCorrupt) {
		t.Errorf("AutoCompactionErr = %v, want ErrCorrupt", stats.AutoCompactionErr)
	}

	for i := range compactAfter - 1 {
		flushKey(t, db, fmt.Sprintf("waiting%d", i))
		if got := db.Stats().AutoCompactionFailures; got != 1 {
			t.Fatalf("AutoCompactionFailures = %d after %d more flushes, want still 1", got, i+1)
		}
	}

	flushKey(t, db, "retry")
	if got := db.Stats().AutoCompactionFailures; got != 2 {
		t.Errorf("AutoCompactionFailures = %d after %d more flushes, want 2", got, compactAfter)
	}
}

func TestManualCompactionReopensAutoCompaction(t *testing.T) {
	// a source that can't be removed is a failure even though the merge landed.
	// A manual Compact that works clears it, so the next automatic run happens
	// at the normal segment count
	const compactAfter = 4
	db := openAutoCompacting(t, compactAfter)

	errInUse := errors.New("file in use")
	db.removeFile = func(string) error { return errInUse }
	for i := range compactAfter {
		flushKey(t, db, fmt.Sprintf("first%d", i))
	}

	stats := db.Stats()
	if stats.AutoCompactionFailures != 1 || stats.Compactions != 0 {
		t.Fatalf("failures = %d, compactions = %d after a failed removal; want 1 and 0",
			stats.AutoCompactionFailures, stats.Compactions)
	}
	if !errors.Is(stats.AutoCompactionErr, errInUse) {
		t.Errorf("AutoCompactionErr = %v, want the removal error", stats.AutoCompactionErr)
	}

	db.removeFile = os.Remove
	result, err := db.Compact()
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}

	stats = db.Stats()
	if stats.Compactions != 1 {
		t.Errorf("Compactions = %d after a manual one, want 1", stats.Compactions)
	}
	if stats.LastCompaction != result {
		t.Errorf("LastCompaction = %+v, want what Compact returned, %+v", stats.LastCompaction, result)
	}
	if stats.AutoCompactionErr != nil {
		t.Errorf("AutoCompactionErr = %v after a success, want nil", stats.AutoCompactionErr)
	}
	if stats.AutoCompactionFailures != 1 {
		t.Errorf("AutoCompactionFailures = %d, want the count kept at 1", stats.AutoCompactionFailures)
	}

	// one compacted segment is left, so three more reach the trigger
	for i := range compactAfter - 1 {
		flushKey(t, db, fmt.Sprintf("second%d", i))
	}
	stats = db.Stats()
	if stats.Compactions != 2 || stats.Segments != 1 {
		t.Errorf("compactions = %d, segments = %d; want an automatic run to make it 2 and 1",
			stats.Compactions, stats.Segments)
	}
}

func TestCompactWithNothingToMergeIsNotCounted(t *testing.T) {
	db := openAutoCompacting(t, 2)
	flushKey(t, db, "a")
	flushKey(t, db, "b")

	before := db.Stats()
	if before.Compactions != 1 {
		t.Fatalf("Compactions = %d at the trigger, want 1", before.Compactions)
	}

	if _, err := db.Compact(); err != nil {
		t.Fatalf("Compact with one segment: %v", err)
	}

	after := db.Stats()
	if after.Compactions != 1 || after.LastCompaction != before.LastCompaction {
		t.Errorf("a Compact that merged nothing changed the stats: %d compactions, last %+v",
			after.Compactions, after.LastCompaction)
	}
}

func TestFlushOfEmptyMemtableDoesNotCompact(t *testing.T) {
	// the check belongs to a flush that adds a segment. An empty one leaves
	// the count as it was
	dir := t.TempDir()
	db := openWithDeletedKey(t, dir)
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	opts := DefaultOptions()
	opts.CompactAfterSegments = 2
	reopened, err := OpenWith(dir, opts)
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	defer reopened.Close()

	if err := reopened.Flush(); err != nil {
		t.Fatalf("Flush with nothing buffered: %v", err)
	}
	if got := reopened.Stats().Segments; got != 3 {
		t.Errorf("Segments = %d after an empty flush, want the original 3", got)
	}

	flushKey(t, reopened, "new")
	if got := reopened.Stats().Segments; got != 1 {
		t.Errorf("Segments = %d after a real flush, want 1", got)
	}
	expectMissing(t, reopened, "k")
}

func TestCompactionDurationCoversCleanup(t *testing.T) {
	// the sleep is far longer than the 15.6 ms Windows timer tick
	const pause = 100 * time.Millisecond

	db := openWithDeletedKey(t, t.TempDir())
	defer db.Close()
	slept := false
	db.removeFile = func(path string) error {
		if !slept {
			time.Sleep(pause)
			slept = true
		}
		return os.Remove(path)
	}

	result, err := db.Compact()
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if result.Duration < pause/2 {
		t.Errorf("Duration = %v, want it to include the %v cleanup", result.Duration, pause)
	}
}
