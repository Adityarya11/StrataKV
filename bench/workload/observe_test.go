package main

import (
	"runtime"
	"testing"
	"time"

	stratakv "github.com/Adityarya11/StrataKV/v2/engine"
)

func statsWith(compactions int, duration time.Duration, bytesAfter int64) stratakv.Stats {
	return stratakv.Stats{
		Compactions:    compactions,
		LastCompaction: stratakv.CompactionResult{Duration: duration, BytesAfter: bytesAfter},
	}
}

func TestCompactionLogRecordsEachNewCompactionOnce(t *testing.T) {
	// two ran before the log started, during the load
	log := compactionLog{counted: 2}

	if log.observe(statsWith(2, time.Second, 10), 1*time.Second) {
		t.Error("a compaction from before the log started was reported as new")
	}
	if !log.observe(statsWith(3, 40*time.Millisecond, 100), 2*time.Second) {
		t.Error("the third compaction was not reported")
	}
	if log.observe(statsWith(3, 40*time.Millisecond, 100), 3*time.Second) {
		t.Error("the third compaction was reported twice")
	}

	want := seenCompaction{at: 2 * time.Second, duration: 40 * time.Millisecond, bytesAfter: 100}
	if len(log.runs) != 1 || log.runs[0] != want {
		t.Errorf("runs = %+v, want only %+v", log.runs, want)
	}
	if log.missed != 0 {
		t.Errorf("missed = %d, want 0", log.missed)
	}
}

func TestCompactionLogCountsRunsBetweenPolls(t *testing.T) {
	var log compactionLog

	log.observe(statsWith(3, 50*time.Millisecond, 200), time.Second)

	if len(log.runs) != 1 {
		t.Fatalf("got %d runs, want only the last one, which Stats describes", len(log.runs))
	}
	if log.missed != 2 {
		t.Errorf("missed = %d, want 2", log.missed)
	}
}

func TestTrackPeakHeapKeepsAPeakThatWasFreed(t *testing.T) {
	const size = 64 << 20

	done := make(chan struct{})
	peak := make(chan uint64)
	go func() { peak <- trackPeakHeap(done) }()

	block := make([]byte, size)
	time.Sleep(50 * heapSampleEvery) // long enough for a sample while it is alive
	runtime.KeepAlive(block)
	block = nil
	runtime.GC()

	close(done)
	if got := <-peak; got < size {
		t.Errorf("peak = %d bytes, want at least the %d that were allocated", got, size)
	}
}
