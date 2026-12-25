package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Adityarya11/StrataKV/v2/internal/memtable"
	"github.com/Adityarya11/StrataKV/v2/internal/storage"
)

// CompactionResult is what a Compact call did.
type CompactionResult struct {
	SegmentsMerged   int
	RecordsRead      int // overwritten versions and tombstones included
	RecordsWritten   int // what survived; the difference is what was reclaimed
	TombstonesPurged int

	BytesBefore int64
	BytesAfter  int64

	// Duration is the whole call, including the initial flush. It starts once
	// the write lock is held, so it is how long other callers were blocked.
	Duration time.Duration
}

// Compact merges every segment into one. It keeps the newest version of each
// key and drops tombstones. Dropping them is only safe because this is a full
// merge: every segment that could hold an older value is merged in the same
// pass.
//
// If a merged segment can't be deleted, Compact returns an error but the merge
// still stands. The files left behind stay part of the database, and the next
// Compact merges them again and retries the deletes.
//
// It holds the write lock the whole time, so reads and writes wait. With fewer
// than two segments there is nothing to merge, and the call isn't counted in
// Stats.
func (db *DB) Compact() (CompactionResult, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	return db.compactLocked()
}

// maybeCompactLocked compacts if there are enough segments. A failure goes to
// Stats and not to the caller, whose write is already durable. Caller holds
// db.mu.
func (db *DB) maybeCompactLocked() {
	threshold := db.opts.CompactAfterSegments
	if threshold == 0 {
		return
	}
	if len(db.segments) < max(threshold, db.autoCompactRetryAt) {
		return
	}

	if _, err := db.compactLocked(); err != nil {
		db.autoCompactionFailures++
		db.autoCompactionErr = err

		// without this wait, one damaged segment would make every flush
		// re-read the whole database
		db.autoCompactRetryAt = len(db.segments) + threshold
	}
}

// compactLocked runs one compaction, times it and records a success. Caller
// holds db.mu.
func (db *DB) compactLocked() (CompactionResult, error) {
	start := time.Now()
	result, err := db.mergeSegmentsLocked()
	result.Duration = time.Since(start)

	if err != nil {
		return result, err
	}
	if result.SegmentsMerged == 0 {
		return result, nil
	}

	db.compactions++
	db.lastCompaction = result
	db.autoCompactionErr = nil
	db.autoCompactRetryAt = 0

	return result, nil
}

// mergeSegmentsLocked is the compaction itself. It calls flushLocked directly,
// so its own flush can't start another compaction. Caller holds db.mu.
func (db *DB) mergeSegmentsLocked() (CompactionResult, error) {
	var result CompactionResult

	// flush first so the memtable is part of the merge
	if err := db.flushLocked(); err != nil {
		return result, fmt.Errorf("flush before compaction: %w", err)
	}

	if len(db.segments) < 2 {
		return result, nil
	}

	// oldest first so newer records overwrite older ones (db.segments is
	// newest first)
	merged := make(map[string]memtable.Entry)
	for _, segment := range slices.Backward(db.segments) {
		if err := segment.ForEach(func(rec storage.Record) error {
			merged[string(rec.Key)] = memtable.Entry{
				Value:   rec.Value,
				Deleted: rec.Tombstone,
			}
			result.RecordsRead++
			return nil
		}); err != nil {
			// a read error must never lead to deleting anything: stop here and
			// leave every file in place
			return result, fmt.Errorf("compaction aborted, no segments removed: %w", err)
		}

		if info, err := os.Stat(segment.Path()); err == nil {
			result.BytesBefore += info.Size()
		}
	}

	surviving := make(map[string]memtable.Entry, len(merged))
	for k, entry := range merged {
		if entry.Deleted {
			result.TombstonesPurged++
			continue
		}
		surviving[k] = entry
	}
	result.RecordsWritten = len(surviving)
	result.SegmentsMerged = len(db.segments)

	name := db.nextSegmentName()
	path := filepath.Join(db.dataDir, name)

	// WriteSegment goes through a temp file and a rename, so the new segment is
	// never half written
	if err := storage.WriteSegment(path, surviving, db.opts.FilterFalsePositiveRate); err != nil {
		return result, fmt.Errorf("write compacted segment %s: %w", name, err)
	}

	compacted, err := storage.OpenSegment(path)
	if err != nil {
		// the new segment doesn't open cleanly, so keep the sources and drop it
		os.Remove(path)
		return result, fmt.Errorf("verify compacted segment %s: %w", name, err)
	}

	if info, err := os.Stat(path); err == nil {
		result.BytesAfter = info.Size()
	}

	// everything in the sources is now in the new segment
	obsolete := db.segments
	db.segments = []*storage.Segment{compacted}

	// oldest first: if this stops partway, the sources left on disk are the
	// newest ones, so a tombstone is never gone before the value it hides
	for i, seg := range slices.Backward(obsolete) {
		if err := db.removeFile(seg.Path()); err != nil && !os.IsNotExist(err) {
			// stop here and report it; removing newer sources past this one
			// would break that order. The ones still on disk stay in the index,
			// so the next compaction covers them before it purges a tombstone
			db.segments = append(db.segments, obsolete[:i+1]...)
			db.sortSegments()

			return result, fmt.Errorf("compaction succeeded but %s could not be removed: %w",
				seg.Name(), err)
		}
	}

	return result, nil
}
