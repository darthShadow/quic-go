package utils

import (
	"runtime"
	"sync/atomic"

	"github.com/quic-go/quic-go/internal/monotime"
)

// DeliveryRateSnapshot is one delivery-rate estimate. A snapshot is immutable once
// published, so a reader that loads it sees all three fields from the same estimate.
type DeliveryRateSnapshot struct {
	// Rate is the delivery rate estimate in bytes per second.
	Rate uint64
	// AppLimited reports that the delivery sample behind the estimate was taken while
	// the sender was not filling the path.
	AppLimited bool
	// SampledAt is when the estimate was set. See ConnectionStats.DeliveryRateTime.
	SampledAt monotime.Time
}

// ConnectionStats stores stats for the connection. See the public
// ConnectionStats struct in connection.go for more information
type ConnectionStats struct {
	CongestionWindow atomic.Uint64
	// DeliveryRate is nil until the sender reports its first estimate, and stays nil
	// for a sender that has none. It is nil again after a path migration, until the new
	// path's sender has its first estimate.
	DeliveryRate atomic.Pointer[DeliveryRateSnapshot]
	// MTU mirrors the path MTU discoverer's current size for readers outside the
	// connection's run loop, which must not touch the discoverer itself.
	MTU atomic.Uint32

	BytesSent       atomic.Uint64
	PacketsSent     atomic.Uint64
	BytesReceived   atomic.Uint64
	PacketsReceived atomic.Uint64
	BytesLost       atomic.Int64
	PacketsLost     atomic.Int64

	// The acked1RTT fields hold one pair of times, read and written with
	// LastAcked1RTT and SetLastAcked1RTT. acked1RTTSeq is odd while the pair changes.
	acked1RTTSeq    atomic.Uint64
	acked1RTTSentAt atomic.Int64
	acked1RTTRecvAt atomic.Int64
}

// lastAcked1RTTReadAttempts bounds how often LastAcked1RTT reads a pair that is changing.
const lastAcked1RTTReadAttempts = 8

// SetLastAcked1RTT publishes the send time of an acknowledged 1-RTT packet together
// with the time its acknowledgment arrived. Only one goroutine may call it, or
// ClearLastAcked1RTT.
func (s *ConnectionStats) SetLastAcked1RTT(sentAt, recvAt monotime.Time) {
	// With one writer, a load and two stores keep the sequence without an atomic add.
	seq := s.acked1RTTSeq.Load()
	s.acked1RTTSeq.Store(seq + 1)
	s.acked1RTTSentAt.Store(int64(sentAt))
	s.acked1RTTRecvAt.Store(int64(recvAt))
	s.acked1RTTSeq.Store(seq + 2)
}

// ClearLastAcked1RTT resets both times to zero. Only the goroutine that calls
// SetLastAcked1RTT may call it.
func (s *ConnectionStats) ClearLastAcked1RTT() {
	s.SetLastAcked1RTT(0, 0)
}

// LastAcked1RTT returns the two times of one SetLastAcked1RTT call, or zero times
// before the first call and after ClearLastAcked1RTT. It can be called from any
// goroutine. It also returns zero times if the pair changes during every attempt.
func (s *ConnectionStats) LastAcked1RTT() (sentAt, recvAt monotime.Time) {
	for range lastAcked1RTTReadAttempts {
		seq := s.acked1RTTSeq.Load()
		sentAt = monotime.Time(s.acked1RTTSentAt.Load())
		recvAt = monotime.Time(s.acked1RTTRecvAt.Load())
		if seq&1 == 0 && s.acked1RTTSeq.Load() == seq {
			return sentAt, recvAt
		}
		runtime.Gosched()
	}
	return 0, 0
}
