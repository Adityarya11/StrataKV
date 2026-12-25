package engine

import (
	"errors"
	"fmt"
	"os"
	"testing"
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
			if err := db.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			reopened, err := Open(dir)
			if err != nil {
				t.Fatalf("Open after the crash: %v", err)
			}
			defer reopened.Close()

			// the compacted segment plus the sources that were not removed
			want := 1 + sourceSegments - removals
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
