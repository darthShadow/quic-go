# quic-go Patches

Base: quic-go `v0.66.0`, commit `d08d86670a1b480bb81a216fb59f6a2b23e8d444`.
Module path: `github.com/quic-go/quic-go`.

This fork carries the changes that shunpike needs from quic-go. Shunpike's
`n4` package serves HTTP/3 between a media server and its clients over a
`net.PacketConn` that wraps a Tailscale magicsock bind, on direct paths that
can be long and lose packets. Each patch is opt-in: a build that sets none of
the new options keeps upstream behavior, apart from the shared congestion
window ceiling (D10) and the app-limited signal that the default sender
ignores (D9).

## Tags and History

The fork tag format is `<upstream-version>-shunpike.<n>`.

- `v0.64.1-shunpike.1`, the first release, points at the earlier, finer
  history: one commit per patch and follow-up fix.
- `v0.64.1-shunpike.2` is the first tag on the consolidated history, which
  groups the same patches into four commits by area. Its Go code is the same
  as `v0.64.1-shunpike.1`; only this file and the fork CI workflow differ.
- `main` replays the same six commits on upstream `v0.66.0`. The congestion,
  PMTU, ACK, and gap patches were ported to upstream's new sender interface,
  `internal/udp` package, received-packet queue, and two-level frame sorter gap
  list; Q1 and Q4 below describe the result.

## Patch Inventory

Each patch lives in one of these commits:

- Congestion: `feat(congestion): add an opt-in BBRv3 sender with the quiche pacer`
- PMTU and adapters: `feat(quic): recover from path MTU black holes through packet adapters`
- ACK and probes: `feat(conn): add optional ACK decimation and ProbeNow`
- Scaled gaps: `feat(streams): opt receivers into a scaled stream gap limit`

| Patch | Commit | Why | Intent and Opt-In | Tests | Source |
|---|---|---|---|---|---|
| Q1 | Congestion | Shunpike's `n4` policies select BBRv3; upstream offers only its Reno-mode renoSender. | `Config.CongestionControl = CongestionControlBBRv3` selects the BBRv3 port for initial and migrated paths. The zero value keeps upstream's Reno-mode renoSender, which `CongestionControlName` still reports as `cubic`. `CongestionControlName` uses the same factory. BBRv3 plugs into upstream's `SendAlgorithm` through `bbr3_adapter.go`. The interface gains `OnAppLimited` and `OnAckReceived`, which the Reno sender ignores. The adapter reads bytes in flight from the sent packet handler and packet sizes from its own records, and the handler, not the sender, updates connection statistics. | `TestDefaultConfigSelectsUpstreamSender`, `TestSenderIdentityBBRv3`, `TestCongestionControlName`, `TestBBR3AdapterDerivesSenderInputs`. | `bbr3-quic-go.patch`. |
| Q2 | Congestion | An `n4` `Policy` picks the loss profile for each connection. | `BBRNoLowerBounds` and `BBRLossThresholdPercent` belong to each sender. Zero percent selects 2 percent; 1-100 are accepted. | `TestBBRLossThresholdBounds`, `TestCongestionControlConfigValidation`. | `bbr3-quic-go.patch`. |
| Q3 | PMTU and adapters | Packets above a path MTU that shrinks after the handshake are lost, and upstream has no way back to a smaller size. | `PMTUBlackHoleDetection` enables post-handshake data-packet EMSGSIZE and two-PTO fallback to 1200 bytes, then re-probing. Probe errors remain probe losses. | `TestPMTUErrorSignal`. | `quic-pmtu-blackhole.patch`. |
| Q4 | PMTU and adapters (adapter part); Scaled gaps (gap limit) | Shunpike's packet connection wraps a magicsock bind, not a UDP socket, so it reports DF and GSO through methods. Upstream refuses stream data beyond 4096 gaps, a count that the `n4` client's 128 MiB stream window can pass under loss. | Adapter DF/GSO capabilities opt in through methods. `ScaledStreamGapLimit` allows one gap per KiB of the stream's current receive window plus one, and never fewer than upstream's 4096 (49,153 at 48 MiB). Default streams and CRYPTO keep 4096. Upstream's two-level gap list finds a frame's first and last gap by binary search over the chunks and then within one chunk, in place of linear endpoint searches, so the fork's earlier choice of search end by offset is dropped. A frame still visits each gap it covers. Shunpike enables it on both client and server receivers; an `n4` server admits only peers with a live lease. | `TestAdapterCapabilities`, `TestAdapterGSOSegments`, `TestScaledGapLimit`. | `quic-adapter-pmtu.patch`. |
| Q5 | Congestion; the PMTU and scaled-gap commits add their counters | Tuning experiments need controls and counters that must not ship in default builds. | `shunpike_research` compiles the QG controls, diagnostic output, `BenchSnapshot`, `BenchBBRTuning` and their counters. They are absent from default builds. | Research-tag control checks and both tagged/default builds. | `quic-bbr-tuning.patch`, `quic-bbr-defaults.patch` and Q4 counter hunks. |
| Q6 | ACK and probes | Shunpike's default `n4` client policy turns ACK decimation on. | `Config.ACKDecimation`, off by default, controls ACKs sent by either endpoint for application data. After 100 received packets it ACKs every 4 ack-eliciting packets with delay min(25 ms, min RTT / 4). No environment switch. | `TestConfigACKDecimation`, `TestACKDecimationConnection`, `TestACKDecimationCadence`, `TestACKDecimationCountsAllPackets`, `TestACKDecimationDelay`. | `quic-pacer-ack4.patch`. |
| Q7 | Congestion | BBRv3 needs a pacer that follows the measured quiche reference; 0.5 ms lumps cut send calls and CPU per byte at high rates. | BBRv3 uses the measured quiche pacer: initial and idle bursts, 0.5 ms lumps bounded by one GSO buffer and a quarter of cwnd, late-wakeup catch-up with a 4 ms debt cap. Only ack-eliciting packets admitted with at least one MSS of pacing budget advance the schedule; packets sent without that budget (PING-ACKs, PTO probes, coalesced extras) do not add debt. The default sender retains the upstream token bucket. | `TestQuichePacerBursts`, `TestQuichePacerLumps`, `TestBBR3LumpSpansHalfMillisecond`, `TestQuichePacerCatchup`, `TestQuichePacerDebtCap`, `TestQuichePacerResets`, `TestBBR3PacerChargesOnlyAdmittedPackets`, `TestBBR3PacerChargesAdmittedPackets`; upstream pacer tests. | `quic-pacer-ack4.patch`. |
| Q8 | ACK and probes | Shunpike calls `ProbeNow` when magicsock confirms that a peer's direct path works again, so QUIC need not wait out its PTO backoff. | Probe now: `(*Conn).ProbeNow()` requests up to two PING-only 1-RTT packets in PTO backoff with outstanding data. Calls merge and bypass the congestion window while the send queue has room. The call preserves outstanding frames, the scheduled timeout, the probe count, congestion and RTT state; without a call, upstream behavior stays unchanged. | `TestProbeNow`, `TestProbeNowAfterBackoff`. | Direct path recovery. |

`CongestionControlBBRv3` is a package constant used in `Config.CongestionControl`.
BBRv3 does not respond to CE marks, so selecting it disables ECN.
Defaults in normal and research builds are 10 s ProbeRTT,
0 percent pacing margin, uncapped ACK aggregation over ten rounds, and 15 percent
headroom. The research control `QG_BBR_DEFAULTS=previous` keeps the prior profile available for experiments.
Individual research controls override the selected research profile.

## Adapter Contract

The adapter retains socket ownership and logical addresses. `SupportsDF() bool`
reports Don't Fragment support. GSO uses `SupportsGSO() bool` and
`WriteSegments([]byte, net.Addr, uint16) (int, error)`; zero segment size requests
one datagram. Write errors propagate. A plain packet connection keeps upstream
behavior.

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
for the six new Config fields. The Clone and populateConfig checks cover them.
