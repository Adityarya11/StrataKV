package main

import (
	"fmt"
	"io"
	"runtime"
	"runtime/metrics"
	"time"

	stratakv "github.com/Adityarya11/StrataKV/v2/engine"
)

// heapSampleEvery is short enough to see the spike of a flush, which builds the
// whole segment in memory.
const heapSampleEvery = 10 * time.Millisecond

// seenCompaction is one compaction the engine started by itself.
type seenCompaction struct {
	at         time.Duration // when a poll saw it, from the start of the window
	duration   time.Duration
	bytesAfter int64
}

// compactionLog collects automatic compactions from polls of Stats, which only
// describes the last one. If several finish between two polls, the earlier ones
// are counted in missed.
type compactionLog struct {
	counted int // Stats.Compactions at the last poll
	runs    []seenCompaction
	missed  int
}

// observe adds what happened since the last poll and reports whether there was a
// new compaction.
func (l *compactionLog) observe(stats stratakv.Stats, at time.Duration) bool {
	added := stats.Compactions - l.counted
	if added == 0 {
		return false
	}

	l.counted = stats.Compactions
	l.missed += added - 1
	l.runs = append(l.runs, seenCompaction{
		at:         at,
		duration:   stats.LastCompaction.Duration,
		bytesAfter: stats.LastCompaction.BytesAfter,
	})

	return true
}

// print writes one line per compaction. Times are when a poll saw it, up to a
// second after it ended, and negative during the warm-up.
func (l *compactionLog) print(w io.Writer) {
	fmt.Fprintf(w, "auto-compact: %d since the load, %d of them unseen between polls\n",
		len(l.runs)+l.missed, l.missed)

	for _, run := range l.runs {
		fmt.Fprintf(w, "  seen at %+6.1fs  took %-8v  %.1f MiB after\n",
			run.at.Seconds(), run.duration.Round(100*time.Microsecond), mib(run.bytesAfter))
	}
}

func mib(bytes int64) float64 { return float64(bytes) / (1 << 20) }

// trackPeakHeap samples the heap until done is closed, then returns the largest
// size it saw. That counts garbage the collector hasn't freed yet, because the
// process needs that memory too.
func trackPeakHeap(done <-chan struct{}) uint64 {
	runtime.GC() // don't count garbage from before the start

	heap := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	tick := time.NewTicker(heapSampleEvery)
	defer tick.Stop()

	var peak uint64
	for {
		metrics.Read(heap)
		peak = max(peak, heap[0].Value.Uint64())

		select {
		case <-done:
			return peak
		case <-tick.C:
		}
	}
}
