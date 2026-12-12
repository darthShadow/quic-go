package congestion

import (
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
)

// b3PktTable holds the send state of the packets that have no ack or loss callback yet.
//
// Packets in flight are held in slots indexed by packet number: slots[i] belongs to packet number
// base+i, and nil means no record. Packet numbers are mostly sequential, so a lookup is one
// subtraction and one load, where a map hashes the key.
//
// A packet that BBR never hears about again (a lost path MTU probe has no loss callback) would pin
// the front of the slots until the prune age, and the slots would span everything sent meanwhile.
// So the slots never span more than about twice their record count: a record left behind the
// others moves to the old map, where it waits for a late callback or the prune. Lookups see both.
//
// The congestion controller sees the packet numbers of every packet number space, so a put can be
// below base, and a put for a number already held replaces its record, as a map does.
// A table is not safe for concurrent use.
type b3PktTable struct {
	base  protocol.PacketNumber
	slots []*b3Pkt // the view buf[head : head+len(slots)]; the first slot is always a record
	buf   []*b3Pkt // backing array; entries outside the view are nil
	head  int
	count int                              // records in slots
	old   map[protocol.PacketNumber]*b3Pkt // records outside slots; never a number that slots holds
	free  []*b3Pkt                         // records taken out of the table, reused by put
}

const (
	// b3PktFreeMax bounds the free list: enough for the records an ACK frame releases before the
	// next sends take them again.
	b3PktFreeMax = b3PruneEvery
	// b3PktSlack is the number of empty slots the table tolerates beyond twice its records, and
	// the distance a put may reach below or beyond the slots before it takes another path.
	b3PktSlack = 4096
)

func (t *b3PktTable) len() int { return t.count + len(t.old) }

// get returns the record for pn, or nil. The record is valid until the next put or take.
func (t *b3PktTable) get(pn protocol.PacketNumber) *b3Pkt {
	if off := pn - t.base; off >= 0 && off < protocol.PacketNumber(len(t.slots)) {
		if p := t.slots[off]; p != nil {
			return p
		}
	}
	return t.old[pn]
}

// put stores a copy of rec for pn.
func (t *b3PktTable) put(pn protocol.PacketNumber, rec b3Pkt) {
	if p := t.old[pn]; p != nil {
		*p = rec
		return
	}
	switch {
	case len(t.slots) == 0:
		t.base = pn
	case pn < t.base && t.base-pn > b3PktSlack:
		// another packet number space, far below: one record, not a table spanning the gap
		p := t.alloc()
		*p = rec
		t.putOld(pn, p)
		return
	case pn < t.base:
		d, n := int(t.base-pn), len(t.slots)
		buf := make([]*b3Pkt, 2*(d+n))
		copy(buf[d:], t.slots)
		t.buf, t.head, t.slots, t.base = buf, 0, buf[:d+n], pn
	case pn-t.base-protocol.PacketNumber(len(t.slots)) > b3PktSlack:
		// a number far past the slots: keep the records in the old map and start the slots again
		for i, p := range t.slots {
			if p != nil {
				t.putOld(t.base+protocol.PacketNumber(i), p)
			}
		}
		t.buf, t.head, t.slots, t.count = nil, 0, nil, 0
		t.base = pn
	}
	off := int(pn - t.base)
	if off >= len(t.slots) {
		t.extend(off + 1)
	}
	p := t.slots[off]
	if p == nil {
		p = t.alloc()
		t.slots[off] = p
		t.count++
	}
	*p = rec
	t.compact()
}

// take removes and returns the record for pn, or nil. The record is valid until the next put.
func (t *b3PktTable) take(pn protocol.PacketNumber) *b3Pkt {
	if off := int(pn - t.base); pn >= t.base && off < len(t.slots) {
		if p := t.slots[off]; p != nil {
			t.slots[off] = nil
			t.count--
			t.recycle(p)
			if off == 0 {
				t.trim()
			}
			t.compact()
			return p
		}
	}
	if p := t.old[pn]; p != nil {
		delete(t.old, pn)
		t.recycle(p)
		return p
	}
	return nil
}

// prune removes the records of packets sent more than age before now.
func (t *b3PktTable) prune(now monotime.Time, age time.Duration) {
	for i, p := range t.slots {
		if p != nil && now.Sub(p.sentTime) > age {
			t.slots[i] = nil
			t.count--
			t.recycle(p)
		}
	}
	for pn, p := range t.old {
		if now.Sub(p.sentTime) > age {
			delete(t.old, pn)
			t.recycle(p)
		}
	}
	t.trim()
	t.compact()
}

func (t *b3PktTable) putOld(pn protocol.PacketNumber, p *b3Pkt) {
	if t.old == nil {
		t.old = make(map[protocol.PacketNumber]*b3Pkt)
	}
	t.old[pn] = p
}

func (t *b3PktTable) recycle(p *b3Pkt) {
	if len(t.free) < b3PktFreeMax {
		t.free = append(t.free, p)
	}
}

func (t *b3PktTable) alloc() *b3Pkt {
	if n := len(t.free); n > 0 {
		p := t.free[n-1]
		t.free[n-1] = nil
		t.free = t.free[:n-1]
		return p
	}
	return new(b3Pkt)
}

// extend makes the slots need long. It slides the live slots back to the start of the backing
// array when the front of the array is mostly unused, so a steady send and ack loop allocates nothing.
func (t *b3PktTable) extend(need int) {
	n := len(t.slots)
	switch {
	case need <= cap(t.slots):
		t.slots = t.slots[:need]
	case need <= len(t.buf) && t.head >= len(t.buf)/2:
		copy(t.buf, t.slots)
		clear(t.buf[n : t.head+n])
		t.head = 0
		t.slots = t.buf[:need]
	default:
		buf := make([]*b3Pkt, max(2*need, 64))
		copy(buf, t.slots)
		t.buf, t.head, t.slots = buf, 0, buf[:need]
	}
}

// trim drops the empty slots at the front, so the slots span their oldest record to their newest,
// and gives back a backing array that is mostly unused.
func (t *b3PktTable) trim() {
	i := 0
	for i < len(t.slots) && t.slots[i] == nil {
		i++
	}
	t.base += protocol.PacketNumber(i)
	t.head += i
	t.slots = t.slots[i:]
	switch {
	case len(t.slots) == 0:
		if len(t.buf) > b3PktSlack {
			t.buf = nil
		}
		t.head = 0
		t.slots = t.buf[:0]
	case len(t.buf) > 4*len(t.slots)+b3PktSlack:
		buf := make([]*b3Pkt, 2*len(t.slots))
		copy(buf, t.slots)
		t.buf, t.head, t.slots = buf, 0, buf[:len(t.slots)]
	}
}

// compact moves the front record to the old map for as long as the slots span more than twice
// their records plus the slack. The first slot is always a record, so every move shortens the span.
func (t *b3PktTable) compact() {
	for len(t.slots) > 2*t.count+b3PktSlack {
		t.putOld(t.base, t.slots[0])
		t.slots[0] = nil
		t.count--
		t.trim()
	}
}
