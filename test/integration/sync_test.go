package integration

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Adityarya11/StrataKV/v2/engine"
)

func openWithSync(t *testing.T, dir string, mode engine.SyncMode, every time.Duration) *engine.DB {
	t.Helper()

	opts := engine.DefaultOptions()
	opts.Sync = mode
	opts.SyncEvery = every

	db, err := engine.OpenWith(dir, opts)
	if err != nil {
		t.Fatalf("OpenWith(%s, every %s): %v", mode, every, err)
	}

	return db
}

func TestSyncIntervalDurableAfterClose(t *testing.T) {
	const keys = 1000
	dir := t.TempDir()

	db := openWithSync(t, dir, engine.SyncInterval, time.Millisecond)
	for i := range keys {
		mustPut(t, db, fmt.Sprintf("key%04d", i), fmt.Sprintf("value%04d", i))
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened := open(t, dir)
	defer reopened.Close()

	for i := range keys {
		key, want := fmt.Sprintf("key%04d", i), fmt.Sprintf("value%04d", i)
		if got, found := mustGet(t, reopened, key); !found || got != want {
			t.Fatalf("Get(%s) after reopen = %q, %v; want %q, true", key, got, found, want)
		}
	}
}

func TestSyncIntervalWithConcurrentWritersAndFlushes(t *testing.T) {
	// background fsyncs overlap writes, log resets and compactions. Nothing may
	// deadlock or go missing
	const writers = 4
	const keysPerWriter = 250
	dir := t.TempDir()

	opts := engine.DefaultOptions()
	opts.Sync = engine.SyncInterval
	opts.SyncEvery = time.Millisecond
	opts.MemTableSize = 4 << 10
	opts.CompactAfterSegments = 3

	db, err := engine.OpenWith(dir, opts)
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}

	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range keysPerWriter {
				key := fmt.Sprintf("writer%d-key%03d", w, i)
				if err := db.Put([]byte(key), []byte("value")); err != nil {
					t.Errorf("Put(%s): %v", key, err)
					return
				}
				if err := db.Stats().SyncErr; err != nil {
					t.Errorf("SyncErr after %s: %v", key, err)
					return
				}
			}
		})
	}
	wg.Wait()

	if db.Stats().Compactions == 0 {
		t.Error("no compaction ran; the workload is too small to test the overlap")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened := open(t, dir)
	defer reopened.Close()

	for w := range writers {
		for i := range keysPerWriter {
			key := fmt.Sprintf("writer%d-key%03d", w, i)
			if _, found := mustGet(t, reopened, key); !found {
				t.Errorf("%s is missing after reopen", key)
			}
		}
	}
}

func TestCloseStopsBackgroundSync(t *testing.T) {
	before := runtime.NumGoroutine()

	for range 50 {
		// no writes: with one, a leaked goroutine would fail to fsync the closed
		// log and exit, hiding the leak
		db := openWithSync(t, t.TempDir(), engine.SyncInterval, time.Millisecond)
		if err := db.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines after 50 opens and closes, started with %d",
				runtime.NumGoroutine(), before)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCloseTwiceDoesNotPanic(t *testing.T) {
	modes := []engine.SyncMode{engine.SyncAlways, engine.SyncNever, engine.SyncInterval}
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			db := openWithSync(t, t.TempDir(), mode, time.Millisecond)
			mustPut(t, db, "k", "v")

			if err := db.Close(); err != nil {
				t.Fatalf("first Close: %v", err)
			}

			// the file is already closed, so an error here is fine
			db.Close()
		})
	}
}

// killedWriterDir tells a re-run of this test binary to act as the process that
// gets killed, and where to write.
const killedWriterDir = "STRATAKV_KILLED_WRITER_DIR"

const killedWriterKeys = 500

func TestUnsyncedWritesSurviveProcessKill(t *testing.T) {
	for _, mode := range []engine.SyncMode{engine.SyncNever, engine.SyncInterval} {
		t.Run(mode.String(), func(t *testing.T) {
			if dir := os.Getenv(killedWriterDir); dir != "" {
				writeUntilKilled(t, dir, mode)
				return
			}

			dir := t.TempDir()
			killWriterWhenReady(t, dir)

			db := open(t, dir)
			defer db.Close()

			// all of them have to come from the log; a flush would have fsynced
			if got := db.Stats().Recovery.RecordsApplied; got != killedWriterKeys {
				t.Errorf("recovered %d records from the log, want %d", got, killedWriterKeys)
			}
			for i := range killedWriterKeys {
				key := fmt.Sprintf("key%03d", i)
				if got, found := mustGet(t, db, key); !found || got != "value" {
					t.Fatalf("Get(%s) after the kill = %q, %v; want \"value\", true", key, got, found)
				}
			}
		})
	}
}

// writeUntilKilled runs in the child process. It never closes the database.
func writeUntilKilled(t *testing.T, dir string, mode engine.SyncMode) {
	// an hour, so no background fsync runs before the kill
	db := openWithSync(t, dir, mode, time.Hour)
	for i := range killedWriterKeys {
		mustPut(t, db, fmt.Sprintf("key%03d", i), "value")
	}
	fmt.Println("ready")

	// stdin closes if the parent dies first, so the child is never left behind
	io.Copy(io.Discard, os.Stdin)
	t.Fatal("the parent went away without killing this process")
}

// killWriterWhenReady re-runs the current subtest as a child process and kills
// it once it has written every key.
func killWriterWhenReady(t *testing.T, dir string) {
	t.Helper()

	child := exec.Command(os.Args[0], "-test.run=^"+strings.ReplaceAll(t.Name(), "/", "$/^")+"$",
		"-test.timeout=1m")
	child.Env = append(os.Environ(), killedWriterDir+"="+dir)

	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatalf("child stdin: %v", err)
	}
	defer stdin.Close()
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatalf("child stdout: %v", err)
	}
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}

	ready := false
	var output []string
	lines := bufio.NewScanner(stdout)
	for !ready && lines.Scan() {
		output = append(output, lines.Text())
		ready = lines.Text() == "ready"
	}

	if err := child.Process.Kill(); err != nil && ready {
		t.Fatalf("kill child: %v", err)
	}
	child.Wait() // always an error: the child was killed

	if !ready {
		t.Fatalf("child stopped before it was ready:\n%s", strings.Join(output, "\n"))
	}
}
