package congestion

import (
	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/qlogwriter"
)

// A Clock returns the current time
type Clock interface {
	Now() monotime.Time
}

// DefaultClock implements the Clock interface using the Go stdlib clock.
type DefaultClock struct{}

var _ Clock = DefaultClock{}

// Now gets the current time
func (DefaultClock) Now() monotime.Time {
	return monotime.Now()
}

// SenderConfig selects the sender and its connection-local BBR loss policy.
// Zero values preserve the upstream sender and BBR's 2 percent loss threshold.
type SenderConfig struct {
	BBRv3                bool
	NoLowerBounds        bool
	LossThresholdPercent uint8
}

// NewSender constructs the congestion sender for a path. bytesInFlight reports the
// sent packet handler's current bytes in flight, which BBRv3 reads for each packet
// sent; it may be nil, which reports zero.
func NewSender(clock Clock, rtt *utils.RTTStats, size protocol.ByteCount, qlogger qlogwriter.Recorder, config SenderConfig, bytesInFlight func() protocol.ByteCount) SendAlgorithm {
	if config.BBRv3 {
		b := NewBBR3Sender(clock, rtt, size, 32*size, protocol.MaxCongestionWindowPackets*size, config)
		b.qlogger = qlogger
		b.maybeQlogStateChange()
		return &bbr3Adapter{b: b, bytesInFlight: bytesInFlight}
	}
	return NewRenoSender(rtt, size, qlogger)
}

// SenderName reports the sender implementation used by NewSender.
func SenderName(sender SendAlgorithm) string {
	if _, ok := sender.(*bbr3Adapter); ok {
		return "bbr3"
	}
	return "cubic"
}
