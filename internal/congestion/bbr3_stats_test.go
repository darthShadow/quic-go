package congestion

import (
	"testing"
	"time"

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
