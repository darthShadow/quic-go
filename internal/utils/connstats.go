package utils

import (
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
}
