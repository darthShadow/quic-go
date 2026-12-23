package quic

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/qerr"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// fakeSubscriber is a net.PacketConn that implements packetSubscriber. Its receive method plays one receive
// worker: it holds the read side of mu while it calls deliver, and unsubscribe takes the write side, as the
// contract of packetSubscriber says. ReadFrom is only for the transport that did not get the subscription.
type fakeSubscriber struct {
	refuse    bool       // SubscribePackets reports ok = false
	attachErr error      // SubscribePackets passes it to onErr before it returns
	readErrs  chan error // the results of ReadFrom

	readCalls     atomic.Int32
	deadlineCalls atomic.Int32
	unsubscribed  atomic.Int32

	mu            sync.RWMutex
	deliver       func([]byte, net.Addr)
	onErr         func(error)
	stopped       bool
	unsubscribing chan struct{} // closed when unsubscribe starts
	once          sync.Once
}

var _ packetSubscriber = &fakeSubscriber{}

func newFakeSubscriber() *fakeSubscriber {
	return &fakeSubscriber{unsubscribing: make(chan struct{})}
}

func (f *fakeSubscriber) SubscribePackets(deliver func([]byte, net.Addr), onErr func(error)) (func(), bool) {
	if f.refuse {
		return nil, false
	}
	f.mu.Lock()
	f.deliver, f.onErr = deliver, onErr
	f.mu.Unlock()
	if f.attachErr != nil {
		onErr(f.attachErr)
	}
	return f.unsubscribe, true
}

func (f *fakeSubscriber) unsubscribe() {
	f.once.Do(func() { close(f.unsubscribing) })
	f.mu.Lock() // waits for the running deliver calls
	f.stopped = true
	f.mu.Unlock()
	f.unsubscribed.Add(1)
}

// receive hands one datagram to the transport as a receive worker does. It reports false once unsubscribe has run.
func (f *fakeSubscriber) receive(data []byte, addr net.Addr) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.stopped || f.deliver == nil {
		return false
	}
	f.deliver(data, addr)
	return true
}

// fail plays a receive worker whose read failed.
func (f *fakeSubscriber) fail(err error) {
	f.mu.RLock()
	onErr := f.onErr
	f.mu.RUnlock()
	onErr(err)
}

func (f *fakeSubscriber) ReadFrom([]byte) (int, net.Addr, error) {
	f.readCalls.Add(1)
	err, ok := <-f.readErrs
	if !ok {
		return 0, nil, net.ErrClosed
	}
	return 0, nil, err
}
func (f *fakeSubscriber) WriteTo(b []byte, _ net.Addr) (int, error) { return len(b), nil }
func (f *fakeSubscriber) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234}
}
func (f *fakeSubscriber) Close() error                     { return nil }
func (f *fakeSubscriber) SetDeadline(time.Time) error      { f.deadlineCalls.Add(1); return nil }
func (f *fakeSubscriber) SetReadDeadline(time.Time) error  { f.deadlineCalls.Add(1); return nil }
func (f *fakeSubscriber) SetWriteDeadline(time.Time) error { return nil }

// subscribeRecorder is a qlogwriter.Recorder that records how it is used. A real recorder must not be called
// after Close, and Close must not run while RecordEvent runs (qlogwriter/writer.go).
type subscribeRecorder struct {
	block   bool          // RecordEvent waits for release
	entered chan struct{} // a RecordEvent call has started
	release chan struct{}

	releaseOnce sync.Once

	mu         sync.Mutex
	inFlight   int
	closes     int
	violations []string
	events     []qlogwriter.Event // every event, in the order RecordEvent returned
}

var _ qlogwriter.Recorder = &subscribeRecorder{}

func newSubscribeRecorder(block bool) *subscribeRecorder {
	return &subscribeRecorder{block: block, entered: make(chan struct{}, 1), release: make(chan struct{})}
}

func (r *subscribeRecorder) RecordEvent(ev qlogwriter.Event) {
	r.mu.Lock()
	if r.closes > 0 {
		r.violations = append(r.violations, "RecordEvent after Close")
	}
	r.inFlight++
	r.mu.Unlock()
	select {
	case r.entered <- struct{}{}:
	default:
	}
	if r.block {
		<-r.release
	}
	r.mu.Lock()
	r.inFlight--
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

// unblock ends the wait of every RecordEvent call, now and later. It is safe to call more than once.
func (r *subscribeRecorder) unblock() { r.releaseOnce.Do(func() { close(r.release) }) }

// drops returns the recorded PacketDropped events.
func (r *subscribeRecorder) drops() []qlogwriter.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var drops []qlogwriter.Event
	for _, ev := range r.events {
		if _, ok := ev.(qlog.PacketDropped); ok {
			drops = append(drops, ev)
		}
	}
	return drops
}

func (r *subscribeRecorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inFlight > 0 {
		r.violations = append(r.violations, "Close while RecordEvent runs")
	}
	r.closes++
	return nil
}

func (r *subscribeRecorder) state() (closes int, violations []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closes, append([]string(nil), r.violations...)
}

// collectingHandler keeps the first max packets, without releasing their buffers, and releases the rest.
type collectingHandler struct {
	max int

	mu    sync.Mutex
	kept  []receivedPacket
	total int
}

func (h *collectingHandler) handlePacket(p receivedPacket) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.total++
	if len(h.kept) < h.max {
		h.kept = append(h.kept, p)
		return
	}
	p.buffer.Release()
}
func (h *collectingHandler) destroy(error)                                   {}
func (h *collectingHandler) closeWithTransportError(qerr.TransportErrorCode) {}

// subscribeDatagram builds a short header packet for the connection ID 1 2 3 4 from the worker and sequence
// number it carries, so a test can tell from the bytes alone which datagram it holds.
func subscribeDatagram(worker, seq int) []byte {
	d := make([]byte, 40)
	d[0] = 0x40
	copy(d[1:5], []byte{1, 2, 3, 4})
	d[5] = byte(worker)
	binary.BigEndian.PutUint16(d[6:], uint16(seq))
	for i := 8; i < len(d); i++ {
		d[i] = byte(worker*31 + seq + i)
	}
	return d
}

func subscribeWait(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal(msg)
	}
}

// Three receive workers deliver at once and reuse their slab straight after deliver returns. The transport must
// have copied: the handler keeps the first 100 buffers while the pool recycles every later one.
func TestTransportSubscribeCopiesDatagrams(t *testing.T) {
	t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	const workers, perWorker, kept = 3, 200, 100

	fake := newFakeSubscriber()
	tr := &Transport{Conn: fake, ConnectionIDLength: 4}
	require.NoError(t, tr.init(false))
	defer tr.Close()
	h := &collectingHandler{max: kept}
	require.True(t, (*packetHandlerMap)(tr).Add(protocol.ParseConnectionID([]byte{1, 2, 3, 4}), h))

	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			slab := make([]byte, 64)
			addr := &net.UDPAddr{IP: net.IPv4(10, 0, 0, byte(w+1)), Port: 4000 + w}
			for seq := range perWorker {
				n := copy(slab, subscribeDatagram(w, seq))
				if !fake.receive(slab[:n], addr) {
					t.Error("the subscription refused a datagram")
					return
				}
				for i := range slab { // the next receive reuses the slab
					slab[i] = 0xee
				}
			}
		})
	}
	wg.Wait()

	h.mu.Lock()
	defer h.mu.Unlock()
	require.Equal(t, workers*perWorker, h.total)
	require.Len(t, h.kept, kept)
	for i, p := range h.kept {
		worker, seq := int(p.data[5]), int(binary.BigEndian.Uint16(p.data[6:]))
		require.Truef(t, bytes.Equal(p.data, subscribeDatagram(worker, seq)), "kept packet %d (worker %d, sequence %d) holds %x", i, worker, seq, p.data)
		require.Equal(t, fmt.Sprintf("10.0.0.%d:%d", worker+1, 4000+worker), p.remoteAddr.String(), "kept packet %d", i)
		require.Same(t, &p.buffer.Data[0], &p.data[0], "kept packet %d is not in its pooled buffer", i)
	}
	assert.Zero(t, fake.readCalls.Load(), "the transport read from a conn that took the subscription")
}

// Close must wait for a running deliver call before it closes the tracer: the recorder is not safe to close
// while it records. The deliver call is held inside RecordEvent while Close runs.
func TestTransportSubscribeCloseDrainsDeliveries(t *testing.T) {
	t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	fake := newFakeSubscriber()
	rec := newSubscribeRecorder(true)
	tr := &Transport{Conn: fake, ConnectionIDLength: 4, Tracer: rec}
	require.NoError(t, tr.init(false))

	// A short header packet for no connection: the transport records a drop.
	unknown := []byte{0x40, 9, 9, 9, 9, 0, 0, 0, 0, 0}
	delivered := make(chan bool, 1)
	go func() { delivered <- fake.receive(unknown, &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 4000}) }()
	subscribeWait(t, rec.entered, "the delivery never reached the tracer")

	closed := make(chan error, 1)
	go func() { closed <- tr.Close() }()
	subscribeWait(t, fake.unsubscribing, "Close never unsubscribed")
	closes, _ := rec.state()
	assert.Zero(t, closes, "the tracer closed before unsubscribe drained the running delivery")

	close(rec.release)
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	assert.True(t, <-delivered)
	closes, violations := rec.state()
	assert.Equal(t, 1, closes)
	assert.Empty(t, violations)
	assert.EqualValues(t, 1, fake.unsubscribed.Load())
	assert.False(t, fake.receive(unknown, &net.UDPAddr{}), "a delivery ran after unsubscribe returned")
	assert.Zero(t, fake.readCalls.Load())
	assert.Zero(t, fake.deadlineCalls.Load(), "Close touched the read deadline of a conn it does not read")
}

// A read error that is already stored when the transport attaches reaches onErr inside SubscribePackets, while
// init holds t.mutex (Listen calls init under it). onErr must only queue the error: closing the transport from
// it would take the mutex a second time. A deadlock here is a hang, so the test times out on the real clock.
func TestTransportSubscribeAttachErrorDoesNotDeadlock(t *testing.T) {
	t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	attachErr := errors.New("receive failed before attach")
	fake := newFakeSubscriber()
	fake.attachErr = attachErr
	tr := &Transport{Conn: fake}

	listened := make(chan error, 1)
	go func() {
		_, err := tr.Listen(&tls.Config{}, nil)
		listened <- err
	}()
	select {
	case err := <-listened:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Listen deadlocked: the attach-time read error closed the transport while init held its mutex")
	}
	subscribeWait(t, tr.listening, "the transport did not stop on the stored read error")
	assert.EqualValues(t, 1, fake.unsubscribed.Load())
	_, err := tr.Listen(&tls.Config{}, nil)
	require.ErrorIs(t, err, ErrTransportClosed)
	require.ErrorIs(t, err, attachErr)
	require.NoError(t, tr.Close())
}

// A read error after the attach closes every connection, unsubscribes once, and closes the tracer after that.
func TestTransportSubscribeReadError(t *testing.T) {
	t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	synctest.Test(t, func(t *testing.T) {
		fake := newFakeSubscriber()
		rec := newSubscribeRecorder(false)
		tr := &Transport{Conn: fake, ConnectionIDLength: 4, Tracer: rec}
		require.NoError(t, tr.init(false))
		errChan := make(chan error, 1)
		(*packetHandlerMap)(tr).Add(protocol.ParseConnectionID([]byte{1, 2, 3, 4}), &mockPacketHandler{destruction: errChan})

		readErr := errors.New("read failed")
		fake.fail(readErr)
		synctest.Wait()
		select {
		case err := <-errChan:
			require.ErrorIs(t, err, ErrTransportClosed)
			require.ErrorIs(t, err, readErr)
		case <-time.After(time.Second):
			t.Fatal("the connection was not closed")
		}
		closes, violations := rec.state()
		assert.Equal(t, 1, closes)
		assert.Empty(t, violations)
		assert.EqualValues(t, 1, fake.unsubscribed.Load())
		require.NoError(t, tr.Close())
		assert.EqualValues(t, 1, fake.unsubscribed.Load())
	})
}

// A conn that refuses the subscription (a second transport on it) is read through ReadFrom, as before.
func TestTransportSubscribeRefusedReadsFromConn(t *testing.T) {
	t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	synctest.Test(t, func(t *testing.T) {
		fake := newFakeSubscriber()
		fake.refuse = true
		fake.readErrs = make(chan error, 1)
		tr := &Transport{Conn: fake, ConnectionIDLength: 4}
		require.NoError(t, tr.init(false))
		defer tr.Close()
		errChan := make(chan error, 1)
		(*packetHandlerMap)(tr).Add(protocol.ParseConnectionID([]byte{1, 2, 3, 4}), &mockPacketHandler{destruction: errChan})

		fake.readErrs <- errors.New("read failed")
		synctest.Wait()
		select {
		case err := <-errChan:
			require.ErrorIs(t, err, ErrTransportClosed)
		case <-time.After(time.Second):
			t.Fatal("the read error did not close the transport")
		}
		assert.EqualValues(t, 1, fake.readCalls.Load())
		assert.Zero(t, fake.unsubscribed.Load())
	})
}

// blockingHandler is a packetHandler whose destroy waits for release, like a connection that is slow to close.
type blockingHandler struct {
	collectingHandler
	release chan struct{}
}

func (h *blockingHandler) destroy(error) { <-h.release }

// A read error that arrives while another Close is still destroying the connections must not close the tracer
// first: the watcher's own close returns at once because the other Close owns the shutdown, and the tracer is
// closed only after that shutdown has ended.
func TestTransportSubscribeReadErrorWaitsForConcurrentClose(t *testing.T) {
	t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	synctest.Test(t, func(t *testing.T) {
		fake := newFakeSubscriber()
		rec := newSubscribeRecorder(false)
		tr := &Transport{Conn: fake, ConnectionIDLength: 4, Tracer: rec}
		require.NoError(t, tr.init(false))
		h := &blockingHandler{release: make(chan struct{})}
		require.True(t, (*packetHandlerMap)(tr).Add(protocol.ParseConnectionID([]byte{1, 2, 3, 4}), h))

		closed := make(chan error, 1)
		go func() { closed <- tr.Close() }()
		synctest.Wait() // Close is inside the handler's destroy
		fake.fail(errors.New("read failed"))
		synctest.Wait()
		closes, _ := rec.state()
		assert.Zero(t, closes, "the tracer closed while another Close was still destroying the connections")

		close(h.release)
		synctest.Wait()
		select {
		case err := <-closed:
			require.NoError(t, err)
		default:
			t.Fatal("Close did not return after the connection was destroyed")
		}
		closes, violations := rec.state()
		assert.Equal(t, 1, closes)
		assert.Empty(t, violations)
		assert.EqualValues(t, 1, fake.unsubscribed.Load())
	})
}

// A connection whose queue overflows while its trace writer is behind must not hold up the delivering goroutine,
// which also delivers to every other connection of the Transport. The run loop records the dropped packets' events:
// before it handles packets, and in teardown before it closes the recorder.
func TestTransportSubscribeDropTraceDoesNotBlock(t *testing.T) {
	t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
	const drops = 5
	wantDrop := qlog.PacketDropped{
		Raw:     qlog.RawInfo{Length: qlog.OmitLength, PayloadLength: qlog.OmitLength},
		Trigger: qlog.PacketDropDOSPrevention,
	}
	wantDrops := func(n int) []qlogwriter.Event {
		evs := make([]qlogwriter.Event, n)
		for i := range evs {
			evs[i] = wantDrop
		}
		return evs
	}

	fake := newFakeSubscriber()
	tr := &Transport{Conn: fake, ConnectionIDLength: 4}
	require.NoError(t, tr.init(false))
	defer tr.Close()

	rec := newSubscribeRecorder(true)
	defer rec.unblock() // frees a delivery that a failing run left inside RecordEvent
	tc := newServerTestConnection(t, nil, nil, false, connectionOptTracer(rec))
	tc.connRunner.EXPECT().Remove(gomock.Any()).AnyTimes()
	tracedID := protocol.ParseConnectionID([]byte{1, 2, 3, 4})
	siblingID := protocol.ParseConnectionID([]byte{5, 6, 7, 8})
	require.True(t, (*packetHandlerMap)(tr).Add(tracedID, &tc.conn.pathReceiver))
	// Transport.Close destroys each registered connection and waits for its context, which only its run loop
	// ends. A failing run never starts the run loop, so the traced connection leaves the Transport first.
	defer (*packetHandlerMap)(tr).Remove(tracedID)
	sibling := &collectingHandler{max: 1}
	require.True(t, (*packetHandlerMap)(tr).Add(siblingID, sibling))

	datagram := func(connID protocol.ConnectionID) []byte {
		d := make([]byte, 40)
		d[0] = 0x40
		copy(d[1:5], connID.Bytes())
		return d
	}
	addr := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 4000}

	// One goroutine plays the receive worker: it overflows the traced connection's queue, then delivers to the sibling.
	delivered := make(chan struct{})
	go func() {
		defer close(delivered)
		for range protocol.MaxConnUnprocessedPackets + drops {
			fake.receive(datagram(tracedID), addr)
		}
		fake.receive(datagram(siblingID), addr)
	}()
	select {
	case <-delivered:
	case <-time.After(time.Second):
		t.Fatal("the delivering goroutine is stuck while the traced connection's trace writer is behind: the sibling connection got no packet")
	}
	sibling.mu.Lock()
	require.Equal(t, 1, sibling.total)
	sibling.mu.Unlock()

	// The trace writer catches up. The run loop records the drops before it handles packets.
	rec.unblock()
	for { // the run loop would pop the queued packets; drain them so that the queue can overflow again
		p, _, ok := tc.conn.receivedPackets.Pop()
		if !ok {
			break
		}
		p.buffer.Decrement()
		p.buffer.MaybeRelease()
	}
	_, err := tc.conn.handlePackets()
	require.NoError(t, err)
	require.Equal(t, wantDrops(drops), rec.drops(), "handlePackets records one PacketDropped event per refused packet")
	closes, violations := rec.state()
	require.Zero(t, closes)
	require.Empty(t, violations)

	// Packets refused just before the connection closes are recorded in teardown, before the recorder closes.
	for range protocol.MaxConnUnprocessedPackets + drops {
		fake.receive(datagram(tracedID), addr)
	}
	tc.conn.destroyImpl(nil)
	runErr := make(chan error, 1)
	go func() { runErr <- tc.conn.run() }()
	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the run loop did not exit")
	}
	require.Equal(t, wantDrops(2*drops), rec.drops(), "teardown records the drops counted since the last handlePackets")
	closes, violations = rec.state()
	require.Equal(t, 1, closes)
	require.Empty(t, violations, "an event was recorded after the recorder closed")
}
