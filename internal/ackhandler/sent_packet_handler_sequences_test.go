package ackhandler

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/congestion"
	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/internal/wire"
)

// This file runs every short sequence of sends, outages, ProbeNow calls, path
// probes and migrations against the real sentPacketHandler. A simulated peer
// acknowledges each delivered packet one round trip later, and advance fires the
// loss timer and sends the timeout probes as the connection's run loop does.

const simRTT = 100 * time.Millisecond

type simPacket struct {
	pn        protocol.PacketNumber
	at        monotime.Time
	size      protocol.ByteCount
	frame     int  // the application frame it carries, -1 for a PING
	pathProbe bool // sent on another path
	settled   bool // acknowledged or declared lost
}

type simAck struct {
	at monotime.Time
	pn protocol.PacketNumber
}

type recoverySim struct {
	h       *sentPacketHandler
	start   monotime.Time
	now     monotime.Time
	up      bool
	packets []*simPacket
	acks    []simAck
	frames  []bool // whether each application frame was acknowledged
	resend  []int
	faults  []string
	trace   func(string, ...any)
}

func (w *recoverySim) fault(oracle, format string, args ...any) {
	w.faults = append(w.faults, oracle+": "+fmt.Sprintf(format, args...))
	w.trace("FAULT "+oracle+": "+format, args...)
}

func newRecoverySim(bbr bool, trace func(string, ...any)) *recoverySim {
	start := monotime.Now()
	rtt := utils.NewRTTStats()
	rtt.UpdateRTT(simRTT, 0)
	h := NewSentPacketHandler(0, 1200, rtt, &utils.ConnectionStats{}, true, false, nil, protocol.PerspectiveClient,
		nil, utils.DefaultLogger, congestion.SenderConfig{BBRv3: bbr}).(*sentPacketHandler)
	h.pns.packetsUntilSkip = 1 << 30
	h.DropPackets(protocol.EncryptionInitial, start)
	h.DropPackets(protocol.EncryptionHandshake, start)
	return &recoverySim{h: h, start: start, now: start, up: true, trace: trace}
}

func (w *recoverySim) send(frame int, size protocol.ByteCount, pathProbe bool) {
	p := &simPacket{at: w.now, size: size, frame: frame, pathProbe: pathProbe}
	p.pn = w.h.PopPacketNumber(protocol.PacketNumberSpaceAppData)
	w.packets = append(w.packets, p)
	handler := &customFrameHandler{
		onLost: func(wire.Frame) {
			if p.settled {
				w.fault("accounting", "packet %d was settled twice", p.pn)
			}
			p.settled = true
			if frame >= 0 && !w.frames[frame] {
				w.resend = append(w.resend, frame)
			}
		},
		onAcked: func(wire.Frame) {
			if p.settled {
				w.fault("accounting", "packet %d was settled twice", p.pn)
			}
			p.settled = true
			if frame >= 0 {
				w.frames[frame] = true
			}
		},
	}
	w.trace("+%v send pn=%d frame=%d pathProbe=%t", w.now.Sub(w.start), p.pn, frame, pathProbe)
	w.h.SentPacket(w.now, p.pn, protocol.InvalidPacketNumber, nil,
		[]Frame{{Frame: &wire.PingFrame{}, Handler: handler}}, protocol.Encryption1RTT, protocol.ECNNon, size, false, pathProbe)
	if w.up {
		w.acks = append(w.acks, simAck{w.now.Add(simRTT), p.pn})
	}
}

// flush sends what the connection would send now: first timeout probes, then
// frames that were declared lost.
func (w *recoverySim) flush() {
	for i := 0; ; i++ {
		if i > 200 {
			w.fault("spin", "still sending after 200 packets at one instant")
			return
		}
		switch w.h.SendMode(w.now) {
		case SendPTOAppData:
			w.h.QueueProbePacket(protocol.PacketNumberSpaceAppData)
			w.sendNext()
		case SendAny:
			if len(w.resend) == 0 {
				return
			}
			w.sendNext()
		default:
			return
		}
	}
}

// sendNext sends the next lost frame, or a PING if there is none.
func (w *recoverySim) sendNext() {
	for len(w.resend) > 0 {
		f := w.resend[0]
		w.resend = w.resend[1:]
		if !w.frames[f] {
			w.send(f, 1200, false)
			return
		}
	}
	w.send(-1, 30, false)
}

func (w *recoverySim) check() {
	var inFlight protocol.ByteCount
	outstanding := false
	for _, p := range w.packets {
		if p.settled {
			continue
		}
		outstanding = outstanding || !p.pathProbe
		if !p.pathProbe {
			inFlight += p.size
		}
	}
	if w.h.bytesInFlight != inFlight {
		w.fault("accounting", "bytes in flight %d, want %d", w.h.bytesInFlight, inFlight)
	}
	if outstanding && w.h.GetLossDetectionTimeout().IsZero() {
		w.fault("no-timer", "data is outstanding and no timer is set")
	}
}

// oldest returns when the oldest outstanding packet of this path was sent.
func (w *recoverySim) oldest() (at monotime.Time, ok bool) {
	for _, p := range w.packets {
		if !p.settled && !p.pathProbe {
			return p.at, true
		}
	}
	return 0, false
}

func (w *recoverySim) advance(d time.Duration) {
	end := w.now.Add(d)
	for spins := 0; ; {
		next := end
		alarm := w.h.GetLossDetectionTimeout()
		if !alarm.IsZero() && alarm.Before(next) {
			next = alarm
		}
		sort.SliceStable(w.acks, func(i, j int) bool { return w.acks[i].at.Before(w.acks[j].at) })
		if len(w.acks) > 0 && !w.acks[0].at.After(next) {
			next = w.acks[0].at
		}
		if next.After(w.now) {
			w.now, spins = next, 0
		} else if spins++; spins > 50 {
			w.fault("spin", "the timer fired 50 times at one instant")
			return
		}
		switch {
		case len(w.acks) > 0 && !w.acks[0].at.After(w.now):
			pn := w.acks[0].pn
			w.acks = w.acks[1:]
			w.trace("+%v ack pn=%d", w.now.Sub(w.start), pn)
			_, err := w.h.ReceivedAck(&wire.AckFrame{AckRanges: []wire.AckRange{{Smallest: pn, Largest: pn}}}, protocol.Encryption1RTT, w.now)
			if err != nil {
				w.fault("ack", "%v", err)
				return
			}
		case !alarm.IsZero() && !alarm.After(w.now):
			before := w.h.PTOCount()
			sentAt, any := w.oldest()
			pto := w.h.rttStats.PTO(true)
			w.trace("+%v timer ptoCount=%d", w.now.Sub(w.start), before)
			if err := w.h.OnLossDetectionTimeout(w.now); err != nil {
				w.fault("timer", "%v", err)
				return
			}
			if w.h.PTOCount() > before && any && w.now.Sub(sentAt) < pto {
				w.fault("early-timeout", "a timeout was counted %v after the oldest packet was sent, before the %v PTO", w.now.Sub(sentAt), pto)
			}
		default:
			w.flush() // the pacer allows more by now
			w.check()
			return
		}
		w.flush()
		w.check()
	}
}

func (w *recoverySim) newData(n int) {
	for range n {
		if w.h.SendMode(w.now) != SendAny {
			return
		}
		w.frames = append(w.frames, false)
		w.send(len(w.frames)-1, 1200, false)
	}
}

var recoverySimOps = []struct {
	name string
	run  func(w *recoverySim)
}{
	{"send1", func(w *recoverySim) { w.newData(1) }},
	{"send4", func(w *recoverySim) { w.newData(4) }},
	{"outage", func(w *recoverySim) {
		w.up = !w.up
		if !w.up {
			w.acks = nil // packets and acknowledgments on the wire are lost too
		}
	}},
	{"probe-now", func(w *recoverySim) {
		// as Conn.sendProbeNow
		count, alarm := w.h.PTOCount(), w.h.GetLossDetectionTimeout()
		if !w.h.PrepareProbeNow(w.now) {
			return
		}
		w.send(-1, 30, false)
		w.send(-1, 30, false)
		if w.h.PTOCount() != count {
			w.fault("probe-now", "changed the timeout count")
		}
		if w.h.GetLossDetectionTimeout().After(alarm) {
			w.fault("probe-now", "postponed the scheduled timeout by %v", w.h.GetLossDetectionTimeout().Sub(alarm))
		}
	}},
	{"path-probe", func(w *recoverySim) { w.send(-1, 1200, true) }},
	{"migrate", func(w *recoverySim) {
		w.h.MigratedPath(w.now, 1200)
		for _, p := range w.packets {
			p.settled = true // the handler forgets path probes without a callback
		}
		if !w.h.GetLossDetectionTimeout().IsZero() {
			w.fault("stale-timer", "every packet of the old path is forgotten and the timer still runs")
		}
	}},
	{"+50ms", func(w *recoverySim) { w.advance(50 * time.Millisecond) }},
	{"+400ms", func(w *recoverySim) { w.advance(400 * time.Millisecond) }},
	{"+2s", func(w *recoverySim) { w.advance(2 * time.Second) }},
}

func runRecoverySim(ops []int, bbr bool, trace func(string, ...any)) []string {
	w := newRecoverySim(bbr, trace)
	for _, op := range ops {
		w.trace("+%v OP %s", w.now.Sub(w.start), recoverySimOps[op].name)
		recoverySimOps[op].run(w)
		w.flush()
		w.check()
		if len(w.faults) > 0 {
			return w.faults
		}
	}
	w.up = true
	healed := w.now
	for w.now.Sub(healed) < 3*time.Minute && slices.Contains(w.frames, false) && len(w.faults) == 0 {
		w.advance(50 * time.Millisecond)
	}
	if len(w.faults) == 0 && slices.Contains(w.frames, false) {
		w.fault("lost-data", "a frame was not delivered within 3 minutes of a working path")
	}
	return w.faults
}

func TestSentPacketHandlerEverySequence(t *testing.T) {
	for _, bbr := range []bool{false, true} {
		t.Run(fmt.Sprintf("bbr=%t", bbr), func(t *testing.T) { runEverySequence(t, 5, bbr) })
	}
}

// runEverySequence runs every sequence of up to depth operations. It reports the
// failing ones that contain no shorter failing one, and the steps of the first.
func runEverySequence(t *testing.T, depth int, bbr bool) {
	n := len(recoverySimOps)
	type result struct {
		ops    []int
		faults []string
	}
	const workers = 4
	results := make(chan result, 1024)
	for shard := range workers {
		go func() {
			for l, total := 1, n; l <= depth; l, total = l+1, total*n {
				for i := shard; i < total; i += workers {
					ops := make([]int, l)
					for k, rest := l-1, i; k >= 0; k, rest = k-1, rest/n {
						ops[k] = rest % n
					}
					results <- result{ops, runRecoverySim(ops, bbr, func(string, ...any) {})}
				}
			}
			results <- result{}
		}()
	}
	type failure struct {
		ops    []int
		names  []string
		oracle string
		detail string
	}
	var failures []failure
	ran := 0
	for finished := 0; finished < workers; {
		r := <-results
		if r.ops == nil {
			finished++
			continue
		}
		ran++
		if len(r.faults) == 0 {
			continue
		}
		names := make([]string, len(r.ops))
		for i, op := range r.ops {
			names[i] = recoverySimOps[op].name
		}
		oracle, _, _ := strings.Cut(r.faults[0], ":")
		failures = append(failures, failure{r.ops, names, oracle, r.faults[0]})
	}
	t.Logf("%d sequences, %d failing", ran, len(failures))
	slices.SortFunc(failures, func(a, b failure) int {
		if len(a.ops) != len(b.ops) {
			return len(a.ops) - len(b.ops)
		}
		return slices.Compare(a.ops, b.ops)
	})
	var minimal []failure
	for _, f := range failures {
		if !slices.ContainsFunc(minimal, func(m failure) bool { return m.oracle == f.oracle && isSubsequence(m.names, f.names) }) {
			minimal = append(minimal, f)
		}
	}
	for _, f := range minimal {
		t.Errorf("%s | %s", strings.Join(f.names, ","), f.detail)
	}
	if len(minimal) > 0 {
		runRecoverySim(minimal[0].ops, bbr, t.Logf)
	}
}

// isSubsequence reports whether each element of short appears in long in order.
func isSubsequence(short, long []string) bool {
	i := 0
	for _, e := range long {
		if i < len(short) && short[i] == e {
			i++
		}
	}
	return i == len(short)
}
