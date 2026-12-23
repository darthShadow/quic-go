package congestion

import (
	"fmt"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/utils"
)

func assertLossPolicy(t *testing.T, b *bbr3Sender, noLower bool, percent uint8) {
	t.Helper()
	b.mode = b3ProbeBW
	b.cycleIdx = b3ProbeCruise
	b.lossInRound = true
	b.bwLo = 10000
	b.inflightLo = 10000
	b.bwLatest = 1
	b.inflightLatest = 1
	b.adaptLowerBounds()
	if got := b.bwLo == 10000; got != noLower {
		t.Errorf("noLower = %t, want %t (bwLo=%d)", got, noLower, b.bwLo)
	}
	high, _ := b.isInflightTooHigh(&b3RS{lost: 300, txInFlight: 10000})
	if want := percent == 2 || percent == 0; high != want {
		t.Errorf("3 percent loss above threshold=%d: got %t, want %t", percent, high, want)
	}
}

func TestBBRLossResponseConfig(t *testing.T) {
	for _, noLower := range []bool{false, true} {
		for _, percent := range []uint8{2, 5} {
			t.Run(fmt.Sprintf("noLower=%t/threshold=%d", noLower, percent), func(t *testing.T) {
				first := NewBBR3Sender(DefaultClock{}, utils.NewRTTStats(), 1200, 38400, 12000000, SenderConfig{NoLowerBounds: noLower, LossThresholdPercent: percent})
				secondPercent := uint8(7) - percent
				second := NewBBR3Sender(DefaultClock{}, utils.NewRTTStats(), 1200, 38400, 12000000, SenderConfig{NoLowerBounds: !noLower, LossThresholdPercent: secondPercent})
				assertLossPolicy(t, first, noLower, percent)
				assertLossPolicy(t, second, !noLower, secondPercent)
				assertLossPolicy(t, first, noLower, percent)
			})
		}
	}
}

// While probing up, inflightHi grows by at most one packet per acknowledged packet.
func TestBBR3InflightHiSlope(t *testing.T) {
	b := newBBR3TestPath(utils.NewRTTStats()).sender
	window := 4 * uint64(b.mss)
	b.mode, b.cycleIdx = b3ProbeBW, b3ProbeUp
	b.cwnd = window
	b.raiseInflightHiSlope()
	for round := range 12 {
		b.inflightHi = window
		b.cwndLimited, b.roundStart = true, false
		b.probeInflightHiUpward(&b3RS{ackedSacked: window})
		if grown := b.inflightHi - window; grown > window {
			t.Fatalf("round %d: inflightHi grew %d bytes for %d acknowledged", round, grown, window)
		}
		b.raiseInflightHiSlope()
	}
}

// An unset send time means now, on a clock that starts before its base too.
func TestBBR3InflightAtSendTimeNegativeClock(t *testing.T) {
	b := newBBR3TestPath(utils.NewRTTStats()).sender
	b.now = monotime.Time(-time.Hour)
	b.bwHi[1] = 1_000_000
	const inflight = 10 * 1200
	if got := b.packetsInNetAtEdt(inflight); got < inflight {
		t.Errorf("%d of %d bytes in flight are left for a packet sent now", got, inflight)
	}
}
