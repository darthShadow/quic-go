package quic

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/udp"
	"github.com/quic-go/quic-go/qlogwriter"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// The tests in this file cover Config.BlockReceiveQueue: a Push into a full main queue waits, and each of the ways out of the wait.
// They run under synctest, so a Push that no event wakes shows as a goroutine that stays blocked.

// panicsOnPutBack is what a packet buffer panics with when it is put back into the pool and its capacity is no pool's size.
// newUnpooledBuffer returns such a buffer, in the state of a fresh one (one reference). Releasing it, i.e. Decrement and then MaybeRelease, panics,
// and leaving out either call does not: the proof that a refused packet's buffer was released, without handing a pooled buffer back to the pool twice.
const panicsOnPutBack = "putPacketBuffer called with packet of wrong size!"

func newUnpooledBuffer() *udp.PacketBuffer {
	buf := &udp.PacketBuffer{}
	buf.Split()
	return buf
}

// handlePacketRecovering handles a packet in a goroutine, for a packet whose release panics. The channel receives the panic value, or nil.
func handlePacketRecovering(h interface{ handlePacket(receivedPacket) }, p receivedPacket) <-chan any {
	result := make(chan any, 1)
	go func() {
		defer func() { result <- recover() }()
		h.handlePacket(p)
	}()
	return result
}

// gatedLocker is the lock that a waiting Push takes again after a wake-up (receivedPacketQueue.room.L). The test holds the gate shut to choose what
// other goroutines do between the wake-up and the Push running again.
type gatedLocker struct {
	inner sync.Locker
	gate  chan struct{}
}

func (l *gatedLocker) Lock() {
	<-l.gate
	l.inner.Lock()
}

func (l *gatedLocker) Unlock() { l.inner.Unlock() }

// strictQlogRecorder is a qlog recorder that fails a test on what the Recorder contract forbids: an event after Close.
type strictQlogRecorder struct {
	mx          sync.Mutex
	closed      bool
	afterClose  []qlogwriter.Event
	eventsTotal int
}

func (r *strictQlogRecorder) total() int {
	r.mx.Lock()
	defer r.mx.Unlock()
	return r.eventsTotal
}

var _ qlogwriter.Recorder = &strictQlogRecorder{}

func (r *strictQlogRecorder) RecordEvent(ev qlogwriter.Event) {
	r.mx.Lock()
	defer r.mx.Unlock()
	r.eventsTotal++
	if r.closed {
		r.afterClose = append(r.afterClose, ev)
	}
}

func (r *strictQlogRecorder) Close() error {
	r.mx.Lock()
	defer r.mx.Unlock()
	r.closed = true
	return nil
}

func (r *strictQlogRecorder) eventsAfterClose() []qlogwriter.Event {
	r.mx.Lock()
	defer r.mx.Unlock()
	return r.afterClose
}

func (q *receivedPacketQueue) isStalled() bool {
	q.mx.Lock()
	defer q.mx.Unlock()
	return q.stalled
}

func newBlockingQueue(active *pathReceiver) (q *receivedPacketQueue, wake chan struct{}) {
	wake = make(chan struct{}, 1)
	q = &receivedPacketQueue{}
	q.Init(active)
	q.Block(wake)
	return q, wake
}

// fillQueue pushes 256 packets received on source, each with a buffer, so that Clear can put them back.
func fillQueue(t *testing.T, q *receivedPacketQueue, source *pathReceiver) {
	t.Helper()
	for range protocol.MaxConnUnprocessedPackets {
		require.True(t, q.Push(receivedPacket{data: []byte("queued"), buffer: udp.GetPacketBuffer()}, source))
	}
}

// pushInBackground starts a Push and returns the channel that receives its result.
func pushInBackground(q *receivedPacketQueue, data string, source *pathReceiver) <-chan bool {
	result := make(chan bool, 1)
	go func() { result <- q.Push(receivedPacket{data: []byte(data)}, source) }()
	return result
}

func requireWaiting(t *testing.T, result <-chan bool, msg string) {
	t.Helper()
	select {
	case <-result:
		t.Fatal(msg)
	default:
	}
}

func requireReturned(t *testing.T, result <-chan bool, msg string) bool {
	t.Helper()
	select {
	case ok := <-result:
		return ok
	default:
		t.Fatal(msg)
		return false
	}
}

func TestReceivedPacketQueueBlockWaitsUntilLowWater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &pathReceiver{id: 1}
		q, wake := newBlockingQueue(h)
		fillQueue(t, q, h)
		require.Empty(t, wake)

		result := pushInBackground(q, "waiting", h)
		synctest.Wait()
		requireWaiting(t, result, "the 257th Push returned instead of waiting")
		require.Len(t, wake, 1, "the run loop was not woken before the Push waited")

		// at 129 packets the Push still waits; at 128 it is released
		for range protocol.MaxConnUnprocessedPackets - receiveQueueLowWater - 1 {
			q.Pop()
		}
		synctest.Wait()
		requireWaiting(t, result, "the Push resumed above the low-water mark")
		q.Pop()
		synctest.Wait()
		require.True(t, requireReturned(t, result, "the Push is still waiting at the low-water mark"))

		// the packet that waited is queued behind the 128 that were there
		var data []string
		for !q.Empty() {
			p, _, _ := q.Pop()
			data = append(data, string(p.data))
		}
		require.Len(t, data, receiveQueueLowWater+1)
		require.Equal(t, "waiting", data[len(data)-1])
	})
}

// Several listen loops (one per bind) can feed one connection. When the run loop pops to the low-water mark, the waiting Push is woken, but another
// Push can fill the queue again before the woken one takes the lock. The woken Push must then wait again, not drop its packet.
func TestReceivedPacketQueueBlockRefilledBeforeWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &pathReceiver{id: 1}
		q, wake := newBlockingQueue(h)
		gate := make(chan struct{})
		q.room.L = &gatedLocker{inner: &q.mx, gate: gate}
		fillQueue(t, q, h)

		result := pushInBackground(q, "waiting", h)
		synctest.Wait()
		requireWaiting(t, result, "the 257th Push returned instead of waiting")

		// the run loop pops to the low-water mark: the Push is woken, and held back before it takes the lock
		for range protocol.MaxConnUnprocessedPackets - receiveQueueLowWater {
			q.Pop()
		}
		synctest.Wait()
		requireWaiting(t, result, "the Push returned before the test let it take the lock")

		// another Push fills the queue again, then the woken Push runs
		for range protocol.MaxConnUnprocessedPackets - receiveQueueLowWater {
			require.True(t, q.Push(receivedPacket{data: []byte("refill")}, h))
		}
		for len(wake) > 0 {
			<-wake
		}
		close(gate)
		synctest.Wait()
		requireWaiting(t, result, "the woken Push did not wait, although the queue was full again")
		require.Len(t, wake, 1, "the run loop was not woken for the second wait")

		// the run loop drains the queue again: now the Push gets room, and its packet is queued last
		for range protocol.MaxConnUnprocessedPackets - receiveQueueLowWater {
			q.Pop()
		}
		synctest.Wait()
		require.True(t, requireReturned(t, result, "the Push is still waiting at the low-water mark"))
		var data []string
		for !q.Empty() {
			p, _, _ := q.Pop()
			data = append(data, string(p.data))
		}
		require.Len(t, data, receiveQueueLowWater+1)
		require.Equal(t, "waiting", data[len(data)-1])
	})
}

func TestReceivedPacketQueueBlockSwapActive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h1 := &pathReceiver{id: 1}
		h2 := &pathReceiver{id: 2}
		q, _ := newBlockingQueue(h1)
		fillQueue(t, q, h1)

		result := pushInBackground(q, "waiting", h1)
		synctest.Wait()
		requireWaiting(t, result, "the 257th Push returned instead of waiting")

		// The path switch moves the 256 packets to the side queue, which holds 256 at most: the packet that waited is refused, like any packet
		// for a full queue, but its Push does not stay blocked.
		require.Same(t, h1, q.SwapActive(h2))
		synctest.Wait()
		require.False(t, requireReturned(t, result, "the Push is still waiting after the path switch"))
		require.False(t, q.isStalled())

		// nothing was lost: the 256 packets come out as the old path's, and new packets of the new path go to the main queue
		require.True(t, q.Push(receivedPacket{data: []byte("new")}, h2))
		for range protocol.MaxConnUnprocessedPackets {
			p, path, ok := q.Pop()
			require.True(t, ok)
			require.Equal(t, "queued", string(p.data))
			require.Equal(t, h1.id, path)
		}
		p, path, ok := q.Pop()
		require.True(t, ok)
		require.Equal(t, "new", string(p.data))
		require.Equal(t, activePathID, path)
	})
}

func TestReceivedPacketQueueBlockDoesNotWaitForOtherPaths(t *testing.T) {
	h1 := &pathReceiver{id: 1}
	h2 := &pathReceiver{id: 2}
	q, _ := newBlockingQueue(h1)
	// a full side queue refuses a packet at once, as without Block
	fillQueue(t, q, h2)
	require.False(t, q.Push(receivedPacket{}, h2))
	// a queue that was cleared refuses every Push at once, and says so
	require.False(t, q.Cleared())
	q.Clear()
	require.True(t, q.Cleared())
	require.False(t, q.Push(receivedPacket{}, h1))
	require.False(t, q.Push(receivedPacket{}, h2))
	require.True(t, q.Empty())
}

// Without Block nothing changes: the 257th packet is refused, and a Push after Clear queues, as it always did.
func TestReceivedPacketQueueNoBlockAfterClear(t *testing.T) {
	h := &pathReceiver{id: 1}
	q := &receivedPacketQueue{}
	q.Init(h)
	fillQueue(t, q, h)
	require.False(t, q.Push(receivedPacket{}, h))
	q.Clear()
	require.False(t, q.Cleared())
	require.True(t, q.Push(receivedPacket{}, h))
}

// A connection with the option on: the 257th packet waits, and clearing the queue (what the run loop's exit does) releases its buffer.
func TestConnectionBlockReceiveQueueClear(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tc := newServerTestConnection(t, nil, &Config{DisablePathMTUDiscovery: true, BlockReceiveQueue: true}, false)
		for range protocol.MaxConnUnprocessedPackets {
			// nothing here should block
			tc.conn.handlePacket(receivedPacket{data: []byte("foobar"), buffer: udp.GetPacketBuffer()})
		}
		// the pushes above woke the run loop: take the wake-up, so that the next one is the 257th packet's
		select {
		case <-tc.conn.notifyReceivedPacket:
		default:
		}
		done := handlePacketRecovering(tc.conn, receivedPacket{data: []byte("foobar"), buffer: newUnpooledBuffer()})
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("the 257th packet was dropped instead of waiting")
		default:
		}
		require.True(t, tc.conn.receivedPackets.isStalled())
		// the run loop is told that packets are waiting
		select {
		case <-tc.conn.notifyReceivedPacket:
		default:
			t.Fatal("the run loop was not woken")
		}

		tc.conn.receivedPackets.Clear()
		synctest.Wait()
		select {
		case panicValue := <-done:
			// the buffer was put back: Decrement, then MaybeRelease, which reaches the pool's size check
			require.Equal(t, panicsOnPutBack, panicValue, "the packet buffer was not put back")
		default:
			t.Fatal("the packet is still waiting after the queue was cleared")
		}
	})
}

// The run loop closes the qlog recorder when it exits, and clears the queue after that. A Push that waits for room then returns, and
// the packet is refused: its buffer is put back, but no drop is recorded, as the recorder may not be used any more. The same goes for a packet
// that arrives later.
func TestConnectionRunTeardownWithWaitingPush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		recorder := &strictQlogRecorder{}
		tc := newServerTestConnection(t, mockCtrl, &Config{DisablePathMTUDiscovery: true, BlockReceiveQueue: true}, false, connectionOptTracer(recorder))
		tc.connRunner.EXPECT().Remove(gomock.Any()).AnyTimes()

		for range protocol.MaxConnUnprocessedPackets {
			tc.conn.handlePacket(receivedPacket{data: []byte("foobar"), buffer: udp.GetPacketBuffer()})
		}
		waiting := handlePacketRecovering(tc.conn, receivedPacket{data: []byte("foobar"), buffer: newUnpooledBuffer()})
		synctest.Wait()
		require.True(t, tc.conn.receivedPackets.isStalled(), "the Push is not waiting in the full queue")

		// The connection is closed before its run loop starts, so that the run loop exits at once, without popping a packet.
		tc.conn.destroyImpl(nil)
		errChan := make(chan error, 1)
		go func() { errChan <- tc.conn.run() }()
		synctest.Wait()

		select {
		case err := <-errChan:
			require.NoError(t, err)
		default:
			t.Fatal("the run loop did not exit")
		}
		require.Positive(t, recorder.total(), "the recorder saw no event: it is not wired to the connection")
		select {
		case panicValue := <-waiting:
			require.Equal(t, panicsOnPutBack, panicValue, "the waiting packet's buffer was not put back")
		default:
			t.Fatal("the waiting Push did not return after the run loop exited")
		}
		require.Empty(t, recorder.eventsAfterClose(), "an event was recorded after the qlog recorder was closed")

		// a packet that arrives after the run loop exited
		late := handlePacketRecovering(tc.conn, receivedPacket{data: []byte("foobar"), buffer: newUnpooledBuffer()})
		synctest.Wait()
		require.Equal(t, panicsOnPutBack, <-late, "the late packet's buffer was not put back")
		require.Empty(t, recorder.eventsAfterClose(), "an event was recorded after the qlog recorder was closed")
	})
}

// stalledRunLoop is a connection whose run loop pops no packet. Destroying it clears the queue, which is what the exit of the run loop does.
type stalledRunLoop struct{ *pathReceiver }

func (h stalledRunLoop) destroy(error) { h.Conn.receivedPackets.Clear() }

func newStalledRunLoop(t *testing.T, tr *Transport, connID protocol.ConnectionID, blocking bool) stalledRunLoop {
	t.Helper()
	tc := newServerTestConnection(t, nil, &Config{DisablePathMTUDiscovery: true, BlockReceiveQueue: blocking}, false)
	h := stalledRunLoop{&tc.conn.pathReceiver}
	require.True(t, (*packetHandlerMap)(tr).Add(connID, h))
	return h
}

// Transport.Close destroys each connection, which wakes the listen loop that waits in a full queue, so Close returns.
func TestTransportCloseWithBlockedListenLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const rtt = 10 * time.Millisecond
		clientConn, serverConn, closeFn := newSimnetLink(t, rtt)
		defer closeFn()

		tr := &Transport{Conn: serverConn, ConnectionIDLength: 8}
		require.NoError(t, tr.init(true))
		connID := protocol.ParseConnectionID([]byte{1, 2, 3, 4, 5, 6, 7, 8})
		h := newStalledRunLoop(t, tr, connID, true)

		packet := getPacket(t, connID)
		for range protocol.MaxConnUnprocessedPackets + 1 {
			_, err := clientConn.WriteTo(packet, tr.Conn.LocalAddr())
			require.NoError(t, err)
		}
		time.Sleep(rtt) // so that the packets arrive at the server
		synctest.Wait()
		require.True(t, h.Conn.receivedPackets.isStalled(), "the listen loop is not waiting in the full queue")

		closed := make(chan error, 1)
		go func() { closed <- tr.Close() }()
		synctest.Wait()
		select {
		case err := <-closed:
			require.NoError(t, err)
		default:
			t.Fatal("Transport.Close did not return while the listen loop waited in a full queue")
		}
	})
}

// One stalled connection stops the packets of every connection on its Transport until its queue is down to the low-water mark. This reports how long
// the sibling goes without a packet in this schedule; the wait is the stall itself, since the fake clock only moves when the test sleeps.
func TestTransportBlockedQueueStallsSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			rtt   = 10 * time.Millisecond
			stall = 80 * time.Millisecond
		)
		clientConn, serverConn, closeFn := newSimnetLink(t, rtt)
		defer closeFn()

		tr := &Transport{Conn: serverConn, ConnectionIDLength: 8}
		require.NoError(t, tr.init(true))
		defer tr.Close()
		stalledID := protocol.ParseConnectionID([]byte{1, 2, 3, 4, 5, 6, 7, 8})
		siblingID := protocol.ParseConnectionID([]byte{8, 7, 6, 5, 4, 3, 2, 1})
		stalled := newStalledRunLoop(t, tr, stalledID, true)
		sibling := newStalledRunLoop(t, tr, siblingID, false)

		for range protocol.MaxConnUnprocessedPackets + 1 {
			_, err := clientConn.WriteTo(getPacket(t, stalledID), tr.Conn.LocalAddr())
			require.NoError(t, err)
		}
		_, err := clientConn.WriteTo(getPacket(t, siblingID), tr.Conn.LocalAddr())
		require.NoError(t, err)
		time.Sleep(rtt) // so that the packets arrive at the server
		synctest.Wait()
		require.True(t, stalled.Conn.receivedPackets.isStalled(), "the listen loop is not waiting in the full queue")

		start := time.Now()
		time.Sleep(stall)
		require.True(t, sibling.Conn.receivedPackets.Empty(), "the sibling received a packet while the other connection's queue was full")

		// the stalled connection's run loop drains its queue to the low-water mark: the Transport reads on and the sibling gets its packet
		for range protocol.MaxConnUnprocessedPackets - receiveQueueLowWater {
			stalled.Conn.receivedPackets.Pop()
		}
		synctest.Wait()
		require.False(t, sibling.Conn.receivedPackets.Empty(), "the sibling received no packet after the stalled queue drained")
		t.Logf("the sibling connection received no packet for %s while the other connection's queue was full", time.Since(start))
	})
}
