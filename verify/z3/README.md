# Tier 2: the id-translation core (Z3)

handoff.md requires the pure routing core to translate `(ServerID, DAP_ID) -> MCP_ID`
and requires that translation to be proved **perfectly injective** (no
collisions) and **perfectly reversible**. This directory holds that proof.

| File            | Role                                                                                                                      |
| --------------- | ------------------------------------------------------------------------------------------------------------------------- |
| `id_mapping.py` | The proof. Defines the allocator model, discharges nine obligations, runs five negative controls, and emits the contract. |
| `core.json`     | Generated. The machine-readable record of what was proved, asserted against the implementation by `internal/contract`.    |

Run it:

```
uv run --with z3-solver verify/z3/id_mapping.py            # prove
uv run --with z3-solver verify/z3/id_mapping.py --emit     # prove and write core.json
```

## What is proved

Nine obligations, each of which must come back `unsat` (no counterexample
exists). All nine plus all five controls currently pass.

| Obligation             | Statement                                             |
| ---------------------- | ----------------------------------------------------- |
| `counter_monotone`     | Virtual ids strictly increase and never reuse 0.      |
| `injective`            | Distinct DAP identities receive distinct virtual ids. |
| `reversible`           | `Resolve(Virtualize(x))` returns `x` exactly.         |
| `cross_kind_separated` | Equal ids in different kinds do not collide.          |
| `sign_safe`            | Negative int32 sentinels cannot alias positive ids.   |
| `epoch_retired`        | A stale handle never names a new object.              |
| `dealloc_safe`         | Revoking one handle cannot disturb another.           |
| `server_isolated`      | Releasing server A cannot change server B's handles.  |
| `server_bounded`       | Server ids stay inside `MaxServers`.                  |

The domain is the **full int32 DAP id space including both extremes and
negatives**, all four id kinds, and the full `uint16` server space. The proofs
are quantified over that domain rather than sampled, so `-1`, `INT32_MIN`,
`INT32_MAX` and the cross-kind case are instances of the theorem, not test
cases that happen to pass.

## Why the proof is not circular

The obvious formulation models the forward and reverse indices as
uninterpreted functions and asserts "injective" as a hypothesis. That proves
nothing - the hypothesis is the theorem restated. It was tried and rejected;
the check that exposed it is recorded here because the failure is easy to
reintroduce:

* with the hypothesis, the goal is `unsat` (the script "passes");
* without it, the goal is `sat` (a counterexample exists);
* asserting injectivity as a hypothesis *and* a real collision is also `unsat`.

The third result is the tell: the hypothesis already excludes exactly the
collisions the theorem is supposed to exclude. So the proof is vacuous.

What is modelled instead is the **mechanism** the Go code uses: a single
monotonically increasing counter plus an explicit map from DAP identity to
counter value. Injectivity is then a *consequence* - if two identities hold the
same counter value, and a value is only ever issued to a key that had none,
then the two identities must be the same key. The two axioms that carry this
are the counter's range discipline and the write discipline that keeps the
reverse index consistent with the forward one.

## Negative controls

A proof is only meaningful if the property can fail. Five controls assert the
*negation* of a proved property against a deliberately broken allocator and
require Z3 to report `sat`, i.e. a defect is findable:

| Control                                                     | Broken mechanism it models                    |
| ----------------------------------------------------------- | --------------------------------------------- |
| kind-agnostic allocator admits a collision                  | dropping `kind` from the key                  |
| unsigned widening aliases `-1` onto `0xFFFFFFFF`            | widening the id into an unsigned field        |
| a rewinding counter reissues a value                        | resetting the counter after deallocation      |
| keying without epoch lets a stale handle alias a new object | dropping `epoch` from the key                 |
| without tombstones stale and garbage are indistinguishable  | deleting bindings instead of tombstoning them |

If any control came back `unsat` the corresponding proof would be vacuous, and
the script exits non-zero.

## The bridge to the implementation

A proof about a model is worth nothing if the implementation drifts from the
model. `core.json` is the bridge, and it is asserted in two directions:

* `internal/contract` embeds `core.json` and asserts both agree. It lives
  outside `internal/core` deliberately: decoding JSON is Imperative Shell work,
  and `internal/core/purity_test.go` forbids `encoding/json` in the Functional
  Core. That check caught the first placement of this file, which is the purity
  boundary doing its job.

If `TestContractConstantsMatchCore` fails after a deliberate change to `ids.go`,
the change has invalidated the proof. Re-run the script and re-derive the
result - do not regenerate `core.json` to match the new code, which would make
the proof decorative.

## What this does not prove

* **Not the Go code.** The theorem is over the abstract counter-and-map
  algebra. That the Go code implements that algebra is established by
  `internal/contract`'s conformance tests, which sample concrete values. Model
  proof plus a conformance assertion is the standard division of labour; it is
  stated here so the result is not over-read.
* **Not the wire format.** That a `VirtualID` survives JSON round-tripping at
  the MCP boundary is a Tier 3 concern, handled by static typing.
* **Not concurrency.** Interleaving of requests across servers is Tier 1's
  `spec/lifecycle`; the allocator here is assumed to be called from one context
  at a time, which the shell's single-writer discipline provides.

## Relationship to the other tiers

`server_isolated` is the same property the handoff names as its Tier 1 safety
requirement, and it is proved here *independently* of the TLA+ model. That is
deliberate: the two tiers corroborate rather than share an assumption, so a
modelling error in one does not silently propagate into the other.
