package quic

import (
	"sync"

	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils/ringbuffer"
)

// receiveQueueLowWater is the length of the main queue at which a blocked Push resumes (Config.BlockReceiveQueue).
// It is four rounds of handlePackets (maxPacketsToProcess packets each), so a Push does not wake once per popped packet.
const receiveQueueLowWater = protocol.MaxConnUnprocessedPackets / 2

// A sidePacket is a packet received on a Transport other than the one of the active path.
type sidePacket struct {
	receivedPacket
	source *pathReceiver
}

// The receivedPacketQueue queues received packets until they are processed by the connection's run loop.
// Packets are identified by the pathReceiver that the Transport passed them to, i.e. by the Transport they were received on.
// Packets received on the Transport of the active path are queued in the main queue.
// Packets received on any other Transport are queued in the side queue.
// The side queue is only used by clients that probe or migrate to new paths.
type receivedPacketQueue struct {
	mx     sync.Mutex
	active *pathReceiver
	main   ringbuffer.RingBuffer[receivedPacket]
	side   ringbuffer.RingBuffer[sidePacket] // only allocated once a packet is received on a different Transport

	// The fields below are only used after Block.
	wake    chan<- struct{} // wakes the run loop; not nil if a Push of a packet for the active path waits for room in a full main queue
	room    sync.Cond       // waited on by Push, with mx as its lock
	stalled bool            // a Push found the main queue full and waits until it is down to receiveQueueLowWater
	closed  bool            // Clear ran: the run loop has exited and nothing pops packets any more
}

// Init initializes the queue.
// The active pathReceiver is the one of the Transport that the connection was created on.
func (q *receivedPacketQueue) Init(active *pathReceiver) {
	q.main.Init(8)
	q.active = active
}

// Block makes Push wait for room when the main queue is full, instead of refusing the packet.
// wake is signaled before the wait, so that the run loop is sure to drain the queue.
// Call it once, before the queue is used.
func (q *receivedPacketQueue) Block(wake chan<- struct{}) {
	q.wake = wake
	q.room.L = &q.mx
}

// Cleared says whether a queue that was set to Block was cleared. Its Push then refuses every packet,
// because the connection has closed: the refusal is not an overload drop.
func (q *receivedPacketQueue) Cleared() bool {
	q.mx.Lock()
	defer q.mx.Unlock()

	return q.wake != nil && q.closed
}

// Push queues a packet received by the pathReceiver source.
// It returns false if the packet was refused, and the caller then owns its buffer: too many packets are queued, or,
// for a queue that was set to Block, the queue was cleared (see Cleared).
// A queue that was set to Block waits for a packet received on the active path while the main queue is full, until
// there is room again: the run loop has drained the queue to receiveQueueLowWater and no other Push filled it up
// before this one took the lock again. The wait also ends if the path is no longer active, and the packet then goes
// to the side queue, which never waits and refuses a packet when it is full (a SwapActive of a full main queue
// fills it), or if the queue is cleared. Such a queue refuses every Push after Clear.
func (q *receivedPacketQueue) Push(p receivedPacket, source *pathReceiver) bool {
	q.mx.Lock()
	defer q.mx.Unlock()

	if q.wake != nil {
		// Check for room again after every wake-up: with several listen loops feeding one connection, another Push can
		// refill the queue between the Pop that woke this Push and this Push taking the lock again.
		for !q.closed && source == q.active && q.main.Len() >= protocol.MaxConnUnprocessedPackets {
			q.stalled = true
			select {
			case q.wake <- struct{}{}:
			default:
			}
			q.room.Wait()
		}
		if q.closed {
			return false
		}
		// If the path is no longer active, the packet goes to the side queue below.
	}

	if source == q.active {
		if q.main.Len() >= protocol.MaxConnUnprocessedPackets {
			return false
		}
		q.main.PushBack(p)
		return true
	}

	if q.side.Len() >= protocol.MaxConnUnprocessedPackets {
		return false
	}
	q.side.PushBack(sidePacket{receivedPacket: p, source: source})
	return true
}

// activePathID is returned by Pop for packets received on the active path.
// Like the qlog TupleID "", it refers to whichever path is currently active.
const activePathID pathID = -2

// Pop returns the next packet, and the ID of the path it was received on.
// The ID is activePathID for packets received on the active path.
// Packets in the side queue are returned first:
// When switching paths, the packets received on the old path are moved to the side queue.
func (q *receivedPacketQueue) Pop() (_ receivedPacket, path pathID, ok bool) {
	q.mx.Lock()
	defer q.mx.Unlock()

	if !q.side.Empty() {
		p := q.side.PopFront()
		if p.source == q.active {
			return p.receivedPacket, activePathID, true
		}
		return p.receivedPacket, p.source.id, true
	}
	if !q.main.Empty() {
		p := q.main.PopFront()
		if q.stalled && q.main.Len() <= receiveQueueLowWater {
			q.stalled = false
			q.room.Broadcast()
		}
		return p, activePathID, true
	}
	return receivedPacket{}, activePathID, false
}

func (q *receivedPacketQueue) Empty() bool {
	q.mx.Lock()
	defer q.mx.Unlock()

	return q.main.Empty() && q.side.Empty()
}

// SwapActive is called when switching paths.
// It moves packets queued for the old path to the side queue, and returns the pathReceiver of the old path.
func (q *receivedPacketQueue) SwapActive(active *pathReceiver) (prev *pathReceiver) {
	q.mx.Lock()
	defer q.mx.Unlock()

	prev = q.active
	if active == prev {
		return prev
	}
	for !q.main.Empty() {
		q.side.PushBack(sidePacket{receivedPacket: q.main.PopFront(), source: prev})
	}
	q.active = active
	// A Push that waits for room received its packet on the old path: it moves on to the side queue.
	q.stalled = false
	q.room.Broadcast()
	return prev
}

// Clear drops all queued packets, and wakes every Push that waits for room.
func (q *receivedPacketQueue) Clear() {
	q.mx.Lock()
	defer q.mx.Unlock()

	for !q.main.Empty() {
		p := q.main.PopFront()
		p.buffer.Decrement()
		p.buffer.MaybeRelease()
	}
	for !q.side.Empty() {
		p := q.side.PopFront()
		p.buffer.Decrement()
		p.buffer.MaybeRelease()
	}
	q.closed = true
	q.room.Broadcast()
}
