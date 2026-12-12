# quic-go Patches

Base: quic-go `v0.66.0`, commit `d08d86670a1b480bb81a216fb59f6a2b23e8d444`.
Module path: `github.com/quic-go/quic-go`.

This fork carries the changes that shunpike needs from quic-go. Shunpike's
engine runs QUIC between peers over a `net.PacketConn` that wraps a Tailscale
magicsock bind, on direct paths that can be long and lose packets. Each patch
is opt-in: a build that sets none of the new options keeps upstream behavior,
apart from the shared congestion window ceiling (D10), the app-limited signal
that the default sender ignores (D9), the run loop's timer reset (Q11), the comparison of
non-UDP value addresses (Q10), the release of a refused packet's buffer (Q13),
the filling of the packet that starts a DATA frame (Q14), large-chunk copies
through `io.ReaderFrom` (Q15), `EnableFullDuplex` on the HTTP/3 response writer (Q16)
and the closing of a request body when its request ends (Q17).

## Tags and History

The fork tag format is `<upstream-version>-shunpike.<n>`.

- `v0.64.1-shunpike.1`, the first release, points at the earlier, finer
  history: one commit per patch and follow-up fix.
- `v0.64.1-shunpike.2` is the first tag on the consolidated history, which
  groups the same patches into four commits by area. Its Go code is the same
  as `v0.64.1-shunpike.1`; only this file and the fork CI workflow differ.
- `v0.66.0-shunpike.1` replays the same six commits on upstream `v0.66.0`.
  The congestion, PMTU, ACK, and gap patches were ported to upstream's new
  sender interface, `internal/udp` package, received-packet queue, and
  two-level frame sorter gap list; Q1 and Q4 below describe the result.
- `v0.66.0-shunpike.2` regroups the patches into the five commits of Commit
  Layout and adds Q9 to Q11. Its Go code differs from `v0.66.0-shunpike.1` by
  those three patches and the ACK cadence change in Q6.
- `v0.66.0-shunpike.3` adds Q12 to Q14.
- `v0.66.0-shunpike.4` adds Q15.
- `v0.66.0-shunpike.5` carries the Q12 drop-trace fix (a subscribed
  `Transport` defers a refused packet's `PacketDropped` event to the
  connection's run loop) and the rewrites of this file.
- `v0.66.0-shunpike.6` adds Q16 and Q17, and changes Q14 so that a `Write`
  that sends nothing leaves no DATA frame behind (upstream #6386).
- `v0.66.0-shunpike.7` adds Q18.
- `v0.66.0-shunpike.8` changes Q18: `DeliveryRateTime` and the app-limited
  flag describe the sample or loss lower bound that sets `DeliveryRate`.

## Patch Inventory

Each patch lives in one commit of Commit Layout below, except three. Q4 spans
Path recovery (the adapter part) and Streams (the gap limit). Q5 has its
controls in Congestion and adds counters in Path recovery and Streams. Q18
spans Congestion (rate estimate) and Path recovery (MTU mirror). The
Commit column names each patch's commit or commits.

| Patch | Commit | Why | Intent and Opt-In | Tests | Source |
|---|---|---|---|---|---|
| Q1 | Congestion | Shunpike's engine policies select BBRv3; upstream offers only its Reno-mode renoSender. | `Config.CongestionControl = CongestionControlBBRv3` selects the BBRv3 port for initial and migrated paths. The zero value keeps upstream's Reno-mode renoSender, which `CongestionControlName` still reports as `cubic`. `CongestionControlName` uses the same factory. BBRv3 plugs into upstream's `SendAlgorithm` through `bbr3_adapter.go`. The interface gains `OnAppLimited` and `OnAckReceived`, which the Reno sender ignores. The adapter reads bytes in flight from the sent packet handler and packet sizes from its own records, and the handler, not the sender, updates connection statistics. | `TestDefaultConfigSelectsUpstreamSender`, `TestSenderIdentityBBRv3`, `TestCongestionControlName`, `TestBBR3AdapterDerivesSenderInputs`. | `bbr3-quic-go.patch`. |
| Q2 | Congestion | An engine `Policy` picks the loss profile for each connection. | `BBRNoLowerBounds` and `BBRLossThresholdPercent` belong to each sender. Zero percent selects 2 percent; 1-100 are accepted. | `TestBBRLossThresholdBounds`, `TestCongestionControlConfigValidation`. | `bbr3-quic-go.patch`. |
| Q3 | Path recovery | Packets above a path MTU that shrinks after the handshake are lost, and upstream has no way back to a smaller size. | `PMTUBlackHoleDetection` enables post-handshake data-packet EMSGSIZE and two-PTO fallback to 1200 bytes, then re-probing. Probe errors remain probe losses. | `TestPMTUErrorSignal`. | `quic-pmtu-blackhole.patch`. |
| Q4 | Path recovery (adapter part); Streams (gap limit) | Shunpike's packet connection wraps a magicsock bind, not a UDP socket, so it reports DF and GSO through methods. Upstream refuses stream data beyond 4096 gaps, a count that the engine's default dial policy's 128 MiB stream window can pass under loss. | Adapter DF/GSO capabilities opt in through methods. `ScaledStreamGapLimit` allows one gap per KiB of the stream's current receive window plus one, and never fewer than upstream's 4096 (49,153 at 48 MiB). Default streams and CRYPTO keep 4096. Upstream's two-level gap list finds a frame's first and last gap by binary search over the chunks and then within one chunk, in place of linear endpoint searches, so the fork's earlier choice of search end by offset is dropped. A frame still visits each gap it covers. Shunpike enables it on both client and server receivers; an engine admits only peers with a live lease. | `TestAdapterCapabilities`, `TestAdapterGSOSegments`, `TestScaledGapLimit`. | `quic-adapter-pmtu.patch`. |
| Q5 | Congestion; the Path recovery and Streams commits add their counters | Tuning experiments need controls and counters that must not ship in default builds. | `shunpike_research` compiles the QG controls, diagnostic output, `BenchSnapshot`, `BenchBBRTuning` and their counters. They are absent from default builds. | Research-tag control checks and both tagged/default builds. | `quic-bbr-tuning.patch`, `quic-bbr-defaults.patch` and Q4 counter hunks. |
| Q6 | Congestion | Shunpike's default dial policy turns ACK decimation on. | `Config.ACKDecimation`, off by default, controls ACKs sent by either endpoint for application data. After 100 received packets it ACKs every 10 ack-eliciting packets with delay min(25 ms, min RTT / 4), and ACKs an ack-eliciting packet at once while a gap sits below a newest received range of at most four packets. No environment switch. | `TestConfigACKDecimation`, `TestACKDecimationConnection`, `TestACKDecimationCadence`, `TestACKDecimationCountsAllPackets`, `TestACKDecimationQuickAckAfterGap`, `TestACKDecimationDelay`. | `quic-pacer-ack4.patch`. |
| Q7 | Congestion | BBRv3 needs a pacer that follows the measured quiche reference; 0.5 ms lumps cut send calls and CPU per byte at high rates. | BBRv3 uses the measured quiche pacer: initial and idle bursts, 0.5 ms lumps bounded by one GSO buffer and a quarter of cwnd, late-wakeup catch-up with a 4 ms debt cap. Only ack-eliciting packets admitted with at least one MSS of pacing budget advance the schedule; packets sent without that budget (PING-ACKs, PTO probes, coalesced extras) do not add debt. The default sender retains the upstream token bucket. | `TestQuichePacerBursts`, `TestQuichePacerLumps`, `TestBBR3LumpSpansHalfMillisecond`, `TestQuichePacerCatchup`, `TestQuichePacerDebtCap`, `TestQuichePacerResets`, `TestBBR3PacerChargesOnlyAdmittedPackets`, `TestBBR3PacerChargesAdmittedPackets`; upstream pacer tests. | `quic-pacer-ack4.patch`. |
| Q8 | Path recovery | Shunpike calls `ProbeNow` when magicsock confirms that a peer's direct path works again, so QUIC need not wait out its PTO backoff. | Probe now: `(*Conn).ProbeNow()` requests up to two PING-only 1-RTT packets in PTO backoff with outstanding data. Calls merge and bypass the congestion window while the send queue has room. The call preserves outstanding frames, the scheduled timeout, the probe count, congestion and RTT state; without a call, upstream behavior stays unchanged. | `TestProbeNow`, `TestProbeNowAfterBackoff`. | Direct path recovery. |
| Q9 | Congestion | The BBRv3 sender kept the send state of each packet in flight in a map keyed by packet number, so a bulk sender hashed a key on every send, ack and loss and allocated a record on every send. | `b3PktTable` replaces the map with slots indexed by packet number and reuses released records, so a steady send and ack loop allocates nothing. When the slots would span more than about twice their record count plus a fixed slack, the front records move to a side map that lookups also read, and a record there waits for a late callback or the prune. Lookups, takes and prunes return what the map returned. Only the BBRv3 sender uses it. | `TestB3PktTableMatchesMap`, `TestB3PktTableOrphansMatchMap`, `TestB3PktTableSpanFollowsRecords`, `TestB3PktTableOrphanKeepsSlotsBounded`, `TestB3PktTableEmptiedTableReleasesMemory`, `TestB3PktTableSteadyStateAllocatesNothing`. | Local change. |
| Q10 | Path recovery | `addrsEqual` formatted both addresses with `String()` for every address that is not a `*net.UDPAddr`, so a connection over a custom `PacketConn` paid two string formats per packet checked. Shunpike's peers are keyed by a fixed-size node key, which is such an address. | When both addresses have the same dynamic type and that type holds only plain values (bool, numbers, strings, and arrays and structs of them), `addrsEqual` compares them with `==`. Other types, and addresses of different types, keep the string comparison. The answer for each type is cached. This changes behavior for all callers: a plain-value address type whose `String()` maps different values to one string no longer matches across those values. Shunpike's node key prints injectively, so it is unaffected. | `TestAddrsEqualValueAddresses`. | Local change. |
| Q11 | Congestion | Each pass through the run loop called `Timer.Reset` with the deadline the timer already had, and every reset costs the runtime a timer-heap update. | `timerState` records the deadline the run loop last armed, and `Conn.resetTimer` calls `Timer.Reset` only when the deadline differs; a timer that fired is reset even to the deadline it fired for. This changes behavior for all callers: the timer drives ACK, loss, pacing and idle deadlines, and the deadlines themselves do not change. | `TestTimerStateNeedsReset`. | Local change. |
| Q12 | Path recovery | A `Transport` read each datagram through `ReadFrom`: the adapter's receive worker queued a batch, the `Transport`'s listen goroutine took it and copied it, so every datagram crossed a goroutine hop. Removing the hop lowered the client's total CPU per GB in the perf round's lab cells. | A `net.PacketConn` that implements the unexported `packetSubscriber` (see Adapter Contract) is subscribed to when the `Transport` starts, and the `Transport` starts no listen goroutine. `deliverPacket` copies each datagram into a pooled buffer and stamps its receive time, on the adapter's worker. On a subscribed `Transport`, a packet that a full connection queue refuses is counted in an atomic field instead of recorded on the delivering goroutine, and the connection's run loop records one `PacketDropped` event per counted drop before it processes its next packets, so a full connection queue's drop events no longer block delivery to other connections. A read error reaches `onErr` once; `onErr` only queues it, and one watcher goroutine closes the `Transport`, waits for a concurrent close to finish, calls `unsubscribe` and only then closes the tracer and `listening`, so no delivery records after the tracer closes. A `Conn` that does not implement the interface, or refuses the subscription, keeps the listen loop. There is no `Config` field: only the adapter's type opts in (shunpike's engine endpoint, which subscribes whether it serves, dials or both). The send queue now starts before the listen loop, which changes nothing for other callers. | `TestTransportSubscribeCopiesDatagrams`, `TestTransportSubscribeCloseDrainsDeliveries`, `TestTransportSubscribeAttachErrorDoesNotDeadlock`, `TestTransportSubscribeReadError`, `TestTransportSubscribeRefusedReadsFromConn`, `TestTransportSubscribeReadErrorWaitsForConcurrentClose`, `TestTransportSubscribeDropTraceDoesNotBlock`. | Local change. |
| Q13 | Path recovery | A connection holds at most 256 unprocessed packets and drops the 257th. A burst that the run loop has not drained is lost and the sender retransmits it over a long path. | `Config.BlockReceiveQueue`, off by default. When on, a packet for the active path waits while the main queue holds 256 packets: `Push` wakes the run loop, then waits until the queue is down to 128, a path switch, or `Clear`, and checks for room again after every wake-up. The kernel socket buffer holds the packets meanwhile. A packet from a path that is not active never waits. While one `Push` waits, no connection on that `Transport` receives packets, so a server must not enable it; shunpike enables it only on an engine that does not serve. This changes behavior for all callers: a refused packet's buffer, which was not returned to the pool, is now released with the option off or on. | `TestReceivedPacketQueueBlockWaitsUntilLowWater`, `TestReceivedPacketQueueBlockRefilledBeforeWake`, `TestReceivedPacketQueueBlockSwapActive`, `TestReceivedPacketQueueBlockDoesNotWaitForOtherPaths`, `TestReceivedPacketQueueNoBlockAfterClear`, `TestConnectionBlockReceiveQueueClear`, `TestConnectionRunTeardownWithWaitingPush`, `TestTransportCloseWithBlockedListenLoop`, `TestTransportBlockedQueueStallsSibling`, `TestConnectionMaxUnprocessedPackets`. | Local change. |
| Q14 | Streams | `http3.Stream.Write` wrote a DATA frame's header alone, so a 34 to 38 byte packet left first and ended the batch of packets that share one send call. The rest of a split frame had the same fault when a blocked `Write` waited behind it. | The `Write` that starts a DATA frame sends the header and up to `1452 - len(header)` payload bytes in one call, from a 1452-byte buffer that each `Stream` allocates on its first such write. `SendStream` adds the blocked bytes to the next STREAM frame (`topUpLen`), up to the frame's free room, so a short rest fills its packet; flow control, the packet size and `MaxDataLen` still clamp it and it is charged once. Reserved frames, limited writes and header-only writes keep their paths. A `Write` that sends no byte of its new DATA frame, header included, leaves no frame behind, so the next `Write` starts a fresh one and `Stream.Close` finishes the stream (upstream #6386). The header and the first payload bytes are one write here, so a write blocked on flow control or an expired deadline can send nothing where upstream's header-only write would not. The server therefore still resets the stream when its handler returns after such a failed `Write` and no later `Write` sent data, like it does after a write that failed partway through a frame. A write that sent part of the header or payload keeps the frame. This changes behavior for all callers, not behind an option: the header and the first payload bytes are one `Write` call on the underlying stream. Fork CI vets and tests `./http3/...` from this patch on. | `TestSendStreamTopUpUnblocksWriter`, `TestSendStreamTopUpShortRestBeforeSecondWrite`, `TestSendStreamTopUpDeadline`, `TestSendStreamTopUpRandomized`, `TestStreamWriteHeaderWithPayload`, `TestStreamWritePartialErrorOnSecondWrite`, `TestStreamCloseAfterFailedWrite`, `TestServerHandlerReturnsAfterFailedWrite`; `TestStreamTryWriteAllAfterPartialWrite`, `TestStreamCloseAfterPartialWrite` and `TestResponseWriterDataRetry` expect the combined call; `TestStreamWriteRetry` expects one frame when nothing was written. | Local change; upstream #6386 (`6f4bb6dc`); `fork-ci.yml` (ci commit). |
| Q15 | Streams | `io.Copy` into the HTTP/3 response writer or a stream wrote 32 KiB at a time (8 KiB for client request bodies), and each write's remainder left as a short packet unless the next write was already waiting. | The response writer, `http3.Stream`, `http3.RequestStream`, `quic.SendStream` and `quic.Stream` implement `io.ReaderFrom`: each passes what one source `Read` returns, up to 128 KiB, to its own `Write` through a pooled buffer, and never waits for more bytes. The client sends request bodies through it. This changes behavior without an option: `io.Copy` into these types writes larger chunks unless the source implements `io.WriterTo`, and `io.CopyBuffer`'s buffer is not used. A write deadline doesn't interrupt a `Read` blocked on the source. A type that embeds `*quic.Stream`, `*quic.SendStream`, `*http3.Stream` or `*http3.RequestStream` and overrides `Write` must also override `ReadFrom`. | `TestSendStreamTopUpRandomized` (a returned `Write` keeps no reference to its buffer), `TestSendStreamReadFromDoesNotWait`, `TestStreamReadFromDoesNotWait`, `TestStreamReadFromFile`, `TestResponseWriterReadFrom`. | Local change. |
| Q16 | Streams | `http.NewResponseController(w).EnableFullDuplex()` returned `http.ErrNotSupported` for an HTTP/3 handler, although an HTTP/3 stream always lets the handler read the request body while it writes the response. A handler written for HTTP/1 and HTTP/2 that calls it failed on HTTP/3. | The response writer implements `EnableFullDuplex() error` and returns nil, the answer of Go's HTTP/2 server. This changes behavior for all callers, not behind an option: the call no longer reports an error. | `TestResponseWriterEnableFullDuplex`. | Local change. |
| Q17 | Streams | The client closed a request body only after copying it ended. A `Read` blocked on a body (a pipe waiting for its producer) was never interrupted after the response header arrived: a canceled context reset the stream, but the goroutine that sends the body stayed in `Read` and kept the body open. | While a goroutine sends the request body, the goroutine that watches the request closes `req.Body` when the request context is canceled, when the application closes the response body, when a read of the response body fails with an error other than `io.EOF`, and when the request stream's send side is canceled other than by the client's own `Close` (the server sent STOP_SENDING or the connection closed), so a blocked `Read` returns. The body's `Close` already has to allow this (`http.Request.Body`). A response body that ends with a clean `io.EOF` does not close it: an upload that is still running goes on until one of those ends, like Go's HTTP/2 client; after such an `io.EOF` the watcher exits once the body is sent. A failure of the gzip decoder that the client adds by default does not close it either: the body stays open until the response is closed or the request canceled, as in Go's HTTP/2 client. The goroutine that sends the body and the watcher share one close, so the body's `Close` runs once; the request goroutines use the body, content length and trailers they saw when the request started, so a request that the application reuses after closing the response keeps its new body open and sends what it started with. The watcher does not close a body that no goroutine sends, because the request failed before the body was used: `Transport` closes `req.Body` itself when `RoundTrip` fails, as before, so it is closed once; a request whose header could not be sent but whose response arrived leaves its body to the application, as before. This changes behavior for all callers: the body is also closed when the request ends before it was sent completely, and an upload that outlives the response's `io.EOF` is not stopped by it. | `TestClientRequestEndInterruptsBlockedBodyRead`, `TestClientResponseEOFKeepsBlockedBodyRead`, `TestClientRequestBodyClosedOnce`, `TestClientRequestReuseKeepsNewBody`, `TestClientRequestReuseKeepsSendingState`, `TestClientRequestHeaderWriteFailureLeavesBodyToCaller`. | Local change. |
| Q18 | Congestion; Path recovery | Callers that watch a connection need its delivery-rate estimate and path MTU, which upstream's `ConnectionStats` does not report. | `ConnectionStats` gains `DeliveryRate`, `DeliveryRateAppLimited`, `DeliveryRateTime` and `MTU`. The sent packet handler publishes the three rate fields as one snapshot wherever it stores the congestion window. The BBRv3 sender supplies its bandwidth estimate, whether the sample that sets that estimate was taken while app-limited, and the ACK time of the sample that sets the estimate, or, while the loss lower bound sets it, the time that bound was last set (with the app-limited flag false). Later ACKs that set nothing anew leave the time unchanged, so they publish no new snapshot, and it can move back whenever `DeliveryRate` switches to an estimate set earlier. The sender keeps this in reporting-only state beside its bandwidth filter and lower bound, and no decision reads it. The snapshot is cleared while the sender has no estimate, so a path migration reads zero until the new path's first estimate. The default sender leaves the fields zero. `MTU` is mirrored into an atomic field wherever the path MTU changes, so `ConnectionStats` never reads run-loop state. No sender or path behavior changes. Fork CI vets and tests `./internal/utils/...` from this patch on. | `TestConnectionStatsDeliveryRate`, `TestConnectionStatsMTU`, `TestConnectionStatsConcurrentRead`, `TestBBR3DeliveryRateAppLimitedFollowsSample`, `TestBBR3DeliveryRateTimeFollowsSample`, `TestSentPacketHandlerMigrationClearsDeliveryRate`. | Local change; `fork-ci.yml` (ci commit). |

`CongestionControlBBRv3` is a package constant used in `Config.CongestionControl`.
BBRv3 does not respond to CE marks, so selecting it disables ECN.
Defaults in normal and research builds are 10 s ProbeRTT,
0 percent pacing margin, uncapped ACK aggregation over ten rounds, and 15 percent
headroom. The research control `QG_BBR_DEFAULTS=previous` keeps the prior profile available for experiments.
Individual research controls override the selected research profile.

## Commit Layout

`main` holds one commit per unit on upstream `v0.66.0`, in this order:

1. ci: `.github/workflows/fork-ci.yml` only.
2. congestion: Q1, Q2, Q5, Q6, Q7, Q9, Q11 and Q18 (rate estimate) (BBRv3,
   the quiche pacer, the sent-packet table, ACK decimation, the run-loop
   timer).
3. path recovery: Q3, Q4 (adapter part), Q5 (counters), Q8, Q10, Q12, Q13 and
   Q18 (MTU mirror) (packet adapters, PMTU black-hole recovery, `ProbeNow`,
   address comparison, the receive subscription, the waiting receive queue).
4. streams: Q4 (gap limit), Q5 (counters), Q14 (the filled first packet),
   Q15 (large-chunk copies), Q16 (`EnableFullDuplex`) and Q17 (the request body
   closed when its request ends).
5. docs: this file only.

Only the ci commit changes `fork-ci.yml` and only the docs commit changes this
file. A change folds into the unit that owns its behavior, with its tests
(`git commit --fixup=<unit commit>`, then `git rebase -i --autosquash
<base tag>`); it does not land as a commit of its own. A change that touches a
package fork CI does not test adds that package to `fork-ci.yml` in the ci
commit. `main` is pushed only together with a new signed tag, after checking
that every earlier published `main` tip stays reachable from a tag or a kept
branch; published tags never move.

## Adapter Contract

The adapter retains socket ownership and logical addresses. `SupportsDF() bool`
reports Don't Fragment support. GSO uses `SupportsGSO() bool` and
`WriteSegments([]byte, net.Addr, uint16) (int, error)`; zero segment size requests
one datagram. Write errors propagate. A plain packet connection keeps upstream
behavior.

A packet connection that also implements the unexported
`SubscribePackets(deliver func([]byte, net.Addr), onErr func(error)) (unsubscribe func(), ok bool)`
hands each datagram to the `Transport` on its own receive goroutines, and no
goroutine of the `Transport` reads from it (Q12). `deliver` copies the data
before it returns. `onErr` only queues and never calls back into the
connection. `unsubscribe` stops new calls and waits for the running ones, so it
must not run inside either callback.

## Quiche Anchor

Google quiche pin: `7980e3d5d89a389035793924f96682e94c867860`.
`internal/congestion/anchor_test.go` records the anchor parameters, with
Bbr2Sender and Bbr3Sender values beside fork values. Gains use Q8 quantization and
window sizes use a common 1200-byte MSS. Structural rows exercise sender behavior;
`TestAnchorDefaults` checks shipped values. Deviations and their reasons follow.

## Deviations

**D1.** The explicit loss profile disables lower bounds and selects 5 percent
loss; default BBR keeps active lower bounds and 2 percent. The explicit profile
improves random-loss goodput; congestion loss and competition remain unmeasured.

**D2.** ProbeRTT can start from Startup instead of only at the end of ProbeDown;
both intervals are 10 s. This behavior is retained from the measured defaults
bundle; its individual effect is not isolated.

**D4.** ACK aggregation uses one Startup round instead of Bbr2Sender's ten; later
rounds are ten and uncapped. This behavior is retained from the measured defaults
bundle; its individual effect is not isolated.

**D6.** Loss tests run per packet; ProbeUp caps inflight_hi and uses a bandwidth
plateau exit, with a 2.25 cwnd gain. Combined exit changes increase latency; the
anchor ProbeUp variant raises drops without a robust throughput gain. The cwnd
gain's individual effect is not isolated.

**D7.** ProbeDown exits only when drained instead of also after one min_rtt.
Alternative exit rules increase latency with deep queues; the ProbeDown exit
effect is not isolated.

**D8.** Startup pacing uses Q8 gain 710 and exits after six loss events; Drain
uses gain 128 and a three-round limit. The port retains these values without
measurements.

**D9.** Two consecutive SendAny send opportunities with empty packers explicitly
mark delivery samples app-limited through max(delivered + inflight, 1), with no
application Write started on any stream between them. At each pass, every send
stream must have no queued data or pending Write and must have stream flow-control
credit, and the connection must have flow-control credit. A Write that is blocked
or still waking after its last frame is packed does not trigger the signal.
Stream and connection flow-control limits, cwnd, pacing, send-queue, and
amplification limits do not trigger it. An application that drains a chunk and
goes idle still triggers it on the second qualifying pass. The zero-inflight
heuristic stays beside this signal. The measured bundle shows no post-Startup
stall; the app-limited change's individual effect is not isolated.

**D10.** The maximum cwnd is 50,400,000 bytes (42,000 packets at 1,200 bytes)
instead of the anchor's 2,000 packets. The shared constant also sets the default
Reno sender's ceiling to 42,000 packets, scaled by the current datagram size.
The larger ceiling supports high-bandwidth paths with long RTTs; doubling it
reduces measured goodput at 350 ms RTT. Server memory per connection remains
unmeasured.

**D11.** BBRv3 charges its quiche pacer only for ack-eliciting packets admitted
with at least one MSS of pacing budget. Unadmitted packets leave its schedule
unchanged. Burst tokens, lumps, idle restart, and the 4 ms catch-up cap stay in
place. The measured bundle shows no post-Startup stall; the pacer admission
change's individual effect is not isolated.

Lumps span 0.5 ms at the pacing rate instead of the anchor's two packets.
They have a two-packet minimum, bounded by one GSO buffer and a quarter of cwnd;
a small window, bandwidth below 1.2 Mbit/s, or a full cwnd reduces them to one
packet. Larger lumps reduce send calls and CPU cost at high rates while keeping
measured goodput and latency within the baseline intervals.

## Upstream Test Fixture

`configWithNonZeroNonFunctionFields` in `config_test.go` supplies nonzero values
for the seven new Config fields. The Clone and populateConfig checks cover them.
