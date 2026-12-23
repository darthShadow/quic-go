package congestion

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
)

const (
	bbr3LinkRate    = 1_250_000 // bytes per second
	bbr3LinkRTT     = 40 * time.Millisecond
	bbr3LinkQueue   = 60 * time.Millisecond // the longest queue the link holds
	bbr3LinkReorder = 3                     // packets acknowledged later before a packet is lost
	bbr3LinkMSS     = protocol.ByteCount(1200)
)

type bbr3LinkPacket struct {
	number       protocol.PacketNumber
	sent, arrive monotime.Time
	lost         bool
}

// bbr3Link is a bottleneck with a bounded queue and seeded random loss.
// The sender on it is never short of data.
type bbr3Link struct {
	path     *bbr3TestPath
	rng      *rand.Rand
	permille int // packets lost at random
	queue    []bbr3LinkPacket
	inflight protocol.ByteCount
	free     monotime.Time // when the link has sent everything queued
	nextPN   protocol.PacketNumber
}

func newBBR3Link(permille int) *bbr3Link {
	return &bbr3Link{path: newBBR3TestPath(utils.NewRTTStats()), rng: rand.New(rand.NewPCG(1, 1)), permille: permille}
}

func (l *bbr3Link) lose(i int) {
	l.inflight -= bbr3LinkMSS
	l.path.sender.OnCongestionEvent(l.queue[i].number, bbr3LinkMSS, 0)
}

// step delivers what has arrived, sends what the sender allows, and advances the clock to the next event.
func (l *bbr3Link) step(onAck func()) {
	b := l.path.sender
	now := l.path.clock.Now()
	arrives := func(p bbr3LinkPacket) bool { return !p.lost }
	for {
		i := slices.IndexFunc(l.queue, arrives)
		if i < 0 || l.queue[i].arrive > now {
			break
		}
		acked := l.queue[i]
		l.path.rttStats.UpdateRTT(now.Sub(acked.sent), 0)
		prior := l.inflight
		for l.queue[0].lost && l.queue[0].number+bbr3LinkReorder <= acked.number {
			l.lose(0)
			l.queue = l.queue[1:]
		}
		i = slices.IndexFunc(l.queue, arrives)
		l.queue = slices.Delete(l.queue, i, i+1)
		b.OnPacketAcked(acked.number, bbr3LinkMSS, prior, now)
		l.inflight -= bbr3LinkMSS
		onAck()
	}
	for b.CanSend(l.inflight) && b.HasPacingBudget(now) {
		l.nextPN++
		l.inflight += bbr3LinkMSS
		b.OnPacketSent(now, l.inflight, l.nextPN, bbr3LinkMSS, true)
		p := bbr3LinkPacket{number: l.nextPN, sent: now}
		l.free = max(l.free, now)
		if l.free.Sub(now) > bbr3LinkQueue || l.rng.IntN(1000) < l.permille {
			p.lost = true
		} else {
			l.free = l.free.Add(time.Duration(bbr3LinkMSS) * time.Second / bbr3LinkRate)
			p.arrive = l.free.Add(bbr3LinkRTT)
		}
		l.queue = append(l.queue, p)
	}
	next := now.Add(10 * time.Millisecond)
	if i := slices.IndexFunc(l.queue, arrives); i >= 0 {
		next = min(next, l.queue[i].arrive)
	} else {
		// Nothing else arrives. A connection finds the lost tail with a probe timeout.
		for i := range l.queue {
			l.lose(i)
		}
		l.queue = l.queue[:0]
	}
	if b.CanSend(l.inflight) {
		next = min(next, b.TimeUntilSend(l.inflight))
	}
	if next <= now {
		next = now.Add(time.Microsecond)
	}
	l.path.clock.Advance(next.Sub(now))
}

// On a link that loses one packet in a thousand, the sender goes through loss recovery
// and ProbeRTT, and leaves both again.
func TestBBR3FullCycle(t *testing.T) {
	l := newBBR3Link(1)
	b := l.path.sender
	start := l.path.clock.Now()
	var (
		probeRTTSince, recoverySince     monotime.Time
		longestProbeRTT, longestRecovery time.Duration
	)
	onAck := func() {
		now := l.path.clock.Now()
		switch {
		case b.mode != b3ProbeRTT:
			probeRTTSince = 0
		case probeRTTSince == 0:
			probeRTTSince = now
		default:
			longestProbeRTT = max(longestProbeRTT, now.Sub(probeRTTSince))
		}
		switch {
		case !b.InRecovery():
			recoverySince = 0
		case recoverySince == 0:
			recoverySince = now
		default:
			longestRecovery = max(longestRecovery, now.Sub(recoverySince))
		}
	}
	for l.path.clock.Now().Sub(start) < 20*time.Second {
		l.step(onAck)
	}
	if longestProbeRTT == 0 || longestProbeRTT > time.Second {
		t.Errorf("longest ProbeRTT: %s", longestProbeRTT)
	}
	if longestRecovery == 0 || longestRecovery > time.Second {
		t.Errorf("longest recovery: %s", longestRecovery)
	}
}

// Losses that all turn out to be spurious don't leave the window reduced.
func TestBBR3UndoesSpuriousLoss(t *testing.T) {
	l := newBBR3Link(0)
	b := l.path.sender
	start := l.path.clock.Now()
	for l.path.clock.Now().Sub(start) < 6*time.Second || b.mode != b3ProbeBW || b.cycleIdx != b3ProbeCruise {
		if l.path.clock.Now().Sub(start) > time.Minute {
			t.Fatal("the sender never cruised")
		}
		l.step(func() {})
	}
	before := b.GetCongestionWindow()

	const lost = 10
	var numbers []protocol.PacketNumber
	for i := range lost {
		numbers = append(numbers, l.queue[i].number)
		l.lose(i)
	}
	l.queue = l.queue[lost:]
	// The window shrinks when the round with the losses ends, a round trip later.
	for lostAt := l.path.clock.Now(); b.GetCongestionWindow() >= before; {
		if l.path.clock.Now().Sub(lostAt) > time.Second {
			t.Fatalf("cwnd=%d a second after %d losses, was %d", b.GetCongestionWindow(), lost, before)
		}
		l.step(func() {})
	}
	for _, pn := range numbers {
		b.OnSpuriousLoss(pn)
	}
	if window := b.GetCongestionWindow(); window < before {
		t.Errorf("cwnd=%d after the losses were undone, was %d", window, before)
	}
}
