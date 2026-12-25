package engine

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// openSyncInterval opens a database that fsyncs every 5ms through syncLog
// instead of the real log.
func openSyncInterval(t *testing.T, syncLog func() error) *DB {
	t.Helper()

	opts := DefaultOptions()
	opts.Sync = SyncInterval
	opts.SyncEvery = 5 * time.Millisecond

	db, err := OpenWith(t.TempDir(), opts)
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	db.syncLog = syncLog

	return db
}

// waitUntil polls condition and fails the test if it isn't true within a second.
func waitUntil(t *testing.T, what string, condition func() bool) {
	t.Helper()

	deadline := time.Now().Add(time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("gave up after 1s waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSyncIntervalSyncsOnlyWhenDirty(t *testing.T) {
	var syncs atomic.Int64
	db := openSyncInterval(t, func() error {
		syncs.Add(1)
		return nil
	})

	writes := []struct {
		name  string
		write func() error
	}{
		{"Put", func() error { return db.Put([]byte("k"), []byte("v")) }},
		{"Delete", func() error { return db.Delete([]byte("k")) }},
		{"Commit", func() error {
			batch := db.NewBatch()
			if err := batch.Put([]byte("k"), []byte("v")); err != nil {
				return err
			}
			return batch.Commit()
		}},
	}

	for i, w := range writes {
		if err := w.write(); err != nil {
			t.Fatalf("%s: %v", w.name, err)
		}

		want := int64(i + 1)
		waitUntil(t, "the fsync after "+w.name, func() bool { return syncs.Load() >= want })

		// 20 more ticks with nothing new to sync
		time.Sleep(100 * time.Millisecond)
		if got := syncs.Load(); got != want {
			t.Fatalf("%d fsyncs after %s and an idle period, want %d", got, w.name, want)
		}
	}
}

func TestSyncIntervalSyncsWriteThatLandsDuringSync(t *testing.T) {
	// the running fsync may not cover that write, so it needs one of its own
	var syncs atomic.Int64
	release := make(chan struct{})
	db := openSyncInterval(t, func() error {
		if syncs.Add(1) == 1 {
			<-release
		}
		return nil
	})

	if err := db.Put([]byte("first"), []byte("value")); err != nil {
		close(release)
		t.Fatalf("Put(first): %v", err)
	}
	waitUntil(t, "the first fsync", func() bool { return syncs.Load() == 1 })

	err := db.Put([]byte("second"), []byte("value"))
	close(release)
	if err != nil {
		t.Fatalf("Put(second): %v", err)
	}

	waitUntil(t, "a second fsync", func() bool { return syncs.Load() >= 2 })
}

func TestSyncIntervalFailureFailsLaterWrites(t *testing.T) {
	errDisk := errors.New("disk failed")
	db := openSyncInterval(t, func() error { return errDisk })

	if err := db.Put([]byte("before"), []byte("value")); err != nil {
		t.Fatalf("Put before the failure: %v", err)
	}
	waitUntil(t, "SyncErr", func() bool { return db.Stats().SyncErr != nil })

	if got := db.Stats().SyncErr; !errors.Is(got, errDisk) {
		t.Errorf("SyncErr = %v, want the disk error", got)
	}

	err := db.Put([]byte("after"), []byte("value"))
	if !errors.Is(err, errDisk) {
		t.Fatalf("Put after the failure = %v, want the disk error", err)
	}
	const want = "log put: background fsync failed earlier: disk failed"
	if err.Error() != want {
		t.Errorf("Put error = %q, want %q", err, want)
	}

	if err := db.Delete([]byte("before")); !errors.Is(err, errDisk) {
		t.Errorf("Delete after the failure = %v, want the disk error", err)
	}

	batch := db.NewBatch()
	if err := batch.Put([]byte("batched"), []byte("value")); err != nil {
		t.Fatalf("Batch.Put: %v", err)
	}
	if err := batch.Commit(); !errors.Is(err, errDisk) {
		t.Errorf("Commit after the failure = %v, want the disk error", err)
	}

	// the rejected writes changed nothing, and reads still work
	expectMissing(t, db, "after")
	expectMissing(t, db, "batched")
	if _, found, err := db.Get([]byte("before")); err != nil || !found {
		t.Errorf("Get(before) = %v, %v; want it still readable", found, err)
	}

	// the write that hit the failure returned nil, so Close has to report it
	if err := db.Close(); !errors.Is(err, errDisk) {
		t.Errorf("Close after the failure = %v, want the disk error", err)
	}
}
