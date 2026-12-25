// Package engine provides the public API for the StrataKV storage engine: a
// thread-safe key-value interface over an append-only write-ahead log, an
// in-memory write buffer, immutable on-disk segments, and per-segment Bloom
// filters that keep reads off segments which cannot hold the key.
package engine

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Adityarya11/StrataKV/v2/internal/memtable"
	"github.com/Adityarya11/StrataKV/v2/internal/storage"
)

const walFileName = "0001.wal"

// ErrEmptyKey reports a zero-length key. The record format uses a zero key
// length to mean "these bytes are not a record", so storing one would make
// corruption undetectable.
var ErrEmptyKey = errors.New("stratakv: key must not be empty")

// MaxRecordSize is the most a key and its value can add up to: 64 MiB. A record
// at exactly this size is accepted.
const MaxRecordSize = storage.MaxRecordSize

// ErrRecordTooLarge reports a write whose key and value add up to more than
// MaxRecordSize. Nothing is written. A larger record could be stored but never
// read back, because the decoder treats a length over the limit as corruption.
var ErrRecordTooLarge = errors.New("stratakv: key and value exceed MaxRecordSize")

// DB is an open StrataKV database.
//
// A DB is safe for concurrent use by multiple goroutines. Reads share a lock;
// writes, flushes, and compaction take it exclusively.
type DB struct {
	mu      sync.RWMutex
	mem     *memtable.MemTable
	wal     *storage.WAL
	dataDir string

	// segments is ordered newest first: the first one holding a key holds its
	// current value. Held in memory because reads used to call os.ReadDir and
	// re-sort on every Get.
	segments []*storage.Segment

	opts Options

	// nextSeq is kept strictly increasing rather than read from the clock,
	// whose resolution on Windows lets two flushes share a tick -- and two
	// segments with one name means the second overwrites the first.
	nextSeq int64

	lastRecovery storage.RecoveryReport

	compactions            int
	lastCompaction         CompactionResult
	autoCompactionFailures int
	autoCompactionErr      error

	// autoCompactRetryAt is the segment count at which automatic compaction may
	// run again after a failure. 0 when the last compaction worked.
	autoCompactRetryAt int

	// removeFile is os.Remove. Tests replace it to stop a cleanup partway.
	removeFile func(string) error

	// syncLog is wal.Sync. Tests replace it, before their first write, to count
	// background fsyncs or make one fail.
	syncLog func() error

	// unsynced is set by every write under SyncInterval, and cleared by the
	// background goroutine just before it fsyncs.
	unsynced atomic.Bool

	// stopSync ends the background goroutine, which closes syncDone on its way
	// out. Only Close closes stopSync, and it then sets it to nil. Both are nil
	// in the other modes.
	stopSync chan struct{}
	syncDone chan struct{}

	// syncErr is the first background fsync failure. It has its own lock because
	// the goroutine must never take mu: Close holds mu while waiting for it.
	syncErrMu sync.Mutex
	syncErr   error
}

// Open mounts a database at dataDir with DefaultOptions, creating the
// directory if needed.
func Open(dataDir string) (*DB, error) {
	return OpenWith(dataDir, DefaultOptions())
}

// OpenWith mounts a database with an explicit configuration.
//
// It replays the write-ahead log to restore writes that had not yet been
// flushed, and loads every segment's index. It fails if any segment does not
// pass its integrity checks: a database that cannot vouch for its own files
// should say so at startup rather than serve part of them.
func OpenWith(dataDir string, opts Options) (*DB, error) {
	if err := opts.validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data directory %s: %w", dataDir, err)
	}

	db := &DB{
		mem:        memtable.New(),
		dataDir:    dataDir,
		opts:       opts,
		removeFile: os.Remove,
	}

	if err := db.loadSegments(); err != nil {
		return nil, err
	}

	wal, err := storage.OpenWAL(filepath.Join(dataDir, walFileName))
	if err != nil {
		return nil, err
	}
	db.wal = wal
	db.syncLog = wal.Sync

	report, err := wal.Recover(func(tombstone bool, key, value []byte) {
		if tombstone {
			db.mem.Delete(key)
		} else {
			db.mem.Put(key, value)
		}
	})
	if err != nil {
		wal.Close()
		return nil, fmt.Errorf("recover write-ahead log: %w", err)
	}

	db.lastRecovery = report

	// only now: recovering a legacy log replaces its file handle
	if opts.Sync == SyncInterval {
		db.stopSync = make(chan struct{})
		db.syncDone = make(chan struct{})
		go db.syncPeriodically(db.stopSync, db.syncDone)
	}

	return db, nil
}

func (db *DB) loadSegments() error {
	entries, err := os.ReadDir(db.dataDir)
	if err != nil {
		return fmt.Errorf("read data directory %s: %w", db.dataDir, err)
	}

	for _, e := range entries {
		if e.IsDir() {
			continue
		}

		seq, ok := storage.ParseSegmentSequence(e.Name())
		if !ok {
			continue
		}

		seg, err := storage.OpenSegment(filepath.Join(db.dataDir, e.Name()))
		if err != nil {
			return fmt.Errorf("open segment %s: %w", e.Name(), err)
		}

		db.segments = append(db.segments, seg)
		db.nextSeq = max(db.nextSeq, seq+1)
	}

	db.sortSegments()

	return nil
}

// sortSegments orders the index newest first. Caller must hold db.mu.
func (db *DB) sortSegments() {
	slices.SortFunc(db.segments, func(a, b *storage.Segment) int {
		// not a subtraction: the difference overflows a 32-bit int
		return cmp.Compare(b.Sequence(), a.Sequence())
	})
}

// nextSegmentName allocates a filename. The sequence tracks wall-clock
// nanoseconds so names stay meaningful, but never repeats or goes backwards.
func (db *DB) nextSegmentName() string {
	seq := max(time.Now().UnixNano(), db.nextSeq)
	db.nextSeq = seq + 1

	return storage.SegmentName(seq)
}

// syncPeriodically fsyncs the log every SyncEvery if anything was written. It
// runs until stop is closed or an fsync fails, then closes done.
func (db *DB) syncPeriodically(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)

	ticker := time.NewTicker(db.opts.SyncEvery)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}

		// clear the flag before the fsync, not after: a write that lands during
		// the fsync sets it again and the next tick covers it
		if !db.unsynced.Swap(false) {
			continue
		}

		if err := db.syncLog(); err != nil {
			db.syncErrMu.Lock()
			db.syncErr = err
			db.syncErrMu.Unlock()

			// no retry: the OS may have dropped the unwritten pages, so a later
			// fsync could succeed without them
			return
		}
	}
}

// backgroundSyncError returns the first background fsync failure, or nil if
// there was none.
func (db *DB) backgroundSyncError() error {
	db.syncErrMu.Lock()
	defer db.syncErrMu.Unlock()

	return db.syncErr
}

// appendLogLocked logs the records as one group, fsynced as the sync mode asks.
// Caller holds db.mu.
func (db *DB) appendLogLocked(records []storage.Record) error {
	if err := db.backgroundSyncError(); err != nil {
		return fmt.Errorf("background fsync failed earlier: %w", err)
	}
	if err := db.wal.Append(records, db.opts.Sync == SyncAlways); err != nil {
		return err
	}

	// after the append: set any earlier, a tick could clear the flag and fsync
	// before the record is in the file
	if db.opts.Sync == SyncInterval {
		db.unsynced.Store(true)
	}

	return nil
}

// Put stores a value for a key. The write is logged before the buffer is
// touched. Under SyncAlways it is also fsynced, so a Put that returns nil has
// survived to disk; the other modes promise less, see SyncMode. The value is
// copied; the caller may reuse its buffer. A key and value over MaxRecordSize
// return ErrRecordTooLarge.
func (db *DB) Put(key, value []byte) error {
	if len(key) == 0 {
		return ErrEmptyKey
	}
	if len(key)+len(value) > MaxRecordSize {
		return ErrRecordTooLarge
	}

	db.mu.Lock()         // write lock
	defer db.mu.Unlock() // write unlock

	if err := db.appendLogLocked([]storage.Record{{Key: key, Value: value}}); err != nil {
		return fmt.Errorf("log put: %w", err)
	}
	db.mem.Put(key, value)

	return db.maybeFlushLocked()
}

// Delete records a tombstone. The key is not physically removed until the next
// compaction: older segments may still hold a value, and only a tombstone
// shadows them.
func (db *DB) Delete(key []byte) error {
	if len(key) == 0 {
		return ErrEmptyKey
	}
	if len(key) > MaxRecordSize {
		return ErrRecordTooLarge
	}

	db.mu.Lock()
	defer db.mu.Unlock()

	if err := db.appendLogLocked([]storage.Record{{Tombstone: true, Key: key}}); err != nil {
		return fmt.Errorf("log delete: %w", err)
	}
	db.mem.Delete(key)

	// Deletes are writes too; checking only on Put let them grow unbounded.
	return db.maybeFlushLocked()
}

// Get returns the value stored for a key.
//
// A nil error with found false means the key is genuinely absent. A non-nil
// error means the read could not be completed -- I/O failure, or a segment
// that fails its checksums -- and must not be treated as absence.
func (db *DB) Get(key []byte) (value []byte, found bool, err error) {
	if len(key) == 0 {
		return nil, false, ErrEmptyKey
	}

	db.mu.RLock()         // read lock
	defer db.mu.RUnlock() // read Unlock

	// The buffer holds the newest version of anything recently written,
	// tombstones included, so it answers first and answers finally.
	if entry, known := db.mem.Lookup(key); known {
		if entry.Deleted {
			return nil, false, nil
		}
		return entry.Value, true, nil
	}

	for _, seg := range db.segments {
		if !seg.MightContain(key) {
			continue
		}

		val, hit, tombstone, err := seg.Get(key)
		if err != nil {
			return nil, false, fmt.Errorf("read %s: %w", seg.Name(), err)
		}
		if !hit {
			continue // Bloom filter false positive
		}
		if tombstone {
			return nil, false, nil
		}

		return val, true, nil
	}

	return nil, false, nil
}

// Has reports whether a key is present, without returning its value.
func (db *DB) Has(key []byte) (bool, error) {
	_, found, err := db.Get(key)
	return found, err
}

// maybeFlushLocked flushes if the buffer crossed the threshold. Caller holds db.mu.
func (db *DB) maybeFlushLocked() error {
	if db.mem.ApproximateSize() < db.opts.MemTableSize {
		return nil
	}

	return db.flushAndCheckLocked()
}

// flushAndCheckLocked flushes, then compacts if that added a segment and there
// are now enough of them. The segment count only grows at a flush, so checking
// here needs no timer or goroutine. Caller holds db.mu.
func (db *DB) flushAndCheckLocked() error {
	before := len(db.segments)
	if err := db.flushLocked(); err != nil {
		return err
	}

	if len(db.segments) > before {
		db.maybeCompactLocked()
	}

	return nil
}

// flushLocked writes the buffer to a new segment and resets the log.
//
// Order matters: segment written and fsynced first, log reset second. A crash
// between them leaves the data in both places, and replaying a log over a
// segment holding the same records is harmless. The reverse order opens a
// window where the data lives nowhere.
func (db *DB) flushLocked() error {
	data := db.mem.Export()
	if len(data) == 0 {
		return nil
	}

	name := db.nextSegmentName()
	path := filepath.Join(db.dataDir, name)

	if err := storage.WriteSegment(path, data, db.opts.FilterFalsePositiveRate); err != nil {
		return fmt.Errorf("flush memtable to %s: %w", name, err)
	}

	seg, err := storage.OpenSegment(path)
	if err != nil {
		return fmt.Errorf("open freshly written segment %s: %w", name, err)
	}

	// Register before clearing: until it is indexed, its keys live only in mem.
	db.segments = append(db.segments, seg)
	db.sortSegments()

	db.mem.Clear()

	if err := db.wal.Reset(); err != nil {
		return fmt.Errorf("reset write-ahead log after flush: %w", err)
	}

	return nil
}

// Flush writes the buffer to a segment regardless of the size threshold.
func (db *DB) Flush() error {
	db.mu.Lock()
	defer db.mu.Unlock()

	return db.flushAndCheckLocked()
}

// Stats describes the database's current on-disk and in-memory shape.
type Stats struct {
	Segments       int // immutable segment files
	SegmentEntries int // records across them, superseded versions included
	MemTableKeys   int
	MemTableBytes  int // what flushing the buffer would write
	LegacySegments int // pre-checksum format; rewritten by the next compaction

	Compactions            int              // successful, manual or automatic, since Open
	AutoCompactionFailures int              // failed automatic attempts since Open
	LastCompaction         CompactionResult // last successful compaction
	AutoCompactionErr      error            // last automatic failure; nil after a success

	SyncErr error // first background fsync failure

	Recovery storage.RecoveryReport
}

// Stats snapshots the database's shape. This is the hook for deciding when to
// compact, and for noticing that automatic compaction is failing.
func (db *DB) Stats() Stats {
	db.mu.RLock()
	defer db.mu.RUnlock()

	s := Stats{
		Segments:      len(db.segments),
		MemTableKeys:  db.mem.Len(),
		MemTableBytes: db.mem.ApproximateSize(),

		Compactions:            db.compactions,
		AutoCompactionFailures: db.autoCompactionFailures,
		LastCompaction:         db.lastCompaction,
		AutoCompactionErr:      db.autoCompactionErr,

		SyncErr: db.backgroundSyncError(),

		Recovery: db.lastRecovery,
	}

	for _, seg := range db.segments {
		s.SegmentEntries += seg.EntryCount()
		if seg.Legacy() {
			s.LegacySegments++
		}
	}

	return s
}

// Close fsyncs and closes the write-ahead log. Buffered writes are left in the
// log, durable once Close returns nil, and replayed by the next Open. Call Flush
// first to consolidate them into a segment. Under SyncInterval it also stops the
// background fsync, and returns its error if one failed.
func (db *DB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()

	if db.stopSync != nil {
		close(db.stopSync)
		<-db.syncDone
		db.stopSync = nil // a second Close must not close it again
	}

	closeErr := db.wal.Close()
	if err := db.backgroundSyncError(); err != nil {
		return errors.Join(fmt.Errorf("background fsync failed earlier: %w", err), closeErr)
	}

	return closeErr
}
