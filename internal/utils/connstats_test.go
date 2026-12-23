package utils

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/quic-go/quic-go/internal/monotime"
)

// TestLastAcked1RTTPairStaysCoherent reads the pair from several goroutines while one
// writes and clears it. Every pair the writer stores has a receive time of twice the
// send time, so any other pair mixes two writes.
func TestLastAcked1RTTPairStaysCoherent(t *testing.T) {
	const writes, readers = 200_000, 4
	const maxWrites = 10 * writes
	var stats ConnectionStats
	var done atomic.Bool
	var seen atomic.Int64
	var started, finished sync.WaitGroup
	started.Add(readers)
	for range readers {
		finished.Go(func() {
			started.Done()
			for !done.Load() {
				sentAt, recvAt := stats.LastAcked1RTT()
				if recvAt != 2*sentAt {
					t.Errorf("read the pair (%d, %d), which was never written", sentAt, recvAt)
					return
				}
				if sentAt != 0 {
					seen.Add(1)
				}
			}
		})
	}
	started.Wait()
	// The writer goes on until the readers have seen a pair, so that they overlap it,
	// but never past maxWrites.
	for i := 1; i <= writes || (i <= maxWrites && seen.Load() == 0 && !t.Failed()); i++ {
		if i%1000 == 0 {
			stats.ClearLastAcked1RTT()
			continue
		}
		stats.SetLastAcked1RTT(monotime.Time(i), monotime.Time(2*i))
	}
	done.Store(true)
	finished.Wait()
	if seen.Load() == 0 {
		t.Error("no reader saw a pair while the writer ran")
	}
}
