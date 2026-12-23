package ackhandler

import (
	"fmt"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
)

func TestACKDecimationCadence(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			h := NewReceivedPacketHandler(utils.DefaultLogger)
			if enabled {
				h.EnableACKDecimation(utils.NewRTTStats())
			}
			now := monotime.Time(time.Second)
			for n := 1; n <= 120; n++ {
				if err := h.ReceivedPacket(protocol.PacketNumber(n), protocol.ECT0, protocol.Encryption1RTT, now, true); err != nil {
					t.Fatal(err)
				}
				want := n%2 == 0
				if enabled && n > 100 {
					want = (n-100)%10 == 0
				}
				if got := h.GetAckFrame(protocol.Encryption1RTT, now, true) != nil; got != want {
					t.Fatalf("packet %d ACK=%t, want %t", n, got, want)
				}
			}
			if err := h.ReceivedPacket(122, protocol.ECT0, protocol.Encryption1RTT, now, true); err != nil {
				t.Fatal(err)
			}
			if h.GetAckFrame(protocol.Encryption1RTT, now, true) == nil {
				t.Fatal("gap does not trigger an immediate ACK")
			}
		})
	}
}

func TestACKDecimationCountsAllPackets(t *testing.T) {
	h := NewReceivedPacketHandler(utils.DefaultLogger)
	h.EnableACKDecimation(utils.NewRTTStats())
	now := monotime.Time(time.Second)
	for n := 1; n <= 110; n++ {
		if err := h.ReceivedPacket(protocol.PacketNumber(n), protocol.ECT0, protocol.Encryption1RTT, now, n > 100); err != nil {
			t.Fatal(err)
		}
		if got, want := h.GetAckFrame(protocol.Encryption1RTT, now, true) != nil, n == 110; got != want {
			t.Fatalf("packet %d ACK=%t, want %t", n, got, want)
		}
	}
}

func TestACKDecimationQuickAckAfterGap(t *testing.T) {
	for _, tc := range []struct {
		name     string
		enabled  bool
		ackOfAck bool         // the peer acknowledged an ACK of 150, so packets up to 150 are dropped
		want     map[int]bool // packets 152-157 that get an immediate ACK
	}{
		// Packet 151 is lost. With decimation each of the first four packets
		// after the gap is acknowledged at once; the fifth falls back to the cadence.
		{"on", true, false, map[int]bool{152: true, 153: true, 154: true, 155: true}},
		// The gap sits just above the ignore limit, so no older range is left below it.
		{"on at the ignore limit", true, true, map[int]bool{152: true, 153: true, 154: true, 155: true}},
		// Without decimation only the one-shot gap ACK at 152 is extra; the
		// two-packet cadence ACKs 154 and 156.
		{"off", false, false, map[int]bool{152: true, 154: true, 156: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewReceivedPacketHandler(utils.DefaultLogger)
			if tc.enabled {
				h.EnableACKDecimation(utils.NewRTTStats())
			}
			now := monotime.Time(time.Second)
			for n := 1; n <= 157; n++ {
				if n == 151 {
					continue
				}
				if err := h.ReceivedPacket(protocol.PacketNumber(n), protocol.ECT0, protocol.Encryption1RTT, now, true); err != nil {
					t.Fatal(err)
				}
				if n < 152 {
					h.GetAckFrame(protocol.Encryption1RTT, now, true)
					if n == 150 && tc.ackOfAck {
						h.IgnorePacketsBelow(151)
					}
					continue
				}
				if got := h.GetAckFrame(protocol.Encryption1RTT, now, true) != nil; got != tc.want[n] {
					t.Fatalf("packet %d ACK=%t, want %t", n, got, tc.want[n])
				}
			}
		})
	}
}

func TestACKDecimationDelay(t *testing.T) {
	for _, rtt := range []time.Duration{0, 40 * time.Millisecond, 200 * time.Millisecond} {
		t.Run(rtt.String(), func(t *testing.T) {
			h := NewReceivedPacketHandler(utils.DefaultLogger)
			stats := utils.NewRTTStats()
			h.EnableACKDecimation(stats)
			if rtt > 0 {
				stats.UpdateRTT(rtt, 0)
				stats.UpdateRTT(2*rtt, 0) // The bound uses min RTT, not the latest sample.
			}
			now := monotime.Time(time.Second)
			for n := 1; n <= 103; n++ {
				if err := h.ReceivedPacket(protocol.PacketNumber(n), protocol.ECT0, protocol.Encryption1RTT, now, true); err != nil {
					t.Fatal(err)
				}
				if n <= 100 {
					h.GetAckFrame(protocol.Encryption1RTT, now, true)
					continue
				}
				want := MaxAckDelay
				if rtt > 0 {
					want = min(want, rtt/4)
				}
				if got := h.GetAlarmTimeout().Sub(monotime.Time(time.Second)); got != want {
					t.Fatalf("packet %d alarm=%s, want %s", n, got, want)
				}
				now = now.Add(time.Millisecond)
			}
		})
	}
}
