package engine

import (
	"testing"
	"time"
)

func TestSegmentsFarApartKeepTheirOrder(t *testing.T) {
	// sequences are nanoseconds, so two segments 3 seconds apart differ by more
	// than a 32-bit int can hold. Only a 32-bit build can fail here:
	// GOARCH=386 go test ./engine/
	const gap = 3 * time.Second

	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { db.Close() }()

	for _, value := range []string{"old", "new"} {
		if err := db.Put([]byte("k"), []byte(value)); err != nil {
			t.Fatalf("Put(%s): %v", value, err)
		}
		if err := db.Flush(); err != nil {
			t.Fatalf("Flush(%s): %v", value, err)
		}
		db.nextSeq += int64(gap) // instead of waiting
	}

	value, _, err := db.Get([]byte("k"))
	if err != nil || string(value) != "new" {
		t.Errorf("Get(k) = %q, %v; want the newer value", value, err)
	}

	// loading the segments sorts them again
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db, err = Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}

	value, _, err = db.Get([]byte("k"))
	if err != nil || string(value) != "new" {
		t.Errorf("after reopen Get(k) = %q, %v; want the newer value", value, err)
	}
}
