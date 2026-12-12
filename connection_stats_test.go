package quic

import (
	"context"
	"crypto/tls"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/testdata"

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
// BBRv3 transfer updates the estimate. Under -race it fails on an unsynchronized read.
// Every read must show the rate fields of one estimate: DeliveryRate is zero exactly when
// DeliveryRateTime is, and a set time is never before the test started. The time may go
// back, so reads are not compared with each other.
func TestConnectionStatsConcurrentRead(t *testing.T) {
	begin := time.Now()
	server, finish := startStatsTransfer(t, CongestionControlBBRv3, 8<<20)
	var stop atomic.Bool
	var seenOnce sync.Once
	seen := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			stats := server.ConnectionStats()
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
		}
	}()
	finish()
	// The estimate outlives the transfer, so the reader sees it however the two interleave.
	select {
	case <-seen:
	case <-time.After(5 * time.Second):
		t.Error("the concurrent reader never saw an estimate, so the check read nothing")
	}
	stop.Store(true)
	wg.Wait()
}
