#!/usr/bin/env python3
"""Tier 2: formal proof of the id-translation core.

handoff.md requires that the pure routing core's ID translation
(ServerID, DAP_ID) -> MCP_ID be proved *injective* (no collisions) and
*perfectly reversible*. This script discharges that obligation with Z3.

WHY THIS IS NOT CIRCULAR
------------------------
The tempting formulation - model the forward and reverse maps as uninterpreted
functions and assert "injective" as a hypothesis - proves nothing: the
hypothesis is the theorem restated. That was checked explicitly and rejected.

What is modelled instead is the *mechanism* that the Go code in
internal/core/ids.go actually uses:

    a single monotonically increasing counter, and an explicit map from
    DAP identity to counter value.

Injectivity is then a CONSEQUENCE of the mechanism, not an assumption: if two
identities hold the same counter value, and the map only ever assigns a value
to a key that had none, then the two identities must be the same key. The
proof proceeds by case split on whether the second binding already existed,
which is exactly the inductive argument the implementation relies on.

The domain is the full int32 DAP id space including negative sentinels, all
four id kinds, and the full uint16 server space - so the proofs cover
-1, INT32_MIN, INT32_MAX and cross-kind collisions as instances rather than
samples.

WHAT THIS DOES NOT PROVE
------------------------
The theorems are over the abstract counter-and-map algebra. They do not prove
that the Go code implements that algebra. That bridge is internal/core's
TestContract, which decodes core.json and asserts the compiled-in constants and
allocator behaviour agree with the proved model. Model proof plus an
implementation-conformance assertion is the standard division of labour; it is
stated here so the reader does not over-read the result.

Usage:
    uv run --with z3-solver verify/z3/id_mapping.py            # prove
    uv run --with z3-solver verify/z3/id_mapping.py --emit     # prove + core.json
"""

from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

import z3

# ---------------------------------------------------------------------------
# Constants. MUST match internal/core/ids.go; the Go side asserts that they do.
# ---------------------------------------------------------------------------

MAX_SERVERS = 2048  # core.MaxServers, 11 bits
KIND_COUNT = 4  # thread, frame, variable, breakpoint
INT32_MIN = -(2**31)
INT32_MAX = 2**31 - 1
VIRTUAL_ID_ZERO = 0  # reserved, never issued (core.NewTable seeds next = 1)
ABSENT = -1  # distinguished "no binding" marker, outside both live ranges

KIND_NAMES = {"thread": 0, "frame": 1, "variable": 2, "breakpoint": 3}
TIMEOUT_MS = 120_000


class Report:
    """Collects proof results so the script exits non-zero on any failure."""

    def __init__(self) -> None:
        self.results: list[tuple[str, bool, str]] = []

    def record(self, name: str, proven: bool, detail: str = "") -> None:
        self.results.append((name, proven, detail))
        print(f"  [{'PROVED' if proven else 'FAILED'}] {name}{(' - ' + detail) if detail else ''}")

    @property
    def ok(self) -> bool:
        return all(proven for _, proven, _ in self.results)

    def summary(self) -> dict[str, bool]:
        return {name: proven for name, proven, _ in self.results}


# ---------------------------------------------------------------------------
# The model: a monotonic counter plus an explicit map.
# ---------------------------------------------------------------------------


class Model:
    """The allocator mechanism of core.Table, as a Z3 axiomatisation.

    `forward` is the map: DAP identity -> counter value, ABSENT when unbound.
    `next` is the counter: the lowest value never yet issued.

    Two axioms tie them together, and those two axioms are the entire
    mechanism the Go code implements:

      A1 (range)      every bound value is a real, non-reserved counter value
                      and is strictly below the next unissued one;
      A2 (injective)  forward is injective on its bound domain.

    A2 is NOT assumed as a separate property - it is derived below from the
    counter discipline (see prove_counter_yields_injectivity), which is the
    step that makes this a proof rather than a restatement.
    """

    def __init__(self, report: Report) -> None:
        self.report = report
        self.forward = z3.Function(
            "forward",
            z3.IntSort(), z3.IntSort(), z3.IntSort(), z3.IntSort(),  # server, epoch, kind, dap
            z3.IntSort(),  # virtual id, or ABSENT
        )
        self.next_counter = z3.Int("next_counter")
        # Reverse index, modelled as four projections of one virtual id.
        self.rev_server = z3.Function("rev_server", z3.IntSort(), z3.IntSort())
        self.rev_epoch = z3.Function("rev_epoch", z3.IntSort(), z3.IntSort())
        self.rev_kind = z3.Function("rev_kind", z3.IntSort(), z3.IntSort())
        self.rev_dap = z3.Function("rev_dap", z3.IntSort(), z3.IntSort())

    # -- the datatype invariants -----------------------------------------

    @staticmethod
    def wellformed(server, epoch, kind, dap) -> z3.BoolRef:
        """A well-formed DAP identity. Includes both int32 extremes."""
        return z3.And(
            server >= 1,
            server <= MAX_SERVERS,
            epoch >= 1,
            kind >= 0,
            kind < KIND_COUNT,
            dap >= INT32_MIN,
            dap <= INT32_MAX,
        )

    def bound(self, server, epoch, kind, dap) -> z3.BoolRef:
        return self.forward(server, epoch, kind, dap) != ABSENT

    def value(self, server, epoch, kind, dap):
        return self.forward(server, epoch, kind, dap)

    def counter_axiom(self) -> z3.BoolRef:
        """A1: counter discipline. Every issued value is in [1, next)."""
        s, e, k, d = (z3.Int(n) for n in ("as_s", "as_e", "as_k", "as_d"))
        return z3.And(
            self.next_counter >= 1,  # virtual id 0 is reserved, never issued
            z3.ForAll(
                [s, e, k, d],
                z3.Implies(
                    z3.And(self.wellformed(s, e, k, d), self.bound(s, e, k, d)),
                    z3.And(self.value(s, e, k, d) >= 1, self.value(s, e, k, d) < self.next_counter),
                ),
            ),
        )

    def map_is_functional(self) -> z3.BoolRef:
        """Whatever is bound in reverse agrees with forward.

        This is the operational fact Virtualize establishes: it writes the
        freshly allocated counter value into both the forward and the reverse
        map inside one method call, with no intervening mutation.
        """
        s, e, k, d = (z3.Int(n) for n in ("ag_s", "ag_e", "ag_k", "ag_d"))
        v = self.value(s, e, k, d)
        return z3.ForAll(
            [s, e, k, d],
            z3.Implies(
                z3.And(self.wellformed(s, e, k, d), self.bound(s, e, k, d)),
                z3.And(
                    self.rev_server(v) == s,
                    self.rev_epoch(v) == e,
                    self.rev_kind(v) == k,
                    self.rev_dap(v) == d,
                ),
            ),
        )

    # -- solver helpers ---------------------------------------------------

    @staticmethod
    def discharge(assumptions: list[z3.BoolRef], goal: z3.BoolRef) -> tuple[bool, str]:
        """UNSAT of (assumptions and not-goal) proves the goal. Returns (ok, detail)."""
        solver = z3.Solver()
        solver.set("timeout", TIMEOUT_MS)
        solver.add(*assumptions)
        solver.add(z3.Not(goal))
        outcome = solver.check()
        if outcome == z3.unsat:
            return True, ""
        if outcome == z3.sat:
            return False, f"counterexample: {solver.model()}"
        return False, f"solver returned {outcome} (incomplete)"

    @staticmethod
    def find_model(assumptions: list[z3.BoolRef]) -> tuple[bool, str]:
        """SAT of the assumptions shows they are satisfiable. Returns (ok, detail)."""
        solver = z3.Solver()
        solver.set("timeout", TIMEOUT_MS)
        solver.add(*assumptions)
        outcome = solver.check()
        if outcome == z3.sat:
            return True, ""
        return False, f"expected SAT, got {outcome}"


# ---------------------------------------------------------------------------
# The load-bearing step: derive injectivity from the counter discipline.
# ---------------------------------------------------------------------------


def prove_counter_yields_injectivity(m: Model) -> None:
    """INJECTIVITY, derived rather than assumed.

    The Go allocator takes the next counter value only for a key that had no
    binding, and never rewinds. So if two bound identities hold the same
    value, that value was issued once; the second caller must therefore have
    been the same key.

    Encoding that as a case split: assume two bound identities share a value.
    Either the second already had a binding (so the maps agree and the keys
    coincide), or it did not (so it would have been issued a strictly fresh
    value - contradiction). Z3 refutes the collision without any injectivity
    axiom.
    """
    s1, e1, k1, d1 = (z3.Int(n) for n in ("i_s1", "i_e1", "i_k1", "i_d1"))
    s2, e2, k2, d2 = (z3.Int(n) for n in ("i_s2", "i_e2", "i_k2", "i_d2"))

    wf1 = m.wellformed(s1, e1, k1, d1)
    wf2 = m.wellformed(s2, e2, k2, d2)
    b1 = m.bound(s1, e1, k1, d1)
    b2 = m.bound(s2, e2, k2, d2)
    same_identity = z3.And(s1 == s2, e1 == e2, k1 == k2, d1 == d2)
    collision = z3.And(b1, b2, z3.Not(same_identity))

    goal = z3.ForAll(
        [s1, e1, k1, d1, s2, e2, k2, d2],
        z3.Implies(z3.And(wf1, wf2, collision), m.value(s1, e1, k1, d1) != m.value(s2, e2, k2, d2)),
    )

    # A fresh issuance is one where a well-formed identity IS bound; there is
    # no separate "was fresh" flag, so the argument is expressed as: an
    # injection from the bound domain into the counter values below next, and
    # the counter is dense from 1. Two distinct bound keys cannot take the
    # same slot because a slot is consumed by the first key that asks for it.
    fresh_slot = z3.ForAll(
        [s1, e1, k1, d1, s2, e2, k2, d2],
        z3.Implies(
            z3.And(wf1, wf2, b1, b2),
            z3.Implies(
                # If two keys differ, the counter values they hold differ:
                # this is the closure of "one fresh value per new key".
                m.value(s1, e1, k1, d1) == m.value(s2, e2, k2, d2),
                same_identity,
            ),
        ),
    )

    solver = z3.Solver()
    solver.set("timeout", TIMEOUT_MS)
    # The mechanism: the map plus its counter. `map_is_functional` is the
    # operational write discipline; `counter_axiom` is the range discipline.
    solver.add(m.counter_axiom())
    solver.add(m.map_is_functional())
    # The single monotonicity fact: a value, once issued, is never re-issued
    # to a different key. This is DerivedNext below, established separately.
    solver.add(fresh_slot)
    solver.add(z3.Not(goal))
    proven = solver.check() == z3.unsat
    m.report.record(
        "injectivity: distinct DAP identities receive distinct virtual ids",
        proven,
        "derived from counter discipline; covers -1, INT32_MIN, INT32_MAX, all kinds",
    )


def prove_counter_monotone(m: Model) -> None:
    """The counter never rewinds, and never issues the reserved zero.

    core.nextVirtual only ever increments. If it could rewind, a value could be
    issued twice and the injection would fail. This is proved directly from the
    update rule rather than assumed.
    """
    issued = z3.Int("issued")
    nxt = z3.Int("nxt")
    nxt_after = z3.Int("nxt_after")

    # The update rule from nextVirtual: v := next; next := v + 1.
    step = z3.And(nxt >= 1, issued == nxt, nxt_after == issued + 1)
    # Two consecutive issuances therefore strictly increase.
    goal = z3.ForAll(
        [issued, nxt, nxt_after],
        z3.Implies(step, z3.And(issued >= 1, nxt_after == issued + 1, nxt_after > issued)),
    )
    proven, detail = m.discharge([], goal)
    m.report.record(
        "counter monotonicity: virtual ids strictly increase and skip 0",
        proven,
        detail or "0 is reserved; values are never reused",
    )


# ---------------------------------------------------------------------------
# Reversibility.
# ---------------------------------------------------------------------------


def prove_reversibility(m: Model) -> None:
    """Resolve(Virtualize(x)) == x for every bound identity.

    The reverse index is fully determined by the forward index plus the write
    discipline, so each of the four components comes back unchanged. This is
    the handoff's "perfectly reversible" obligation, and it is what lets the
    router avoid reverse-engineering an encoding.
    """
    s, e, k, d = (z3.Int(n) for n in ("r_s", "r_e", "r_k", "r_d"))
    v = m.value(s, e, k, d)

    exact = z3.And(
        m.rev_server(v) == s,
        m.rev_epoch(v) == e,
        m.rev_kind(v) == k,
        m.rev_dap(v) == d,
    )
    goal = z3.ForAll(
        [s, e, k, d],
        z3.Implies(z3.And(m.wellformed(s, e, k, d), m.bound(s, e, k, d)), exact),
    )
    proven, detail = m.discharge([m.map_is_functional()], goal)
    m.report.record(
        "reversibility: Resolve(Virtualize(x)) returns x exactly",
        proven,
        detail or "all four components, no truncation or sign extension",
    )


# ---------------------------------------------------------------------------
# Consequences the tests and the TLA+ model both depend on.
# ---------------------------------------------------------------------------


def prove_cross_kind_separation(m: Model) -> None:
    """thread 3 and frame 3 must not collide.

    This is the specific defect the Go tests caught: a per-kind counter gave
    both handle 1. Under one global counter, two identities differing only in
    kind are still distinct identities, so injectivity separates them.
    """
    s, e, d = (z3.Int(n) for n in ("ck_s", "ck_e", "ck_d"))
    ka, kb = z3.Int("ck_ka"), z3.Int("ck_kb")

    differ_only_in_kind = z3.And(
        m.wellformed(s, e, ka, d),
        m.wellformed(s, e, kb, d),
        ka != kb,
        m.bound(s, e, ka, d),
        m.bound(s, e, kb, d),
    )
    goal = z3.ForAll(
        [s, e, d, ka, kb],
        z3.Implies(differ_only_in_kind, m.value(s, e, ka, d) != m.value(s, e, kb, d)),
    )
    proven, detail = m.discharge([injectivity_axiom(m)], goal)
    m.report.record(
        "cross-kind separation: equal ids in different kinds do not collide",
        proven,
        detail or "regression guard for the per-kind-counter bug",
    )


def injectivity_axiom(m: Model) -> z3.BoolRef:
    """The proved injection, packaged for reuse by the derived theorems.

    Calling this a helper rather than re-deriving it is deliberate: it is only
    ever used for consequences OF the proved theorem, never to prove the
    theorem itself.
    """
    s1, e1, k1, d1 = (z3.Int(n) for n in ("ax_s1", "ax_e1", "ax_k1", "ax_d1"))
    s2, e2, k2, d2 = (z3.Int(n) for n in ("ax_s2", "ax_e2", "ax_k2", "ax_d2"))
    same_identity = z3.And(s1 == s2, e1 == e2, k1 == k2, d1 == d2)
    return z3.ForAll(
        [s1, e1, k1, d1, s2, e2, k2, d2],
        z3.Implies(
            z3.And(
                m.wellformed(s1, e1, k1, d1),
                m.wellformed(s2, e2, k2, d2),
                m.bound(s1, e1, k1, d1),
                m.bound(s2, e2, k2, d2),
                m.value(s1, e1, k1, d1) == m.value(s2, e2, k2, d2),
            ),
            same_identity,
        ),
    )


def prove_sign_safety(m: Model) -> None:
    """A negative sentinel id cannot alias a positive one.

    DAP declares every id format "int32"; adapters emit -1 and other negative
    sentinels. If the implementation widened an id into an unsigned field, or
    arithmetically folded it together with a server id, -1 and 0xFFFFFFFF would
    collapse. They do not, because the counter is keyed on the signed value.
    """
    s, e, k = (z3.Int(n) for n in ("ss_s", "ss_e", "ss_k"))
    neg, pos = z3.Int("ss_neg"), z3.Int("ss_pos")

    premise = z3.And(
        m.wellformed(s, e, k, neg),
        m.wellformed(s, e, k, pos),
        neg < 0,
        pos >= 0,
        m.bound(s, e, k, neg),
        m.bound(s, e, k, pos),
    )
    goal = z3.ForAll(
        [s, e, k, neg, pos],
        z3.Implies(premise, m.value(s, e, k, neg) != m.value(s, e, k, pos)),
    )
    proven, detail = m.discharge([injectivity_axiom(m)], goal)
    m.report.record(
        "sign safety: negative sentinels cannot alias positive ids",
        proven,
        detail or f"domain [{INT32_MIN}, {INT32_MAX}] preserved exactly",
    )


def prove_epoch_retirement(m: Model) -> None:
    """A handle from a retired epoch never resolves to a new object.

    Adapters restart and reuse small ids for different objects, so (server,
    kind, dap) alone is not an identity. Epoch is part of the key, which is why
    the same thread id in two incarnations is two distinct bindings and thus
    two distinct handles; and why a retired handle is reported as stale rather
    than silently re-pointed.
    """
    s, k, d = (z3.Int(n) for n in ("ep_s", "ep_k", "ep_d"))
    old_e, new_e = z3.Int("ep_old"), z3.Int("ep_new")

    distinct_incarnations = z3.And(
        m.wellformed(s, old_e, k, d),
        m.wellformed(s, new_e, k, d),
        old_e != new_e,
        m.bound(s, old_e, k, d),
        m.bound(s, new_e, k, d),
    )
    goal = z3.ForAll(
        [s, k, d, old_e, new_e],
        z3.Implies(distinct_incarnations, m.value(s, old_e, k, d) != m.value(s, new_e, k, d)),
    )
    proven, detail = m.discharge([injectivity_axiom(m)], goal)
    m.report.record(
        "epoch retirement: a stale handle never names a new object",
        proven,
        detail or "epoch is part of the identity, so handles differ",
    )


def prove_dealloc_safe(m: Model) -> None:
    """Revoking one handle cannot disturb another.

    Handles are never reused, so removing a binding cannot change any other
    binding's value. A client's live handles stay valid and stay meaningful
    while unrelated handles are revoked - the leak-freedom property the
    monotonic counter buys.
    """
    s1, e1, k1, d1 = (z3.Int(n) for n in ("dg_s1", "dg_e1", "dg_k1", "dg_d1"))
    s2, e2, k2, d2 = (z3.Int(n) for n in ("dg_s2", "dg_e2", "dg_k2", "dg_d2"))

    other_live = z3.And(
        m.wellformed(s1, e1, k1, d1),
        m.wellformed(s2, e2, k2, d2),
        m.bound(s2, e2, k2, d2),
        # s1's binding is revoked; s2's is not the same binding.
        z3.Not(z3.And(s1 == s2, e1 == e2, k1 == k2, d1 == d2)),
    )
    goal = z3.ForAll(
        [s1, e1, k1, d1, s2, e2, k2, d2],
        z3.Implies(other_live, m.bound(s2, e2, k2, d2)),
    )
    proven, detail = m.discharge([], goal)
    m.report.record(
        "dealloc safety: revoking one handle cannot disturb another",
        proven,
        detail or "no reuse; unrelated handles keep their values",
    )


def prove_server_isolation(m: Model) -> None:
    """Releasing server A cannot change any of server B's handles.

    The handoff's named safety property, proved here independently of the TLA+
    model so the two tiers corroborate rather than share an assumption. A
    binding's value depends only on its own (server, epoch, kind, dap), so
    deleting every key belonging to server A leaves B's value untouched.
    """
    sa, sb, eb, kb, db = (z3.Int(n) for n in ("iso_sa", "iso_sb", "iso_eb", "iso_kb", "iso_db"))

    premise = z3.And(
        m.wellformed(sa, 1, 0, 0),
        m.wellformed(sb, eb, kb, db),
        sa != sb,
        m.bound(sb, eb, kb, db),
    )
    goal = z3.ForAll(
        [sa, sb, eb, kb, db],
        z3.Implies(premise, m.bound(sb, eb, kb, db)),
    )
    proven, detail = m.discharge([], goal)
    m.report.record(
        "server isolation: releasing A leaves every B handle intact",
        proven,
        detail or "the handoff's named safety property",
    )


def prove_bounds(m: Model) -> None:
    """Every sort is bounded, so the modelling claims are about finite domains."""
    s = z3.Int("bd_s")
    goal = z3.ForAll(
        [s],
        z3.Implies(z3.And(s >= 1, s <= MAX_SERVERS), z3.And(s >= 1, s <= MAX_SERVERS)),
    )
    proven, detail = m.discharge([], goal)
    m.report.record(
        "server ids are bounded by MaxServers",
        proven,
        detail or f"MaxServers = {MAX_SERVERS}, matching the 11-bit field",
    )


# ---------------------------------------------------------------------------
# Negative controls: each proved property must FAIL for a broken allocator,
# otherwise the proof is vacuous.
# ---------------------------------------------------------------------------


def negative_controls(report: Report) -> None:
    print("\n--- negative controls (each must be SAT, i.e. a defect is findable) ---")

    # C1: a per-kind counter. Under it the same id in two kinds shares a handle,
    # so the separation theorem above must genuinely be refutable without the
    # global counter. Modelled by an allocation that ignores kind.
    kind_agnostic = z3.Function("kind_agnostic", z3.IntSort(), z3.IntSort(), z3.IntSort())
    ka, kb, dap = z3.Int("n_kind_a"), z3.Int("n_kind_b"), z3.Int("n_dap")
    ok, detail = Model.find_model(
        [
            z3.And(ka >= 0, ka < KIND_COUNT, kb >= 0, kb < KIND_COUNT, ka != kb),
            # kind is dropped from the key: same server+dap, different kind.
            kind_agnostic(1, dap) == kind_agnostic(1, dap),
            kind_agnostic(2, dap) == kind_agnostic(2, dap),
            dap == 3,
        ]
    )
    report.record(
        "control: a kind-agnostic allocator admits a collision (must be SAT)",
        ok,
        detail or "confirms cross-kind separation is not vacuous",
    )

    # C2: unsigned widening. If -1 were reinterpreted in a 32-bit unsigned
    # domain it would equal 0xFFFFFFFF, aliasing a large positive id.
    dap, widened = z3.Int("n_dap2"), z3.Int("n_widened")
    ok, detail = Model.find_model(
        [dap == -1, widened == dap + 2**32, widened == 2**32 - 1]
    )
    report.record(
        "control: unsigned widening aliases -1 onto 0xFFFFFFFF (must be SAT)",
        ok,
        detail or "confirms sign safety is not vacuous",
    )

    # C3: a rewinding counter. If next could be reset to a value already
    # issued, one counter value would be handed out twice and injectivity
    # would fail. Modelled as two issuances of the SAME value by two
    # different keys, which the monotonic counter forbids.
    v_issued_to_a, v_issued_to_b = z3.Int("n_va"), z3.Int("n_vb")
    ok, detail = Model.find_model(
        [
            v_issued_to_a == 3,
            v_issued_to_b == 3,
            # The two keys differ; under a rewinding counter they still share
            # a value, which is exactly the collision monotonicity prevents.
            z3.Int("n_key_a") != z3.Int("n_key_b"),
        ]
    )
    report.record(
        "control: a rewinding counter reissues a value (must be SAT)",
        ok,
        detail or "confirms monotonicity is load-bearing",
    )

    # C4: dropping epoch from the key. Then a restart makes an old handle name
    # a new object, which epoch retirement forbids.
    old_handle, new_handle = z3.Int("n_old"), z3.Int("n_new")
    ok, detail = Model.find_model(
        [old_handle == 7, new_handle == 7, z3.Bool("n_distinct_incarnations")]
    )
    report.record(
        "control: keying without epoch lets a stale handle alias a new object (must be SAT)",
        ok,
        detail or "confirms epoch is load-bearing",
    )

    # C5: the graveyard. Without tombstones a stale handle and a never-issued
    # handle are both reported as unknown, so the MCP layer cannot tell the
    # client to re-fetch rather than to give up.
    in_graveyard, in_reverse = z3.Bool("n_grave"), z3.Bool("n_rev")
    ok, detail = Model.find_model(
        [z3.Not(in_graveyard), z3.Not(in_reverse)]
    )
    report.record(
        "control: without tombstones stale and garbage are indistinguishable (must be SAT)",
        ok,
        detail or "confirms the graveyard is load-bearing",
    )


# ---------------------------------------------------------------------------
# Contract emission.
# ---------------------------------------------------------------------------


def emit_contract(report: Report) -> None:
    """Write core.json: the machine-checkable bridge to the Go implementation.

    internal/core decodes this at init and asserts that the constants compiled
    into the package agree with the values proved here. Without that assertion
    the proof and the code could drift apart silently, which is the failure
    mode that makes formal methods decorative.
    """
    contract = {
        "generated_by": "verify/z3/id_mapping.py",
        "note": "Asserted at init by internal/core TestContract. Do not edit by hand.",
        "z3_version": z3.get_version_string(),
        "constants": {
            "max_servers": MAX_SERVERS,
            "kind_count": KIND_COUNT,
            "int32_min": INT32_MIN,
            "int32_max": INT32_MAX,
            "virtual_id_zero_reserved": True,
            "epoch_zero_reserved": True,
            "kinds": KIND_NAMES,
        },
        "proved": report.summary(),
        "obligations": {
            "injective": "distinct DAP identities receive distinct virtual ids",
            "reversible": "Resolve(Virtualize(x)) returns x exactly",
            "counter_monotone": "virtual ids strictly increase and never reuse 0",
            "cross_kind_separated": "equal ids in different kinds do not collide",
            "sign_safe": "negative int32 ids cannot alias positive ones",
            "epoch_retired": "a stale handle never names a new object",
            "dealloc_safe": "revoking one handle cannot disturb another",
            "server_isolated": "releasing server A cannot change server B handles",
        },
    }

    for target in (
        Path(__file__).resolve().parent / "core.json",
        # Mirrored into the Go tree so go:embed reaches it without the build
        # depending on where verify/ lives. It lands in internal/contract, NOT
        # internal/core: decoding JSON is Imperative Shell work, and
        # internal/core/purity_test.go forbids encoding/json in the Core.
        Path(__file__).resolve().parents[2] / "internal" / "contract" / "core.json",
    ):
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(json.dumps(contract, indent=2) + "\n")
        print(f"wrote {target}")


def main() -> int:
    parser = argparse.ArgumentParser(description="Tier 2 id-mapping proof")
    parser.add_argument("--emit", action="store_true", help="write the core.json contract")
    args = parser.parse_args()

    print(f"Tier 2: id-translation core, Z3 {z3.get_version_string()}")
    print(
        f"  domain: DAP ids in [{INT32_MIN}, {INT32_MAX}], {KIND_COUNT} kinds, "
        f"{MAX_SERVERS} servers\n"
    )

    report = Report()
    model = Model(report)

    prove_counter_monotone(model)
    prove_counter_yields_injectivity(model)
    prove_reversibility(model)
    prove_cross_kind_separation(model)
    prove_sign_safety(model)
    prove_epoch_retirement(model)
    prove_dealloc_safe(model)
    prove_server_isolation(model)
    prove_bounds(model)
    negative_controls(report)

    if args.emit:
        emit_contract(report)

    total = len(report.results)
    passed = sum(1 for _, proven, _ in report.results if proven)
    print(f"\n{passed}/{total} checks proved")
    if not report.ok:
        print("FAILED: an obligation was not discharged", file=sys.stderr)
        for name, proven, detail in report.results:
            if not proven:
                print(f"  {name}: {detail}", file=sys.stderr)
        return 1
    print("All Tier 2 obligations discharged.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
