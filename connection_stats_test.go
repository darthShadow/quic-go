package quic

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/testdata"
	"github.com/quic-go/quic-go/internal/utils"

	"github.com/stretchr/testify/require"
)

// waitForShutdownAtCleanup registers a cleanup that waits until no connection or transport
// goroutine runs. Closing a connection or a listener returns before its transport has
// stopped, and TestMain and the dial tests fail on a goroutine that outlives its test. Call
// it before the connections are made, so it runs after their cleanups.
func waitForShutdownAtCleanup(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		require.Eventually(t, func() bool { return !areConnsRunning() && !areTransportsRunning() },
			5*time.Second, 5*time.Millisecond, "a connection or transport goroutine still runs after the test closed its connections")
	})
}

// startStatsTransfer connects two endpoints over loopback UDP and starts the server
// sending size bytes on one stream. The server's sender uses cc, and the returned finish
// reads the stream to its end on the client. Its stats come from real ACKs.
func startStatsTransfer(t *testing.T, cc CongestionControl, size int) (server *Conn, finish func()) {
	t.Helper()
	waitForShutdownAtCleanup(t)
	tlsConf := testdata.GetTLSConfig()
	tlsConf.NextProtos = []string{"conn-stats"}
	listener, err := ListenAddr("127.0.0.1:0", tlsConf, &Config{MaxIdleTimeout: 2 * time.Second, CongestionControl: cc})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	client, err := DialAddr(ctx, listener.Addr().String(), &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"conn-stats"}}, &Config{MaxIdleTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.CloseWithError(0, "") })
	server, err = listener.Accept(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.CloseWithError(0, "") })
	stream, err := server.OpenUniStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() {
		_, err := stream.Write(make([]byte, size))
		if err == nil {
			err = stream.Close()
		}
		written <- err
	}()
	return server, func() {
		t.Helper()
		receive, err := client.AcceptUniStream(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, receive)
		if err != nil {
			t.Fatal(err)
		}
		if n != int64(size) {
			t.Fatalf("client read %d bytes, want %d", n, size)
		}
		if err := <-written; err != nil {
			t.Fatal(err)
		}
	}
}

func TestConnectionStatsDeliveryRate(t *testing.T) {
	const size = 8 << 20
	t.Run("bbr3 reports an estimate", func(t *testing.T) {
		begin := time.Now()
		server, finish := startStatsTransfer(t, CongestionControlBBRv3, size)
		finish()
		stats := server.ConnectionStats()
		if stats.DeliveryRate == 0 {
			t.Error("DeliveryRate = 0 after a transfer under BBRv3, want a bandwidth estimate")
		}
		if stats.DeliveryRateTime.IsZero() {
			t.Error("DeliveryRateTime is zero after a transfer under BBRv3, want the time of the sample that sets it")
		}
		if stats.DeliveryRateTime.Before(begin) || stats.DeliveryRateTime.After(time.Now()) {
			t.Errorf("DeliveryRateTime = %v, want between the test start %v and now", stats.DeliveryRateTime, begin)
		}
	})
	t.Run("default sender reports none", func(t *testing.T) {
		server, finish := startStatsTransfer(t, CongestionControlDefault, size)
		finish()
		stats := server.ConnectionStats()
		if stats.DeliveryRate != 0 || stats.DeliveryRateAppLimited || !stats.DeliveryRateTime.IsZero() {
			t.Errorf("rate fields under the default sender = {%d %t %v}, want all zero",
				stats.DeliveryRate, stats.DeliveryRateAppLimited, stats.DeliveryRateTime)
		}
	})
}

// TestConnectionStatsConcurrentRead reads ConnectionStats from another goroutine while a
// BBRv3 transfer updates the estimate and Path MTU discovery probes the path. Under -race
// it fails on an unsynchronized read, such as one of the discoverer's state.
// Every read must show the rate fields of one estimate: DeliveryRate is zero exactly when
// DeliveryRateTime is, and a set time is never before the test started. The time may go
// back, so reads are not compared with each other. Every read must also show a valid MTU,
// never zero. The two LastAcked1RTT times are zero together, and a set receive time is
// never before its send time.
func TestConnectionStatsConcurrentRead(t *testing.T) {
	begin := time.Now()
	server, finish := startStatsTransfer(t, CongestionControlBBRv3, 8<<20)
	var stop atomic.Bool
	var seenOnce, ackedOnce sync.Once
	seen, acked := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	var maxMTU uint16
	go func() {
		defer wg.Done()
		for !stop.Load() {
			stats := server.ConnectionStats()
			if stats.MTU < uint16(protocol.MinInitialPacketSize) || stats.MTU > protocol.MaxPacketBufferSize {
				t.Errorf("MTU = %d, want between %d and %d", stats.MTU, protocol.MinInitialPacketSize, protocol.MaxPacketBufferSize)
				return
			}
			maxMTU = max(maxMTU, stats.MTU)
			if (stats.DeliveryRate == 0) != stats.DeliveryRateTime.IsZero() {
				t.Errorf("torn read: DeliveryRate = %d with DeliveryRateTime = %v", stats.DeliveryRate, stats.DeliveryRateTime)
				return
			}
			if stats.DeliveryRate != 0 {
				seenOnce.Do(func() { close(seen) })
			}
			if at := stats.DeliveryRateTime; !at.IsZero() && (at.Before(begin) || at.After(time.Now())) {
				t.Errorf("DeliveryRateTime = %v, want between the test start %v and now", at, begin)
				return
			}
			sentAt, recvAt := stats.LastAcked1RTTSentAt, stats.LastAcked1RTTRecvAt
			if sentAt.IsZero() != recvAt.IsZero() {
				t.Errorf("torn read: LastAcked1RTTSentAt = %v with LastAcked1RTTRecvAt = %v", sentAt, recvAt)
				return
			}
			if sentAt.IsZero() {
				continue
			}
			ackedOnce.Do(func() { close(acked) })
			if sentAt.Before(begin) || recvAt.Before(sentAt) || recvAt.After(time.Now()) {
				t.Errorf("acknowledged pair = {%v %v}, want both between the test start %v and now, in that order", sentAt, recvAt, begin)
				return
			}
		}
	}()
	finish()
	// The estimate outlives the transfer, so the reader sees it however the two interleave.
	select {
	case <-seen:
	case <-time.After(5 * time.Second):
		t.Error("the concurrent reader never saw an estimate, so the check read nothing")
	}
	select {
	case <-acked:
	case <-time.After(5 * time.Second):
		t.Error("the concurrent reader never saw an acknowledged pair")
	}
	stop.Store(true)
	wg.Wait()
	t.Logf("the reader saw the MTU rise to %d", maxMTU)
}

// TestConnectionStatsMTU checks that ConnectionStats.MTU starts at the initial packet
// size, rises as probes are acknowledged, and falls back after a black-hole recovery.
func TestConnectionStatsMTU(t *testing.T) {
	t.Run("mirror follows the discoverer", func(t *testing.T) {
		// The discoverer's own steps, one at a time, with no network: the mirror is the
		// only way ConnectionStats sees the discoverer.
		rtt := utils.NewRTTStats()
		var mirror atomic.Uint32
		d := newMTUDiscoverer(rtt, 1280, 1452, nil)
		d.mirrorTo(&mirror)
		if got := mirror.Load(); got != 1280 {
			t.Fatalf("mirror after mirrorTo = %d, want the start size 1280", got)
		}
		now := monotime.Now()
		ping, size := d.GetPing(now)
		ping.Handler.OnLost(ping.Frame)
		if got := mirror.Load(); got != 1280 {
			t.Fatalf("mirror after a lost %d byte probe = %d, want 1280", size, got)
		}
		ping, size = d.GetPing(now)
		ping.Handler.OnAcked(ping.Frame)
		if got := mirror.Load(); got != uint32(size) || size <= 1280 {
			t.Fatalf("mirror after an acked %d byte probe = %d, want %d", size, got, size)
		}
		stale, _ := d.GetPing(now)
		d.Reset(1200, 1452)
		if got := mirror.Load(); got != 1200 {
			t.Fatalf("mirror after Reset = %d, want 1200", got)
		}
		stale.Handler.OnAcked(stale.Frame)
		if got := mirror.Load(); got != 1200 {
			t.Fatalf("mirror after an ack for a probe sent before Reset = %d, want 1200", got)
		}
	})

	t.Run("reads the mirror, not the discoverer", func(t *testing.T) {
		// The discoverer belongs to the run loop. Give the two different values, so a
		// read of the discoverer shows up whatever the scheduling.
		c := &Conn{
			rttStats:      utils.NewRTTStats(),
			mtuDiscoverer: newMTUDiscoverer(utils.NewRTTStats(), 1450, 1452, nil),
		}
		c.connStats.MTU.Store(1300)
		if got := c.ConnectionStats().MTU; got != 1300 {
			t.Errorf("MTU = %d with the mirror at 1300 and the discoverer at 1450, want 1300: ConnectionStats read the discoverer", got)
		}
	})

	t.Run("starts at the initial packet size", func(t *testing.T) {
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()
		waitForShutdownAtCleanup(t)
		// With discovery off, nothing but the starting size can set the MTU.
		server, _ := benchMTUConnectWithConfig(t, &benchMTUPath{PacketConn: pc},
			&Config{MaxIdleTimeout: 2 * time.Second, InitialPacketSize: 1300, DisablePathMTUDiscovery: true})
		if got := server.ConnectionStats().MTU; got != 1300 {
			t.Errorf("MTU = %d, want the configured initial packet size 1300", got)
		}
	})

	t.Run("rises on discovery and drops on black-hole recovery", func(t *testing.T) {
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer pc.Close()
		waitForShutdownAtCleanup(t)
		path := &benchMTUPath{PacketConn: pc, detect: true}
		var trace benchMTUTrace
		server, client := benchMTUPair(t, path, &trace)
		// The trace sees a size after the mirror took it, so the mirror is at least as large.
		traced := trace.size.Load()
		if got := server.ConnectionStats().MTU; got <= 1400 || int64(got) < traced {
			t.Fatalf("MTU = %d after discovery, want above 1400 and at least the traced %d", got, traced)
		}

		// From here the path carries no packet above 1252 bytes and reports EMSGSIZE.
		path.emsgsize.Store(true)
		path.limit.Store(1252)
		stream, err := server.OpenUniStream()
		if err != nil {
			t.Fatal(err)
		}
		sent := make(chan error, 1)
		go func() {
			_, err := stream.Write(make([]byte, 1<<20))
			if err == nil {
				err = stream.Close()
			}
			sent <- err
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		receive, err := client.AcceptUniStream(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, receive); err != nil {
			t.Fatal(err)
		}
		if err := <-sent; err != nil {
			t.Fatal(err)
		}
		// Only an acknowledged probe raises the MTU, and none above 1252 gets through.
		if got := server.ConnectionStats().MTU; got < 1200 || got > 1252 {
			t.Errorf("MTU = %d after the path shrank to 1252, want 1200 to 1252", got)
		}
	})
}
