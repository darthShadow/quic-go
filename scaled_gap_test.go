package quic

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/internal/wire"
)

func TestScaledGapMatchesUpstream(t *testing.T) {
	for seed := uint64(0); seed < 400; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 0))
			scaled := newReceiveStreamWithWindow(48<<20, true).frameQueue
			upstream := newFrameSorter()
			upstream.gapLimit = (48<<20)/1024 + 1
			for step := 0; step < 600; step++ {
				offset := protocol.ByteCount(rng.IntN(4096))
				data := make([]byte, rng.IntN(64))
				gotErr := scaled.Push(data, offset, nil)
				wantErr := upstream.Push(data, offset, nil)
				if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
					t.Fatalf("step %d offset %d len %d: error = %v, want %v", step, offset, len(data), gotErr, wantErr)
				}
				if got, want := flattenGaps(scaled), flattenGaps(upstream); !slices.Equal(got, want) {
					t.Fatalf("step %d offset %d len %d: gaps = %v, want %v", step, offset, len(data), got, want)
				}
				if len(scaled.queue) != len(upstream.queue) {
					t.Fatalf("step %d: queue lengths = %d, want %d", step, len(scaled.queue), len(upstream.queue))
				}
				for key := range scaled.queue {
					if _, ok := upstream.queue[key]; !ok {
						t.Fatalf("step %d: unexpected queue key %d", step, key)
					}
				}
				if rng.IntN(4) == 0 {
					gotOffset, gotData, _ := scaled.Pop()
					wantOffset, wantData, _ := upstream.Pop()
					if gotOffset != wantOffset || !slices.Equal(gotData, wantData) {
						t.Fatalf("step %d: pop = (%d, %v), want (%d, %v)", step, gotOffset, gotData, wantOffset, wantData)
					}
				}
			}
		})
	}
}

func flattenGaps(s *frameSorter) []byteInterval {
	var gaps []byteInterval
	for _, chunk := range s.gaps {
		gaps = append(gaps, chunk...)
	}
	return gaps
}

func newReceiveStreamWithWindow(window protocol.ByteCount, scaled bool) *ReceiveStream {
	rtt := utils.NewRTTStats()
	cfc := newConnectionFlowController(64<<20, 64<<20, nil, rtt, utils.DefaultLogger)
	c := Conn{config: &Config{InitialStreamReceiveWindow: uint64(window), MaxStreamReceiveWindow: 48 << 20, ScaledStreamGapLimit: scaled}, connFlowController: cfc, rttStats: rtt, logger: utils.DefaultLogger}
	c.peerParams.Store(&wire.TransportParameters{})
	return newReceiveStream(3, nil, c.newFlowController(3))
}

func TestScaledGapLimit(t *testing.T) {
	t.Run("48-MiB-scaled", func(t *testing.T) {
		s := newReceiveStreamWithWindow(48<<20, true)
		for i := 0; i < 2000; i++ {
			if err := s.handleStreamFrame(&wire.StreamFrame{Offset: protocol.ByteCount(i*4800 + 2400), Data: make([]byte, 2400)}, monotime.Now()); err != nil {
				t.Fatalf("burst %d: %v", i, err)
			}
		}
		if got := s.frameQueue.numGaps; got != 2001 {
			t.Fatalf("gaps=%d, want 2001", got)
		}
	})
	t.Run("default-limit", func(t *testing.T) {
		s := newReceiveStreamWithWindow(48<<20, false)
		for i := 1; i < maxStreamFrameSorterGaps; i++ {
			if err := s.handleStreamFrame(&wire.StreamFrame{Offset: protocol.ByteCount(2*i - 1), Data: []byte{1}}, monotime.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.handleStreamFrame(&wire.StreamFrame{Offset: protocol.ByteCount(2*maxStreamFrameSorterGaps - 1), Data: []byte{1}}, monotime.Now()); err == nil || err.Error() != "too many gaps in received data" {
			t.Fatalf("%d gaps: error=%v", maxStreamFrameSorterGaps+1, err)
		}
	})
	t.Run("small-window-keeps-default", func(t *testing.T) {
		s := newReceiveStreamWithWindow(1<<20, true)
		for i := 1; i < maxStreamFrameSorterGaps; i++ {
			if err := s.handleStreamFrame(&wire.StreamFrame{Offset: protocol.ByteCount(2*i - 1), Data: []byte{1}}, monotime.Now()); err != nil {
				t.Fatalf("gap %d: %v", i+1, err)
			}
		}
	})
	t.Run("current-window-growth", func(t *testing.T) {
		s := newReceiveStreamWithWindow(8<<20, true)
		for i := 1; i <= 8192; i++ {
			if err := s.handleStreamFrame(&wire.StreamFrame{Offset: protocol.ByteCount(2*i - 1), Data: []byte{1}}, monotime.Now()); err != nil {
				t.Fatalf("gap %d: %v", i+1, err)
			}
		}
		s.flowController.mutex.Lock()
		s.flowController.receiveWindowSize = 16 << 20
		s.flowController.mutex.Unlock()
		for i := 8193; i <= 16384; i++ {
			if err := s.handleStreamFrame(&wire.StreamFrame{Offset: protocol.ByteCount(2*i - 1), Data: []byte{1}}, monotime.Now()); err != nil {
				t.Fatalf("gap %d: %v", i+1, err)
			}
		}
		if err := s.handleStreamFrame(&wire.StreamFrame{Offset: 32769, Data: []byte{1}}, monotime.Now()); err == nil || err.Error() != "too many gaps in received data" {
			t.Fatalf("16386 gaps: error=%v", err)
		}
	})
	t.Run("crypto-default", func(t *testing.T) {
		s := newCryptoStream()
		for i := 1; i < maxStreamFrameSorterGaps; i++ {
			if err := s.HandleCryptoFrame(&wire.CryptoFrame{Offset: protocol.ByteCount(2*i - 1), Data: []byte{1}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.HandleCryptoFrame(&wire.CryptoFrame{Offset: protocol.ByteCount(2*maxStreamFrameSorterGaps - 1), Data: []byte{1}}); err == nil || err.Error() != "too many gaps in received data" {
			t.Fatalf("CRYPTO %d gaps: error=%v", maxStreamFrameSorterGaps+1, err)
		}
	})
}
