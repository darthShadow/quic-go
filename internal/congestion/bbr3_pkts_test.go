package congestion

import (
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
)

// TestB3PktTableMatchesMap replays random sequences of send, skip, ack, loss and prune on the table and
// on a map, the structure it replaces, and requires the same lookups and the same pruned set after every step.
// Sends mostly climb by one, skip packet numbers, and sometimes restart low, as the packet number spaces
// of one connection do.
func TestB3PktTableMatchesMap(t *testing.T) {
	const (
		steps = 1500
		age   = 50 * time.Millisecond
	)
	for seed := uint64(1); seed <= 20; seed++ {
		rng := rand.New(rand.NewPCG(seed, seed*7919))
		var table b3PktTable
		model := make(map[protocol.PacketNumber]b3Pkt)
		now := monotime.Now()
		next := protocol.PacketNumber(rng.IntN(5))
		lo, hi := next, next // the numbers worth probing: everything ever sent, plus a margin

		check := func(step int, op string) {
			t.Helper()
			if table.len() != len(model) {
				t.Fatalf("seed %d step %d after %s: len=%d, map has %d", seed, step, op, table.len(), len(model))
			}
			for pn := lo - 3; pn <= hi+3; pn++ {
				want, wantOK := model[pn]
				got := table.get(pn)
				if (got != nil) != wantOK || (got != nil && *got != want) {
					t.Fatalf("seed %d step %d after %s: get(%d)=%v, map has %v (%t)", seed, step, op, pn, got, want, wantOK)
				}
			}
		}

		for step := 0; step < steps; step++ {
			now = now.Add(time.Duration(rng.IntN(3)) * time.Millisecond)
			switch op := rng.IntN(100); {
			case op < 45: // send
				switch r := rng.IntN(100); {
				case r < 8:
					next += protocol.PacketNumber(1 + rng.IntN(20)) // skipped numbers
				case r < 10:
					next = protocol.PacketNumber(rng.IntN(int(next) + 1)) // another packet number space starts low
				}
				rec := b3Pkt{size: uint64(1 + rng.IntN(1500)), sentTime: now, delivered: uint64(step)}
				table.put(next, rec)
				model[next] = rec
				lo, hi = min(lo, next), max(hi, next)
				next++
				check(step, "send")
			case op < 90: // ack or loss: a known packet, or an unknown or pruned one
				pn := lo - 2 + protocol.PacketNumber(rng.IntN(int(hi-lo)+5))
				want, wantOK := model[pn]
				got := table.take(pn)
				if (got != nil) != wantOK || (got != nil && *got != want) {
					t.Fatalf("seed %d step %d: take(%d)=%v, map has %v (%t)", seed, step, pn, got, want, wantOK)
				}
				delete(model, pn)
				check(step, "take")
			default: // prune
				table.prune(now, age)
				for pn, rec := range model {
					if now.Sub(rec.sentTime) > age {
						delete(model, pn)
					}
				}
				check(step, "prune")
			}
		}
	}
}

// TestB3PktTableSpanFollowsRecords checks that the table does not hold memory for acknowledged packets:
// after a long run of send and ack, the table spans only the packets still in flight.
func TestB3PktTableSpanFollowsRecords(t *testing.T) {
	var table b3PktTable
	now := monotime.Now()
	const inFlight = 100
	for pn := protocol.PacketNumber(0); pn < 100_000; pn++ {
		table.put(pn, b3Pkt{sentTime: now})
		if pn >= inFlight {
			if table.take(pn-inFlight) == nil {
				t.Fatalf("take(%d) found no record", pn-inFlight)
			}
		}
	}
	if table.len() != inFlight {
		t.Fatalf("len=%d, want %d", table.len(), inFlight)
	}
	if len(table.slots) != inFlight {
		t.Fatalf("table spans %d slots, want %d", len(table.slots), inFlight)
	}
	if len(table.buf) > 8*inFlight {
		t.Fatalf("table holds %d slots of memory for %d records", len(table.buf), inFlight)
	}
}

// TestB3PktTableOrphansMatchMap replays a long run on the table and on a map: sends that skip numbers,
// jump far ahead and restart far below, acknowledgments that arrive late or for pruned packets, and orphans,
// packets that are sent and never acknowledged or lost (a lost path MTU probe has no loss callback), which
// only the prune removes. The orphans outlive the table's slack, so they leave the slots for the old map;
// lookups must not tell. The slots must stay within twice their records plus the slack.
func TestB3PktTableOrphansMatchMap(t *testing.T) {
	const (
		steps = 40_000
		age   = 6000 * time.Millisecond // an orphan outlives the slack and the window several times over
	)
	for seed := uint64(1); seed <= 6; seed++ {
		rng := rand.New(rand.NewPCG(seed, seed*104729))
		var table b3PktTable
		model := make(map[protocol.PacketNumber]b3Pkt)
		now := monotime.Now()
		next := protocol.PacketNumber(rng.IntN(5))
		var live []protocol.PacketNumber // sent, not an orphan, in send order; entries may be pruned already
		var sentEver []protocol.PacketNumber

		same := func(step int, pn protocol.PacketNumber, op string) {
			t.Helper()
			want, wantOK := model[pn]
			got := table.get(pn)
			if (got != nil) != wantOK || (got != nil && *got != want) {
				t.Fatalf("seed %d step %d after %s: get(%d)=%v, map has %v (%t)", seed, step, op, pn, got, want, wantOK)
			}
		}

		for step := 0; step < steps; step++ {
			now = now.Add(time.Millisecond)

			switch r := rng.IntN(1000); {
			case r < 10:
				next += protocol.PacketNumber(1 + rng.IntN(20)) // skipped numbers
			case r < 11:
				next += protocol.PacketNumber(10_000 + rng.IntN(50_000)) // far ahead
			case r < 12:
				next = protocol.PacketNumber(rng.IntN(100)) // another packet number space starts far below
			}
			rec := b3Pkt{size: uint64(1 + rng.IntN(1500)), sentTime: now, delivered: uint64(step)}
			if _, held := model[next]; !held && rng.IntN(100) >= 2 {
				live = append(live, next) // a number sent again keeps its first role
			}
			table.put(next, rec)
			model[next] = rec
			sentEver = append(sentEver, next)
			same(step, next, "send")
			next++

			if len(live) > 64 {
				i := 0
				if rng.IntN(10) == 0 {
					i = rng.IntN(16)
				}
				pn := live[i]
				live = slices.Delete(live, i, i+1)
				want, wantOK := model[pn]
				got := table.take(pn)
				if (got != nil) != wantOK || (got != nil && *got != want) {
					t.Fatalf("seed %d step %d: take(%d)=%v, map has %v (%t)", seed, step, pn, got, want, wantOK)
				}
				delete(model, pn)
				same(step, pn, "take")
			}
			if step%500 == 499 {
				table.prune(now, age)
				for pn, rec := range model {
					if now.Sub(rec.sentTime) > age {
						delete(model, pn)
					}
				}
			}

			if table.len() != len(model) {
				t.Fatalf("seed %d step %d: len=%d, map has %d", seed, step, table.len(), len(model))
			}
			if len(table.slots) > 2*table.count+b3PktSlack {
				t.Fatalf("seed %d step %d: slots span %d for %d records", seed, step, len(table.slots), table.count)
			}
			for range 4 {
				same(step, sentEver[rng.IntN(len(sentEver))], "probe")
				same(step, next-protocol.PacketNumber(rng.IntN(200)), "probe")
			}
			if step%250 == 0 {
				for pn := range model {
					same(step, pn, "sweep")
				}
			}
		}
	}
}

// TestB3PktTableOrphanKeepsSlotsBounded sends steadily with one orphan at the front of the table. The orphan
// must not make the slots span everything sent while it waits, and must still be found.
func TestB3PktTableOrphanKeepsSlotsBounded(t *testing.T) {
	var table b3PktTable
	now := monotime.Now()
	const (
		inFlight = 100
		sends    = 200_000
	)
	table.put(0, b3Pkt{sentTime: now, size: 7})
	for pn := protocol.PacketNumber(1); pn <= sends; pn++ {
		table.put(pn, b3Pkt{sentTime: now, size: 1})
		if pn > inFlight && table.take(pn-inFlight) == nil {
			t.Fatalf("take(%d) found no record", pn-inFlight)
		}
		if pn%1000 == 0 && len(table.buf) > 20_000 {
			t.Fatalf("after %d sends the table holds %d slots of memory for %d records", pn, len(table.buf), table.len())
		}
	}
	if table.len() != inFlight+1 {
		t.Fatalf("len=%d, want %d", table.len(), inFlight+1)
	}
	if p := table.get(0); p == nil || p.size != 7 {
		t.Fatalf("the orphan is gone: get(0)=%v", p)
	}
	if p := table.take(0); p == nil || p.size != 7 {
		t.Fatalf("take(0)=%v, want the orphan", p)
	}
	if table.take(0) != nil {
		t.Fatal("take(0) found the orphan twice")
	}
}

// TestB3PktTableEmptiedTableReleasesMemory fills the table, then prunes every record, as a stalled flow's
// prune does: the table must not keep its large backing array.
func TestB3PktTableEmptiedTableReleasesMemory(t *testing.T) {
	var table b3PktTable
	now := monotime.Now()
	for pn := protocol.PacketNumber(0); pn < 100_000; pn++ {
		table.put(pn, b3Pkt{sentTime: now})
	}
	if table.len() != 100_000 {
		t.Fatalf("len=%d, want 100000", table.len())
	}
	table.prune(now.Add(time.Minute), 10*time.Second)
	if table.len() != 0 {
		t.Fatalf("len=%d after pruning everything", table.len())
	}
	if len(table.buf) > b3PktSlack {
		t.Fatalf("the emptied table holds %d slots of memory", len(table.buf))
	}
	// and a table drained from the front shrinks as it goes
	for pn := protocol.PacketNumber(0); pn < 100_000; pn++ {
		table.put(pn, b3Pkt{sentTime: now})
	}
	for pn := protocol.PacketNumber(0); pn < 99_990; pn++ {
		table.take(pn)
	}
	if len(table.buf) > b3PktSlack+4*10 {
		t.Fatalf("a table of 10 records holds %d slots of memory", len(table.buf))
	}
}

// TestB3PktTableSteadyStateAllocatesNothing: a send and ack loop with packets in flight reuses its records
// and slides its slots, so it allocates no memory. It counts bytes, not allocations: without the slide back
// the table allocates a new array about once per 500 sends, which testing.AllocsPerRun rounds down to zero.
func TestB3PktTableSteadyStateAllocatesNothing(t *testing.T) {
	var table b3PktTable
	now := monotime.Now()
	const (
		inFlight = 512
		sends    = 100_000
	)
	pn := protocol.PacketNumber(0)
	step := func() {
		table.put(pn, b3Pkt{sentTime: now})
		if pn >= inFlight {
			table.take(pn - inFlight)
		}
		pn++
	}
	for range 50_000 {
		step()
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range sends {
		step()
	}
	runtime.ReadMemStats(&after)
	// The test binary's other goroutines may allocate a little; the array a sliding-free table allocates is
	// 16 bytes per send, 1.6 MB here.
	if got := after.TotalAlloc - before.TotalAlloc; got > sends {
		t.Fatalf("%d sends and acks allocated %d bytes, want at most 1 byte each", sends, got)
	}
}
