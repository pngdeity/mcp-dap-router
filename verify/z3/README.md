# Tier 2: the id-translation core (Z3)

`verify/z3/id_mapping.py` models the actual state and transitions of
`internal/core/ids.go` in Z3 and proves an inductive invariant `Inv(S)` over
the full `int32` DAP id domain, all five `IDKind`s (`thread`, `frame`, `variable`, `breakpoint`, `source`), and `1..MaxServers`.

| File            | Role                                                                                                                         |
| --------------- | ---------------------------------------------------------------------------------------------------------------------------- |
| `id_mapping.py` | Transition-system proof: 8 inductive checks, 9 derived theorems, 5 transition-mutation negative controls, and JSON emission. |
| `core.json`     | Generated. Machine-readable record of what was proved, asserted against `internal/core` by `internal/contract`.              |

Run it:

```bash
uv run --with z3-solver python verify/z3/id_mapping.py          # prove
uv run --with z3-solver python verify/z3/id_mapping.py --emit   # prove and write core.json
```

## What is proved (22/22 checks)

1. **Inductive invariants (8):** `base_case_init` plus preservation of `Inv(S)`
   under `AllocServer`, `Virtualize` (hit & fresh), `Dealloc`,
   `TombstoneKinds`, `BumpEpoch`, and `ReleaseServer`.
2. **Derived theorems (9):**
   - `injective` (derived from `Inv(S)`, not assumed)
   - `reversible` (`Resolve'(Virtualize_fresh(x)) == x`)
   - `counter_monotone` (skips 0 and all prior live/graveyard IDs)
   - `cross_kind_separated` (equal IDs in different kinds never collide)
   - `sign_safe` (negative `int32` sentinels cannot alias non-negative IDs)
   - `epoch_monotonic_and_retired` (strictly advances even at 0 live bindings and tombstones old handles)
   - `tombstone_kinds_selective` (moves matching kind to graveyard, preserves others, fresh ID on reuse)
   - `dealloc_safe` (post-state preserves every `v2 != v1`)
   - `server_isolated` (`ReleaseServer(A)` leaves all `B != A` maps and epoch identical)
3. **Negative controls (5, all SAT):** each mutates an actual transition
   (`control_kind_ignored`, `control_counter_rewinds`,
   `control_bump_epoch_scan_bug`, `control_release_unfiltered`,
   `control_no_graveyard_on_bump`) and verifies Z3 produces a concrete
   counterexample.

## What this does not prove

- **Not the Go binary directly:** `internal/contract` bridges the constants and
  concrete witness behaviors back to `internal/core`.
- **Not wire formatting:** handled by generated DAP types in `internal/protocol/dap`.
- **Not concurrency:** handled by Tier 1 (`spec/lifecycle` and `spec/boundary`).
