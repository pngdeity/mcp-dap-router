package contract

import (
	"math"
	"testing"

	"github.com/pngdeity/mcp-dap-router/internal/core"
)

// TestContractConstantsMatchCore binds the Tier 2 proof to the implementation.
//
// verify/z3/id_mapping.py proves the injectivity and reversibility obligations
// over an abstract model of core's allocator. This test is the other half of
// the argument: it asserts that the constants compiled into internal/core are
// the ones the proof used, and that every obligation the script claims was
// discharged. A proof about a model is worthless if the model has drifted from
// the code, and this is the check that it has not.
//
// If this fails after a deliberate change to ids.go, the change has
// invalidated the proof: re-run verify/z3/id_mapping.py and re-derive the
// result rather than regenerating it to match.
func TestContractConstantsMatchCore(t *testing.T) {
	d, err := Load()
	if err != nil {
		t.Fatalf("embedded contract is unusable: %v", err)
	}

	t.Run("numerical constants", func(t *testing.T) {
		if d.Constants.MaxServers != core.MaxServers {
			t.Errorf("max_servers: proof used %d, core.MaxServers is %d",
				d.Constants.MaxServers, core.MaxServers)
		}
		if d.Constants.Int32Min != math.MinInt32 || d.Constants.Int32Max != math.MaxInt32 {
			t.Errorf("int32 range: proof used [%d, %d], core.DAPID is int32 [%d, %d]",
				d.Constants.Int32Min, d.Constants.Int32Max, math.MinInt32, math.MaxInt32)
		}
		if d.Constants.KindCount != core.KindCount {
			t.Errorf("kind_count: proof used %d, core.KindCount is %d", d.Constants.KindCount, core.KindCount)
		}
		if len(d.Constants.Kinds) != core.KindCount {
			t.Errorf("kinds map len: proof has %d entries, core.KindCount is %d", len(d.Constants.Kinds), core.KindCount)
		}
		if !d.Constants.VirtualIDZeroReserved {
			t.Error("proof did not reserve virtual id 0, but core.NewTable seeds next = 1")
		}
	})

	t.Run("kind numbering", func(t *testing.T) {
		// The kind numbering is part of the identity the proof is about, so a
		// reordering of core's iota block invalidates it exactly as a changed
		// constant would.
		for kind, name := range map[core.IDKind]string{
			core.KindThread:     "thread",
			core.KindFrame:      "frame",
			core.KindVariable:   "variable",
			core.KindBreakpoint: "breakpoint",
			core.KindSource:     "source",
		} {
			want, ok := d.Constants.Kinds[name]
			if !ok {
				t.Errorf("contract does not name kind %q", name)
				continue
			}
			if got := int(kind); got != want {
				t.Errorf("kind %s: proof used %d, core value is %d", name, want, got)
			}
		}
	})

	t.Run("every obligation was discharged", func(t *testing.T) {
		if len(d.Obligations) == 0 {
			t.Fatal("contract describes no obligations; it was not produced by the proof")
		}
		required := []string{
			"injective", "reversible", "counter_monotone", "cross_kind_separated",
			"sign_safe", "epoch_monotonic_and_retired", "tombstone_kinds_selective",
			"dealloc_safe", "server_isolated",
		}
		for _, name := range required {
			if _, ok := d.Obligations[name]; !ok {
				t.Errorf("contract does not describe obligation %q", name)
			}
		}
		if len(d.Proved) == 0 {
			t.Fatal("contract records no proof results")
		}
		// `proved` holds one entry per check, theorem and negative control
		// alike. Any false entry means the script last ran with a failure.
		for name, proved := range d.Proved {
			if !proved {
				t.Errorf("contract records %q as NOT proved", name)
			}
		}
	})
}
