package congestion

import (
	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
)

// A SendAlgorithm performs congestion control
type SendAlgorithm interface {
	TimeUntilSend() monotime.Time
	HasPacingBudget(now monotime.Time) bool
	OnPacketSent(sentTime monotime.Time, packetNumber protocol.PacketNumber, bytes protocol.ByteCount, isRetransmittable bool)
	// OnAppLimited marks two consecutive empty send opportunities with no
	// intervening Write, queued application data, pending Write, or flow-control limit.
	OnAppLimited(bytesInFlight protocol.ByteCount)
	// OnAckReceived reports the receive time of the ACK frame whose newly
	// acknowledged packets follow in OnPacketAcked calls.
	OnAckReceived(rcvTime monotime.Time)
	CanSend(bytesInFlight protocol.ByteCount) bool
	GetCongestionWindow() protocol.ByteCount
	MaybeExitSlowStart()
	OnPacketAcked(number protocol.PacketNumber, priorInFlight protocol.ByteCount)
	OnCongestionEvent(number protocol.PacketNumber)
	OnSpuriousLoss(number protocol.PacketNumber)
	SetMaxDatagramSize(protocol.ByteCount)
}

// A DeliveryRateReporter is a SendAlgorithm that also reports its delivery rate
// estimate. A sender without an estimate does not implement it.
type DeliveryRateReporter interface {
	// DeliveryRateEstimate returns the estimate in bytes per second, whether the delivery
	// sample behind it was taken while app-limited, and the ACK time of the sample, or of
	// the loss lower bound, that sets it. The time can move back. ok is false until the
	// sender has an estimate.
	DeliveryRateEstimate() (rate uint64, appLimited bool, sampledAt monotime.Time, ok bool)
}
