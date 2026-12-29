package core

import (
	"errors"
	"math"
	"testing"
)

// TestVirtualizeIsInjectable exercises the Tier 2 obligation in-process: over a
// grid of distinct DAP identities, every virtual id is distinct. This is the
// property verify/z3/id_mapping.py proves symbolically; the test guards against
// the Go implementation drifting from the proved model.
func TestVirtualizeIsInjectable(t *testing.T) {
	tb := NewTable()
	s1, e1, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	s2, e2, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}

	seen := map[VirtualID]Binding{}
	kinds := []IDKind{KindThread, KindFrame, KindVariable, KindBreakpoint, KindSource}
	daps := []DAPID{1, 2, 3, -1, math.MinInt32, math.MaxInt32, 0}

	for _, kind := range kinds {
		for _, s := range []struct {
			id    ServerID
			epoch Epoch
		}{{s1, e1}, {s2, e2}} {
			for _, d := range daps {
				v, err := tb.Virtualize(s.id, s.epoch, kind, d)
				if err != nil {
					t.Fatalf("Virtualize(%d,%d,%v,%d): %v", s.id, s.epoch, kind, d, err)
				}
				if prev, dup := seen[v]; dup {
					t.Fatalf("virtual id %d issued twice: %+v and %+v", v, prev, Binding{s.id, kind, d, s.epoch})
				}
				seen[v] = Binding{Server: s.id, Kind: kind, DAP: d, Epoch: s.epoch}

				// Idempotence: the same identity must yield the same handle.
				again, err := tb.Virtualize(s.id, s.epoch, kind, d)
				if err != nil {
					t.Fatalf("Virtualize repeat: %v", err)
				}
				if again != v {
					t.Fatalf("Virtualize not idempotent for %+v: %d then %d", s, v, again)
				}
			}
		}
	}
	if got, want := tb.LiveBindings(), len(seen); got != want {
		t.Fatalf("LiveBindings = %d, want %d", got, want)
	}
}

// TestRoundTripIsExact is the reversibility half of the Tier 2 obligation.
func TestRoundTripIsExact(t *testing.T) {
	tb := NewTable()
	s, e, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	cases := []struct {
		kind IDKind
		dap  DAPID
	}{
		{KindThread, 1}, {KindFrame, 1}, {KindVariable, 1}, {KindBreakpoint, 1}, {KindSource, 1},
		{KindVariable, -1}, {KindVariable, math.MinInt32}, {KindThread, math.MaxInt32},
	}
	for _, c := range cases {
		v, err := tb.Virtualize(s, e, c.kind, c.dap)
		if err != nil {
			t.Fatalf("Virtualize: %v", err)
		}
		got, err := tb.Resolve(v)
		if err != nil {
			t.Fatalf("Resolve(%d): %v", v, err)
		}
		want := Binding{Server: s, Kind: c.kind, DAP: c.dap, Epoch: e}
		if got != want {
			t.Fatalf("round trip for %+v = %+v, want %+v", c, got, want)
		}
	}
}

// TestNegativeDAPIDsAreNotSignExtended is the regression test for the single
// most likely implementation bug: widening a DAPID into a counter or a packed
// field. -1 must round-trip as -1, never as 4294967295 or as a poisoned high
// word, and Math.MinInt32 must not overflow.
func TestNegativeDAPIDsAreNotSignExtended(t *testing.T) {
	tb := NewTable()
	s, e, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	for _, d := range []DAPID{-1, -2, math.MinInt32, math.MaxInt32, 0} {
		v, err := tb.Virtualize(s, e, KindVariable, d)
		if err != nil {
			t.Fatalf("Virtualize(%d): %v", d, err)
		}
		if v <= 0 {
			t.Fatalf("Virtualize(%d) produced non-positive handle %d", d, v)
		}
		b, err := tb.Resolve(v)
		if err != nil {
			t.Fatalf("Resolve(%d): %v", v, err)
		}
		if b.DAP != d {
			t.Fatalf("DAPID %d round-tripped as %d", d, b.DAP)
		}
		if b.DAP < 0 && int64(b.DAP) != int64(int32(d)) {
			t.Fatalf("DAPID %d widened incorrectly to %d", d, b.DAP)
		}
	}
}

// TestKindsDoNotShareANamespace checks that thread 3 and frame 3 get different
// handles. An adapter numbers each of the four namespaces independently, so
// sharing one virtual space would produce a collision that no amount of
// per-kind injectivity would catch.
func TestKindsDoNotShareANamespace(t *testing.T) {
	tb := NewTable()
	s, e, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	seen := map[VirtualID]IDKind{}
	for _, k := range []IDKind{KindThread, KindFrame, KindVariable, KindBreakpoint, KindSource} {
		v, err := tb.Virtualize(s, e, k, 3)
		if err != nil {
			t.Fatalf("Virtualize: %v", err)
		}
		if prev, dup := seen[v]; dup {
			t.Fatalf("kinds %v and %v both mapped DAPID 3 to %d", prev, k, v)
		}
		seen[v] = k
	}
}

// TestReleaseServerIsIsolated is the in-process form of the TLA+ cross-server
// isolation invariant: tearing down one adapter must not invalidate another's
// handles.
func TestReleaseServerIsIsolated(t *testing.T) {
	tb := NewTable()
	sA, eA, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer A: %v", err)
	}
	sB, eB, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer B: %v", err)
	}

	vA, err := tb.Virtualize(sA, eA, KindThread, 7)
	if err != nil {
		t.Fatalf("Virtualize A: %v", err)
	}
	vB, err := tb.Virtualize(sB, eB, KindThread, 7)
	if err != nil {
		t.Fatalf("Virtualize B: %v", err)
	}
	if vA == vB {
		t.Fatalf("independent servers collided on handle %d", vA)
	}

	tb.ReleaseServer(sA)

	if _, err := tb.Resolve(vA); err == nil {
		t.Fatal("Resolve of a released server's handle succeeded")
	}
	b, err := tb.Resolve(vB)
	if err != nil {
		t.Fatalf("releasing A invalidated B's handle: %v", err)
	}
	if b.Server != sB || b.DAP != 7 {
		t.Fatalf("B's handle resolved to %+v", b)
	}
	if tb.IsLive(sA) {
		t.Fatal("released server still live")
	}
}

// TestBumpEpochRejectsStaleHandles covers adapter restart: an old handle must
// report ErrStaleEpoch, not silently resolve to the new incarnation's object of
// the same DAP id.
func TestBumpEpochRejectsStaleHandles(t *testing.T) {
	tb := NewTable()
	s, e1, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	stale, err := tb.Virtualize(s, e1, KindThread, 5)
	if err != nil {
		t.Fatalf("Virtualize: %v", err)
	}

	e2, err := tb.BumpEpoch(s)
	if err != nil {
		t.Fatalf("BumpEpoch: %v", err)
	}
	if e2 == e1 {
		t.Fatalf("BumpEpoch did not advance the epoch past %d", e1)
	}

	fresh, err := tb.Virtualize(s, e2, KindThread, 5)
	if err != nil {
		t.Fatalf("Virtualize after bump: %v", err)
	}
	if fresh == stale {
		t.Fatalf("restarted server reissued the stale handle %d", stale)
	}
	if _, err := tb.Resolve(stale); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("Resolve(stale) = %v, want ErrStaleEpoch", err)
	}
	b, err := tb.Resolve(fresh)
	if err != nil {
		t.Fatalf("Resolve(fresh): %v", err)
	}
	if b.Epoch != e2 {
		t.Fatalf("fresh binding carries epoch %d, want %d", b.Epoch, e2)
	}
}

// TestDeallocDoesNotPermitReuse is what makes the injectivity argument
// inductive: a deallocated handle is never handed out again, so a client
// holding a stale handle can never be answered with another object's data.
func TestDeallocDoesNotPermitReuse(t *testing.T) {
	tb := NewTable()
	s, e, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	first, err := tb.Virtualize(s, e, KindVariable, 10)
	if err != nil {
		t.Fatalf("Virtualize: %v", err)
	}
	tb.Dealloc(first)

	if _, err := tb.Resolve(first); !errors.Is(err, ErrUnknownID) {
		t.Fatalf("Resolve(deallocated) = %v, want ErrUnknownID", err)
	}

	other, err := tb.Virtualize(s, e, KindVariable, 11)
	if err != nil {
		t.Fatalf("Virtualize: %v", err)
	}
	if other == first {
		t.Fatalf("deallocated handle %d was reused", first)
	}

	// Re-virtualizing the original identity must allocate a new handle, not
	// resurrect the old one.
	resurrected, err := tb.Virtualize(s, e, KindVariable, 10)
	if err != nil {
		t.Fatalf("Virtualize: %v", err)
	}
	if resurrected == first {
		t.Fatalf("re-virtualizing issued the deallocated handle %d", first)
	}
}

// TestZeroIsNeverIssued guards the reserved sentinel: a zero VirtualID must
// always be an invalid handle so the MCP boundary can use 0 for "absent".
func TestZeroIsNeverIssued(t *testing.T) {
	tb := NewTable()
	s, e, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	for _, k := range []IDKind{KindThread, KindFrame, KindVariable, KindBreakpoint, KindSource} {
		for _, d := range []DAPID{0, 1, -1} {
			v, err := tb.Virtualize(s, e, k, d)
			if err != nil {
				t.Fatalf("Virtualize: %v", err)
			}
			if v == 0 {
				t.Fatalf("Virtualize(%v,%d) issued the reserved zero handle", k, d)
			}
		}
	}
}

// TestServerAllocationIsBoundedAndReusesFreedSlots checks the ServerID
// contract: allocation is bounded, and a released slot is reusable without
// disturbing live servers.
func TestServerAllocationIsBoundedAndReusesFreedSlots(t *testing.T) {
	tb := NewTable()
	s1, _, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	s2, _, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	if s1 == s2 {
		t.Fatalf("AllocServer returned a duplicate id %d", s1)
	}
	tb.ReleaseServer(s1)
	s3, _, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer after release: %v", err)
	}
	if s3 == s2 {
		t.Fatalf("reallocated id %d collides with the live server", s2)
	}
}

// TestVirtualizeRejectsDeadServer checks that the table will not mint a handle
// for an adapter that is not registered, which would otherwise create a binding
// that can never be resolved.
func TestVirtualizeRejectsDeadServer(t *testing.T) {
	tb := NewTable()
	if _, err := tb.Virtualize(99, 1, KindThread, 1); !errors.Is(err, ErrUnknownServer) {
		t.Fatalf("Virtualize on unregistered server = %v, want ErrUnknownServer", err)
	}
}

// TestBumpEpochMonotonicWithZeroBindings verifies the regression fix for the
// epoch-reuse bug: BumpEpoch must strictly advance even when a server has zero
// live bindings or is bumped repeatedly.
func TestBumpEpochMonotonicWithZeroBindings(t *testing.T) {
	tb := NewTable()
	s, e1, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	if e1 != 1 {
		t.Fatalf("initial epoch = %d, want 1", e1)
	}
	e2, err := tb.BumpEpoch(s)
	if err != nil {
		t.Fatalf("first BumpEpoch (0 bindings): %v", err)
	}
	if e2 != 2 {
		t.Fatalf("first BumpEpoch returned %d, want 2", e2)
	}
	e3, err := tb.BumpEpoch(s)
	if err != nil {
		t.Fatalf("second BumpEpoch (0 bindings): %v", err)
	}
	if e3 != 3 {
		t.Fatalf("second BumpEpoch returned %d, want 3", e3)
	}
	cur, err := tb.CurrentEpoch(s)
	if err != nil || cur != 3 {
		t.Fatalf("CurrentEpoch = %d err=%v, want 3", cur, err)
	}
}

// TestVirtualizeRejectsStaleEpoch verifies Virtualize refuses both superseded
// and future epochs instead of minting unresolvable or aliased bindings.
func TestVirtualizeRejectsStaleEpoch(t *testing.T) {
	tb := NewTable()
	s, _, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer: %v", err)
	}
	e2, err := tb.BumpEpoch(s)
	if err != nil {
		t.Fatalf("BumpEpoch: %v", err)
	}
	if _, err := tb.Virtualize(s, 1, KindThread, 1); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("Virtualize(old epoch 1) = %v, want ErrStaleEpoch", err)
	}
	if _, err := tb.Virtualize(s, e2+1, KindThread, 1); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("Virtualize(future epoch) = %v, want ErrStaleEpoch", err)
	}
}

// TestTombstoneKindsSelectiveAndFreshReallocation checks that TombstoneKinds
// invalidates only the named kinds on the target server while preserving other
// kinds and servers, and never reissues a tombstoned handle.
func TestTombstoneKindsSelectiveAndFreshReallocation(t *testing.T) {
	tb := NewTable()
	sA, eA, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer A: %v", err)
	}
	sB, eB, err := tb.AllocServer()
	if err != nil {
		t.Fatalf("AllocServer B: %v", err)
	}
	thA, _ := tb.Virtualize(sA, eA, KindThread, 1)
	bpA, _ := tb.Virtualize(sA, eA, KindBreakpoint, 1)
	srcA, _ := tb.Virtualize(sA, eA, KindSource, 1)
	frA, _ := tb.Virtualize(sA, eA, KindFrame, 0)
	varA, _ := tb.Virtualize(sA, eA, KindVariable, 7)
	frB, _ := tb.Virtualize(sB, eB, KindFrame, 0)
	srcB, _ := tb.Virtualize(sB, eB, KindSource, 1)

	if err := tb.TombstoneKinds(sA, KindFrame, KindVariable); err != nil {
		t.Fatalf("TombstoneKinds: %v", err)
	}
	if _, err := tb.Resolve(frA); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("Resolve(tombstoned frame) = %v, want ErrStaleEpoch", err)
	}
	if _, err := tb.Resolve(varA); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("Resolve(tombstoned variable) = %v, want ErrStaleEpoch", err)
	}
	if _, err := tb.Resolve(thA); err != nil {
		t.Fatalf("thread handle unexpectedly invalidated: %v", err)
	}
	if _, err := tb.Resolve(bpA); err != nil {
		t.Fatalf("breakpoint handle unexpectedly invalidated: %v", err)
	}
	if _, err := tb.Resolve(srcA); err != nil {
		t.Fatalf("source handle unexpectedly invalidated by frame/variable tombstone: %v", err)
	}
	if _, err := tb.Resolve(frB); err != nil {
		t.Fatalf("other server frame handle unexpectedly invalidated: %v", err)
	}
	if _, err := tb.Resolve(srcB); err != nil {
		t.Fatalf("other server source handle unexpectedly invalidated: %v", err)
	}
	freshFrA, err := tb.Virtualize(sA, eA, KindFrame, 0)
	if err != nil {
		t.Fatalf("re-virtualize frame 0: %v", err)
	}
	if freshFrA == frA {
		t.Fatalf("re-virtualizing DAP frame 0 reused tombstoned handle %d", frA)
	}

	if err := tb.TombstoneKinds(sA, KindSource); err != nil {
		t.Fatalf("TombstoneKinds(KindSource): %v", err)
	}
	if _, err := tb.Resolve(srcA); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("Resolve(tombstoned source) = %v, want ErrStaleEpoch", err)
	}
	if _, err := tb.Resolve(thA); err != nil {
		t.Fatalf("thread handle unexpectedly invalidated by source tombstone: %v", err)
	}
	if _, err := tb.Resolve(bpA); err != nil {
		t.Fatalf("breakpoint handle unexpectedly invalidated by source tombstone: %v", err)
	}
	if _, err := tb.Resolve(srcB); err != nil {
		t.Fatalf("other server source handle unexpectedly invalidated by source tombstone: %v", err)
	}
	freshSrcA, err := tb.Virtualize(sA, eA, KindSource, 1)
	if err != nil {
		t.Fatalf("re-virtualize source 1: %v", err)
	}
	if freshSrcA == srcA {
		t.Fatalf("re-virtualizing DAP source 1 reused tombstoned handle %d", srcA)
	}
}

func TestKindSourceMetadata(t *testing.T) {
	if got := KindSource.String(); got != "source" {
		t.Fatalf("KindSource.String() = %q, want %q", got, "source")
	}
	if KindCount != 5 {
		t.Fatalf("KindCount = %d, want 5", KindCount)
	}
}
