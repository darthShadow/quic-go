package congestion

import (
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/testutils/events"
)

// TestBBR3AdapterDerivesSenderInputs drives a BBRv3 sender through the SendAlgorithm
// interface, as the sent packet handler does: it reports no packet sizes and no ACK
// receive time with each event.
func TestBBR3AdapterDerivesSenderInputs(t *testing.T) {
	clock := new(mockClock)
	clock.Advance(time.Second)
	recorder := &events.Recorder{}
	var inflight protocol.ByteCount
	sender := NewSender(clock, utils.NewRTTStats(), 1200, recorder, SenderConfig{BBRv3: true}, func() protocol.ByteCount { return inflight })
	b := sender.(*bbr3Adapter).b

	inflight = 1200
	sender.OnPacketSent(clock.Now(), 1, 1200, true)
	inflight = 2400
	sender.OnPacketSent(clock.Now(), 2, 1200, true)
	if b.inflight != 2400 {
		t.Errorf("sender inflight after two sends = %d, want 2400 from the callback", b.inflight)
	}
	sender.OnCongestionEvent(1)
	if b.lost != 1200 {
		t.Errorf("sender lost = %d, want 1200, the size recorded at send time", b.lost)
	}
	clock.Advance(10 * time.Millisecond)
	sender.OnAckReceived(clock.Now())
	sender.OnPacketAcked(2, 1200)
	if b.delivered != 1200 {
		t.Errorf("sender delivered = %d, want 1200, the size recorded at send time", b.delivered)
	}
	sender.OnSpuriousLoss(1)
	states := recorder.Events(qlog.CongestionStateUpdated{})
	if len(states) < 2 {
		t.Fatalf("congestion events = %v, want slow start and recovery", states)
	}
	if got := states[0].(qlog.CongestionStateUpdated).State; got != qlog.CongestionStateSlowStart {
		t.Errorf("initial qlog state = %v, want slow start", got)
	}
	if got := states[1].(qlog.CongestionStateUpdated).State; got != qlog.CongestionStateRecovery {
		t.Errorf("loss qlog state = %v, want recovery", got)
	}
}

// deliveryRate returns what the sender reports for ConnectionStats once it has processed
// the events so far.
func deliveryRate(t *testing.T, b *bbr3Sender) (rate uint64, appLimited bool, sampledAt monotime.Time) {
	t.Helper()
	b.GetCongestionWindow() // runs the pending ACK batch, as the sent packet handler does first
	rate, appLimited, sampledAt, ok := (&bbr3Adapter{b: b}).DeliveryRateEstimate()
	if !ok {
		t.Fatal("the sender has no delivery rate estimate")
	}
	return rate, appLimited, sampledAt
}

// TestBBR3DeliveryRateAppLimitedFollowsSample checks that the reported app-limited flag
// describes the delivery sample behind the reported rate, not the sender's state when the
// flag is read.
func TestBBR3DeliveryRateAppLimitedFollowsSample(t *testing.T) {
	t.Run("sample taken while app-limited", func(t *testing.T) {
		rttStats := utils.NewRTTStats()
		rttStats.UpdateRTT(bbr3TestRTT, 0)
		p := newBBR3TestPath(rttStats)
		p.sender.OnAppLimited(0)
		p.sender.OnPacketSent(p.clock.Now(), 1200, 1, 1200, true)
		p.clock.Advance(bbr3TestRTT)
		p.sender.OnPacketAcked(1, 1200, 1200, p.clock.Now())
		rate, appLimited, _ := deliveryRate(t, p.sender)
		if rate == 0 || !appLimited {
			t.Errorf("rate=%d appLimited=%t after a sample taken while app-limited, want an estimate flagged app-limited", rate, appLimited)
		}
	})

	t.Run("flight drains after a saturated transfer", func(t *testing.T) {
		p := newBBR3TestPath(utils.NewRTTStats())
		p.advance(t, 4*bbr3TestRTT)
		rate, appLimited, _ := deliveryRate(t, p.sender)
		if rate == 0 || appLimited {
			t.Fatalf("saturated transfer: rate=%d appLimited=%t, want an estimate that is not app-limited", rate, appLimited)
		}
		// The application stops sending and the flight is acknowledged.
		for _, pkt := range p.pending {
			if due := pkt.sent.Add(bbr3TestRTT); due > p.clock.Now() {
				p.clock.Advance(due.Sub(p.clock.Now()))
			}
			p.rttStats.UpdateRTT(p.clock.Now().Sub(pkt.sent), 0)
			p.sender.OnPacketAcked(pkt.number, 1200, p.inflight, p.clock.Now())
			p.inflight -= 1200
		}
		p.pending = nil
		rate, appLimited, _ = deliveryRate(t, p.sender)
		if p.sender.appLimited == 0 {
			t.Fatal("the drained sender does not mark itself app-limited, so the check below proves nothing")
		}
		if rate == 0 || appLimited {
			t.Errorf("after the flight drained: rate=%d appLimited=%t, want an estimate that is not app-limited, as every sample behind it was taken while saturated", rate, appLimited)
		}
	})
}

// TestBBR3DeliveryRateTimeMovesOnDelivery checks that the reported time moves only when an
// ACK delivers data. The sender restarts its own delivery clock on the first send after
// idle, which is not a delivery.
func TestBBR3DeliveryRateTimeMovesOnDelivery(t *testing.T) {
	rttStats := utils.NewRTTStats()
	rttStats.UpdateRTT(bbr3TestRTT, 0)
	p := newBBR3TestPath(rttStats)
	b := p.sender
	b.OnPacketSent(p.clock.Now(), 1200, 1, 1200, true)
	p.clock.Advance(bbr3TestRTT)
	delivered := p.clock.Now()
	b.OnPacketAcked(1, 1200, 1200, delivered)
	if _, _, at := deliveryRate(t, b); at != delivered {
		t.Fatalf("time after the delivery = %v, want the ACK time %v", at, delivered)
	}

	p.clock.Advance(time.Second)
	b.OnPacketSent(p.clock.Now(), 1200, 2, 1200, true)
	if _, _, at := deliveryRate(t, b); at != delivered {
		t.Errorf("time after a send following idle = %v, want the last delivery %v", at, delivered)
	}
}
