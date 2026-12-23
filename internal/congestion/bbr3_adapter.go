package congestion

import (
	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
)

// bbr3Adapter presents a bbr3Sender as a SendAlgorithm. BBR builds its delivery rate
// samples from byte counts and event times that SendAlgorithm does not carry, so the
// adapter supplies them: bytes in flight from the sent packet handler, packet sizes
// from the sender's own per-packet records, and the receive time of each ACK frame
// from OnAckReceived.
type bbr3Adapter struct {
	b             *bbr3Sender
	bytesInFlight func() protocol.ByteCount // may be nil
	ackTime       monotime.Time             // receive time of the ACK frame being processed
}

var (
	_ SendAlgorithm        = &bbr3Adapter{}
	_ DeliveryRateReporter = &bbr3Adapter{}
)

func (a *bbr3Adapter) inFlight() protocol.ByteCount {
	if a.bytesInFlight == nil {
		return 0
	}
	return a.bytesInFlight()
}

func (a *bbr3Adapter) TimeUntilSend() monotime.Time { return a.b.TimeUntilSend(0) }

func (a *bbr3Adapter) HasPacingBudget(now monotime.Time) bool { return a.b.HasPacingBudget(now) }

func (a *bbr3Adapter) OnPacketSent(sentTime monotime.Time, pn protocol.PacketNumber, bytes protocol.ByteCount, isRetransmittable bool) {
	a.b.OnPacketSent(sentTime, a.inFlight(), pn, bytes, isRetransmittable)
}

func (a *bbr3Adapter) OnAppLimited(bytesInFlight protocol.ByteCount) { a.b.OnAppLimited(bytesInFlight) }

func (a *bbr3Adapter) OnAckReceived(rcvTime monotime.Time) { a.ackTime = rcvTime }

func (a *bbr3Adapter) CanSend(bytesInFlight protocol.ByteCount) bool {
	return a.b.CanSend(bytesInFlight)
}

func (a *bbr3Adapter) GetCongestionWindow() protocol.ByteCount { return a.b.GetCongestionWindow() }

func (a *bbr3Adapter) MaybeExitSlowStart() { a.b.MaybeExitSlowStart() }

// OnPacketAcked reports a packet sent while this sender was in use. A packet the
// sender no longer records was dropped from its table after b3PruneAge; it counts as
// zero bytes.
func (a *bbr3Adapter) OnPacketAcked(pn protocol.PacketNumber, priorInFlight protocol.ByteCount) {
	var size protocol.ByteCount
	if p := a.b.pkts.get(pn); p != nil {
		size = protocol.ByteCount(p.size)
	}
	a.b.OnPacketAcked(pn, size, priorInFlight, a.ackTime)
}

// OnCongestionEvent reports a lost packet, or an ECN congestion signal for the
// largest acked packet. BBRv3 has no ECN response and the sent packet handler turns ECN
// off for it, so the signal does not arrive. A packet with no record has size zero, which
// BBR ignores.
func (a *bbr3Adapter) OnCongestionEvent(pn protocol.PacketNumber) {
	var size protocol.ByteCount
	if p := a.b.pkts.get(pn); p != nil {
		size = protocol.ByteCount(p.size)
	}
	a.b.OnCongestionEvent(pn, size, 0)
}

func (a *bbr3Adapter) OnSpuriousLoss(pn protocol.PacketNumber) { a.b.OnSpuriousLoss(pn) }

func (a *bbr3Adapter) SetMaxDatagramSize(s protocol.ByteCount) { a.b.SetMaxDatagramSize(s) }

// DeliveryRateEstimate reports the sender's bandwidth estimate (bw), whether the delivery
// sample behind it was taken while app-limited, and the ACK time of the sample that sets
// it. While the loss lower bound (bwLo) is below the maximum bandwidth, the estimate is
// that bound, with the time it was set and no app-limited flag. Otherwise the flag and the
// time follow the sample that sets the maximum, so they do not change when the flight
// drains; the sender's own app-limited state is not that flag. It reads sender state, so
// the caller must be the goroutine that drives the sender.
func (a *bbr3Adapter) DeliveryRateEstimate() (uint64, bool, monotime.Time, bool) {
	rate := a.b.bw()
	if rate == 0 {
		return 0, false, 0, false
	}
	if a.b.bwLo < a.b.maxBw() {
		return rate, false, a.b.bwLoTime, true
	}
	appLimited, sampledAt := a.b.maxBwSample()
	return rate, appLimited, sampledAt, true
}
