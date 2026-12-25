// This is AI generated Code, I recently got Claude Code and hence using it to
// the fullest.

package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// collect replays a WAL into a slice, which is easier to assert on than the
// callback.
func collect(t *testing.T, w *WAL) ([]Record, RecoveryReport) {
	t.Helper()

	var got []Record
	report, err := w.Recover(func(tombstone bool, key, value []byte) {
		got = append(got, Record{
			Tombstone: tombstone,
			Key:       append([]byte(nil), key...),
			Value:     append([]byte(nil), value...),
		})
	})
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}

	return got, report
}

func newWAL(t *testing.T) (*WAL, string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "test.wal")
	w, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("OpenWAL: %v", err)
	}
	t.Cleanup(func() { w.Close() })

	return w, path
}

func TestWALRoundTrip(t *testing.T) {
	w, path := newWAL(t)

	if err := w.Write(false, []byte("a"), []byte("1")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Write(false, []byte("b"), []byte("2")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Write(true, []byte("a"), nil); err != nil {
		t.Fatalf("Write tombstone: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	got, report := collect(t, reopened)

	if len(got) != 3 {
		t.Fatalf("replayed %d records, want 3", len(got))
	}
	if report.DiscardedBytes != 0 {
		t.Errorf("discarded %d bytes from an intact log", report.DiscardedBytes)
	}
	if !got[2].Tombstone || string(got[2].Key) != "a" {
		t.Errorf("third record = %+v, want tombstone for \"a\"", got[2])
	}
}

func TestRecoverTornTail(t *testing.T) {
	// A crash mid-Write leaves a record cut off at the end. Recovery used to
	// return that as an error, so the database wouldn't open. Every cut length
	// is tried, since a crash can land anywhere inside a record.
	for cut := 1; cut <= 12; cut++ {
		t.Run(fmt.Sprintf("truncated by %d bytes", cut), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "torn.wal")

			w, err := OpenWAL(path)
			if err != nil {
				t.Fatalf("OpenWAL: %v", err)
			}
			for i := range 5 {
				if err := w.Write(false, fmt.Appendf(nil, "key%d", i), []byte("value")); err != nil {
					t.Fatalf("Write: %v", err)
				}
			}
			w.Close()

			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat: %v", err)
			}
			if err := os.Truncate(path, info.Size()-int64(cut)); err != nil {
				t.Fatalf("truncate: %v", err)
			}

			reopened, err := OpenWAL(path)
			if err != nil {
				t.Fatalf("a torn tail must not prevent opening the log: %v", err)
			}
			defer reopened.Close()

			got, report := collect(t, reopened)

			// the four records before the damaged one must survive
			if len(got) != 4 {
				t.Fatalf("replayed %d records, want the 4 that precede the torn one", len(got))
			}
			if report.DiscardedBytes == 0 {
				t.Error("report claims nothing was discarded, but the tail was cut")
			}
			if report.TruncationCause == nil {
				t.Error("report gives no reason for discarding the tail")
			}

			// the log has to accept writes right after recovery
			if err := reopened.Write(false, []byte("after"), []byte("recovery")); err != nil {
				t.Fatalf("append after recovery: %v", err)
			}
		})
	}
}

func TestRecoverDetectsBitFlip(t *testing.T) {
	// truncation is the common failure, silent corruption the dangerous one:
	// one flipped bit has to be caught by the checksum, not replayed as data
	path := filepath.Join(t.TempDir(), "flipped.wal")

	w, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("OpenWAL: %v", err)
	}
	if err := w.Write(false, []byte("intact"), []byte("first")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Write(false, []byte("damaged"), []byte("second")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	w.Close()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	raw[len(raw)-1] ^= 0x01 // flip one bit in the last value
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	reopened, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("OpenWAL: %v", err)
	}
	defer reopened.Close()

	got, report := collect(t, reopened)

	if len(got) != 1 || string(got[0].Key) != "intact" {
		t.Fatalf("replayed %d records, want only the undamaged one", len(got))
	}
	if !errors.Is(report.TruncationCause, ErrCorrupt) {
		t.Errorf("TruncationCause = %v, want ErrCorrupt", report.TruncationCause)
	}
}

func TestRecoverZeroFilledTail(t *testing.T) {
	// some filesystems extend a file with zeros after a crash; those bytes
	// decode as a record with a zero-length key, which is rejected
	path := filepath.Join(t.TempDir(), "zeros.wal")

	w, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("OpenWAL: %v", err)
	}
	if err := w.Write(false, []byte("real"), []byte("record")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	w.Close()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open for append: %v", err)
	}
	if _, err := f.Write(make([]byte, 512)); err != nil {
		t.Fatalf("append zeros: %v", err)
	}
	f.Close()

	reopened, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("OpenWAL: %v", err)
	}
	defer reopened.Close()

	got, report := collect(t, reopened)

	if len(got) != 1 {
		t.Fatalf("replayed %d records, want 1", len(got))
	}
	if report.DiscardedBytes != 512 {
		t.Errorf("discarded %d bytes, want the 512 zero bytes", report.DiscardedBytes)
	}
}

func TestLegacyWALMigration(t *testing.T) {
	// a log from before headers and checksums: its unflushed writes must
	// survive the upgrade, and the file must come out in the current format
	path := filepath.Join(t.TempDir(), "legacy.wal")

	var legacy []byte
	appendLegacy := func(tombstone bool, key, value string) {
		hdr := make([]byte, 9)
		if tombstone {
			hdr[0] = 1
			value = ""
		}
		binary.LittleEndian.PutUint32(hdr[1:5], uint32(len(key)))
		binary.LittleEndian.PutUint32(hdr[5:9], uint32(len(value)))

		legacy = append(legacy, hdr...)
		legacy = append(legacy, key...)
		legacy = append(legacy, value...)
	}

	appendLegacy(false, "alpha", "one")
	appendLegacy(false, "beta", "two")
	appendLegacy(true, "alpha", "")

	if err := os.WriteFile(path, legacy, 0o644); err != nil {
		t.Fatalf("seed legacy WAL: %v", err)
	}

	w, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("OpenWAL on legacy file: %v", err)
	}

	got, report := collect(t, w)

	if !report.MigratedFromLegacy {
		t.Error("report does not mention the migration")
	}
	if len(got) != 3 {
		t.Fatalf("replayed %d records, want 3", len(got))
	}
	if !got[2].Tombstone {
		t.Error("legacy tombstone did not survive migration")
	}

	if err := w.Write(false, []byte("gamma"), []byte("three")); err != nil {
		t.Fatalf("append after migration: %v", err)
	}
	w.Close()

	// reopening should take the current-format path and see all four records
	reopened, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("reopen migrated WAL: %v", err)
	}
	defer reopened.Close()

	got, report = collect(t, reopened)

	if report.MigratedFromLegacy {
		t.Error("file was migrated twice; the header was not written")
	}
	if len(got) != 4 {
		t.Fatalf("replayed %d records after migration, want 4", len(got))
	}
}

var errDiskFull = errors.New("simulated full disk")

// failNextWrite makes the next write to the log store only its first written
// bytes and return errDiskFull. Later writes work again.
func failNextWrite(w *WAL, written int) {
	w.write = func(file *os.File, buf []byte) (int, error) {
		w.write = (*os.File).Write

		n, err := file.Write(buf[:written])
		if err != nil {
			return n, err
		}
		return n, errDiskFull
	}
}

// reopenedKeys closes the log, opens it again and lists the keys it replays.
func reopenedKeys(t *testing.T, w *WAL, path string) []string {
	t.Helper()

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	records, report := collect(t, reopened)
	if report.DiscardedBytes != 0 {
		t.Errorf("recovery discarded %d bytes: %v", report.DiscardedBytes, report.TruncationCause)
	}

	var keys []string
	for _, rec := range records {
		keys = append(keys, string(rec.Key))
	}
	return keys
}

func TestFailedAppendKeepsLaterWrites(t *testing.T) {
	// a full disk can cut an append short. What was written has to go, or
	// recovery stops there and drops every later write, although each of those
	// returned nil
	batch := []Record{
		{Key: []byte("lost1"), Value: []byte("value")},
		{Key: []byte("lost2"), Value: []byte("value")},
	}
	firstRecord := EncodedLen(batch[0].Key, batch[0].Value)

	for name, written := range map[string]int{
		"nothing written":          0,
		"cut inside the header":    5,
		"cut inside the value":     firstRecord - 2,
		"cut between two records":  firstRecord,
		"cut in the second record": firstRecord + 5,
	} {
		t.Run(name, func(t *testing.T) {
			w, path := newWAL(t)

			if err := w.Write(false, []byte("before"), []byte("v")); err != nil {
				t.Fatalf("Write: %v", err)
			}

			failNextWrite(w, written)
			if err := w.Append(batch, true); !errors.Is(err, errDiskFull) {
				t.Fatalf("Append = %v, want the simulated full disk", err)
			}

			// more than one, and shorter than what the failed append left behind
			for _, key := range []string{"after1", "after2"} {
				if err := w.Write(false, []byte(key), nil); err != nil {
					t.Fatalf("Write(%s): %v", key, err)
				}
			}

			want := []string{"before", "after1", "after2"}
			if got := reopenedKeys(t, w, path); !slices.Equal(got, want) {
				t.Errorf("replayed %q, want %q", got, want)
			}
		})
	}
}

func TestFailedResetKeepsLaterWrites(t *testing.T) {
	// Reset empties the file and then writes a new header. Without one the log
	// looks like the old format and is thrown away at the next open
	for _, written := range []int{0, 5, 9} {
		t.Run(fmt.Sprintf("header cut after %d bytes", written), func(t *testing.T) {
			w, path := newWAL(t)

			if err := w.Write(false, []byte("flushed"), []byte("v")); err != nil {
				t.Fatalf("Write: %v", err)
			}

			failNextWrite(w, written)
			if err := w.Reset(); !errors.Is(err, errDiskFull) {
				t.Fatalf("Reset = %v, want the simulated full disk", err)
			}

			if err := w.Write(false, []byte("after"), []byte("v")); err != nil {
				t.Fatalf("Write after the failed Reset: %v", err)
			}

			want := []string{"after"}
			if got := reopenedKeys(t, w, path); !slices.Equal(got, want) {
				t.Errorf("replayed %q, want %q", got, want)
			}
		})
	}
}

func TestOpenRepairsHalfWrittenHeader(t *testing.T) {
	// the program can also stop right after a header write was cut short. No
	// record fits in so few bytes, so there is nothing to lose
	for _, size := range []int{1, 5, 8, 9} {
		t.Run(fmt.Sprintf("%d bytes", size), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "header.wal")

			header := append([]byte(walMagic), 1, 0)
			if err := os.WriteFile(path, header[:size], 0o644); err != nil {
				t.Fatalf("seed: %v", err)
			}

			w, err := OpenWAL(path)
			if err != nil {
				t.Fatalf("OpenWAL: %v", err)
			}
			defer w.Close()
			collect(t, w)

			if err := w.Write(false, []byte("after"), []byte("v")); err != nil {
				t.Fatalf("Write: %v", err)
			}

			want := []string{"after"}
			if got := reopenedKeys(t, w, path); !slices.Equal(got, want) {
				t.Errorf("replayed %q, want %q", got, want)
			}
		})
	}
}

func TestResetAfterMigrationKeepsLogUsable(t *testing.T) {
	// the first flush after an upgrade resets a log that was just migrated.
	// Reset used to fail there, and on Linux it left the log without a header,
	// so every later write was lost at the next open
	path := filepath.Join(t.TempDir(), "legacy.wal")

	// one record in the old format: flags, key length, value length, key, value
	legacy := []byte{0, 1, 0, 0, 0, 3, 0, 0, 0, 'k', 'o', 'l', 'd'}
	if err := os.WriteFile(path, legacy, 0o644); err != nil {
		t.Fatalf("seed legacy WAL: %v", err)
	}

	w, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("OpenWAL on legacy file: %v", err)
	}
	defer w.Close()

	if got, report := collect(t, w); len(got) != 1 || !report.MigratedFromLegacy {
		t.Fatalf("replayed %d records, migrated = %v; want 1, true", len(got), report.MigratedFromLegacy)
	}

	if err := w.Reset(); err != nil {
		t.Errorf("Reset after migration: %v", err)
	}
	if err := w.Write(false, []byte("after"), []byte("flush")); err != nil {
		t.Fatalf("Write after Reset: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	if got, _ := collect(t, reopened); len(got) != 1 || string(got[0].Key) != "after" {
		t.Errorf("replayed %+v, want only the write after Reset", got)
	}
}

func TestResetKeepsLogUsable(t *testing.T) {
	w, path := newWAL(t)

	if err := w.Write(false, []byte("before"), []byte("flush")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if err := w.Write(false, []byte("after"), []byte("flush")); err != nil {
		t.Fatalf("Write after Reset: %v", err)
	}
	w.Close()

	reopened, err := OpenWAL(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	got, _ := collect(t, reopened)

	if len(got) != 1 || string(got[0].Key) != "after" {
		t.Fatalf("after Reset the log replayed %+v, want only the post-reset write", got)
	}
}

func TestRejectsFutureVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.wal")

	hdr := append([]byte(walMagic), 0, 0)
	binary.LittleEndian.PutUint16(hdr[len(walMagic):], walVersion+1)
	if err := os.WriteFile(path, hdr, 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// guessing at an unknown layout is worse than refusing to open it
	if _, err := OpenWAL(path); !errors.Is(err, ErrUnknownWALVersion) {
		t.Fatalf("OpenWAL error = %v, want ErrUnknownWALVersion", err)
	}
}
