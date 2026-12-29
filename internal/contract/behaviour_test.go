package contract

import (
	"errors"
	"math"
	"testing"

	"github.com/pngdeity/mcp-dap-router/internal/core"
)

// TestProvedBehavioursAreReal exercises, on concrete values, the behaviours the
// Z3 theorems quantify over abstractly.
//
// Where the proof covers a whole domain, this covers the specific witnesses a
// reader would worry about: the int32 sentinels adapters actually emit, the
// extreme ids, and the cross-kind pair that the earlier per-kind-counter bug
// collapsed into one handle.
//
// This cannot substitute for the proof - it samples, and the proof does not.
// It is the check that the proof is about *this* code.
func TestProvedBehavioursAreReal(t *testing.T) {
	newServer := func(t *testing.T, tbl *core.Table) (core.ServerID, core.Epoch) {
		t.Helper()
		s, epoch, err := tbl.AllocServer()
		if err != nil {
			t.Fatalf("AllocServer: %v", err)
		}
		return s, epoch
	}

	t.Run("int32 sentinels round-trip", func(t *testing.T) {
		tbl := core.NewTable()
		s, epoch := newServer(t, tbl)
		// -1 is the sentinel adapters emit for "no thread"; the two extremes
		// bound the declared int32 domain.
		for _, dap := range []core.DAPID{-1, math.MinInt32, math.MaxInt32, 0} {
			v, err := tbl.Virtualize(s, epoch, core.KindThread, dap)
			if err != nil {
				t.Fatalf("Virtualize(%d): %v", dap, err)
			}
			got, err := tbl.Resolve(v)
			if err != nil {
				t.Fatalf("Resolve(%d): %v", v, err)
			}
			if got.DAP != dap {
				t.Errorf("round trip changed the id: sent %d, got %d", dap, got.DAP)
			}
		}
	})

	t.Run("thread 3 and frame 3 do not collide", func(t *testing.T) {
		// Regression guard for the real bug the core tests caught: with a
		// per-kind counter both of these were handed virtual id 1.
		tbl := core.NewTable()
		s, epoch := newServer(t, tbl)
		thread, err := tbl.Virtualize(s, epoch, core.KindThread, 3)
		if err != nil {
			t.Fatalf("Virtualize thread: %v", err)
		}
		frame, err := tbl.Virtualize(s, epoch, core.KindFrame, 3)
		if err != nil {
			t.Fatalf("Virtualize frame: %v", err)
		}
		if thread == frame {
			t.Fatalf("thread 3 and frame 3 share virtual id %d; the counter is not global", thread)
		}
	})

	t.Run("virtual id zero is never issued", func(t *testing.T) {
		if got := core.NewTable().NextCounter(); got == core.VirtualID(0) {
			t.Error("a fresh table would issue virtual id 0, which the proof reserves")
		}
	})

	t.Run("a retired handle is reported as stale, not as garbage", func(t *testing.T) {
		// The distinction the graveyard exists to preserve: the MCP layer has
		// to tell the client "re-fetch" rather than "give up".
		tbl := core.NewTable()
		s, epoch := newServer(t, tbl)
		v, err := tbl.Virtualize(s, epoch, core.KindVariable, 7)
		if err != nil {
			t.Fatalf("Virtualize: %v", err)
		}
		if _, err := tbl.BumpEpoch(s); err != nil {
			t.Fatalf("BumpEpoch: %v", err)
		}
		_, err = tbl.Resolve(v)
		if err == nil {
			t.Fatal("a handle from a retired epoch still resolved")
		}
		if !errorsIs(err, core.ErrStaleEpoch) {
			t.Errorf("retired handle produced the wrong error: %v (want ErrStaleEpoch)", err)
		}
	})

	t.Run("releasing one server leaves another's handles intact", func(t *testing.T) {
		// The handoff's named safety property, checked against the same
		// statement the Z3 theorem proves.
		tbl := core.NewTable()
		a, epochA := newServer(t, tbl)
		b, epochB := newServer(t, tbl)

		handleB, err := tbl.Virtualize(b, epochB, core.KindThread, 1)
		if err != nil {
			t.Fatalf("Virtualize B: %v", err)
		}
		// A deliberately uses the SAME DAP id and kind, so the only thing
		// keeping the two bindings apart is the server component.
		if _, err := tbl.Virtualize(a, epochA, core.KindThread, 1); err != nil {
			t.Fatalf("Virtualize A: %v", err)
		}
		tbl.ReleaseServer(a)

		got, err := tbl.Resolve(handleB)
		if err != nil {
			t.Fatalf("B's handle stopped resolving after A was released: %v", err)
		}
		if got.Server != b || got.DAP != 1 || got.Kind != core.KindThread {
			t.Errorf("B's handle changed meaning: %+v", got)
		}
	})

	t.Run("bump epoch advances strictly at zero live bindings", func(t *testing.T) {
		tbl := core.NewTable()
		s, e1 := newServer(t, tbl)
		e2, err := tbl.BumpEpoch(s)
		if err != nil || e2 <= e1 {
			t.Fatalf("first BumpEpoch returned %d (prev %d) err=%v", e2, e1, err)
		}
		e3, err := tbl.BumpEpoch(s)
		if err != nil || e3 <= e2 {
			t.Fatalf("second BumpEpoch returned %d (prev %d) err=%v", e3, e2, err)
		}
		if _, err := tbl.Virtualize(s, e1, core.KindThread, 1); !errorsIs(err, core.ErrStaleEpoch) {
			t.Errorf("expected ErrStaleEpoch for superseded epoch %d, got %v", e1, err)
		}
	})

	t.Run("tombstone kinds preserves unrelated kinds and servers", func(t *testing.T) {
		tbl := core.NewTable()
		a, epochA := newServer(t, tbl)
		b, epochB := newServer(t, tbl)
		threadA, _ := tbl.Virtualize(a, epochA, core.KindThread, 1)
		frameA, _ := tbl.Virtualize(a, epochA, core.KindFrame, 0)
		sourceA, _ := tbl.Virtualize(a, epochA, core.KindSource, 1)
		frameB, _ := tbl.Virtualize(b, epochB, core.KindFrame, 0)
		if err := tbl.TombstoneKinds(a, core.KindFrame); err != nil {
			t.Fatalf("TombstoneKinds: %v", err)
		}
		if _, err := tbl.Resolve(frameA); !errorsIs(err, core.ErrStaleEpoch) {
			t.Errorf("expected ErrStaleEpoch on tombstoned frame, got %v", err)
		}
		if _, err := tbl.Resolve(threadA); err != nil {
			t.Errorf("thread handle broke after frame tombstone: %v", err)
		}
		if _, err := tbl.Resolve(sourceA); err != nil {
			t.Errorf("source handle broke after frame tombstone: %v", err)
		}
		if _, err := tbl.Resolve(frameB); err != nil {
			t.Errorf("server B frame broke after server A tombstone: %v", err)
		}
		if err := tbl.TombstoneKinds(a, core.KindSource); err != nil {
			t.Fatalf("TombstoneKinds(source): %v", err)
		}
		if _, err := tbl.Resolve(sourceA); !errorsIs(err, core.ErrStaleEpoch) {
			t.Errorf("expected ErrStaleEpoch on tombstoned source, got %v", err)
		}
	})

	t.Run("source kind is disjoint from other kinds and retires on bump epoch", func(t *testing.T) {
		tbl := core.NewTable()
		s, epoch := newServer(t, tbl)
		seen := make(map[core.VirtualID]core.IDKind)
		var srcHandle core.VirtualID
		for _, k := range []core.IDKind{core.KindThread, core.KindFrame, core.KindVariable, core.KindBreakpoint, core.KindSource} {
			v, err := tbl.Virtualize(s, epoch, k, 42)
			if err != nil {
				t.Fatalf("Virtualize(%v): %v", k, err)
			}
			if prev, dup := seen[v]; dup {
				t.Fatalf("kind %v collided with %v on handle %d", k, prev, v)
			}
			seen[v] = k
			if k == core.KindSource {
				srcHandle = v
			}
		}
		if _, err := tbl.BumpEpoch(s); err != nil {
			t.Fatalf("BumpEpoch: %v", err)
		}
		if _, err := tbl.Resolve(srcHandle); !errorsIs(err, core.ErrStaleEpoch) {
			t.Errorf("expected ErrStaleEpoch for retired source handle, got %v", err)
		}
	})
}

// errorsIs is a tiny local wrapper so the imports stay obvious at the use site.
func errorsIs(err, target error) bool {
	return errors.Is(err, target)
}
