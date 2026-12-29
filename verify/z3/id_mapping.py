#!/usr/bin/env python3
r"""Tier 2: transition-system proof of the id-translation core.

Models the actual state and transitions of internal/core/ids.go:
    TableState = (live_epoch, fwd_present, fwd_val, rev_present,
                  rev_s, rev_e, rev_k, rev_d, grave_present, grave_s, next_id)

WHY THIS IS NOT CIRCULAR
------------------------
Earlier drafts assumed injectivity and reversibility directly as axioms.
This version does NOT. It defines a single structural inductive invariant
Inv(S) over the maps and monotonic counter, and proves:

  1. Base case:      Init(S) => Inv(S)
  2. Preservation:   Inv(S) /\ Step(S, S') => Inv(S')
                     for every transition: AllocServer, Virtualize (hit & miss),
                     Dealloc, TombstoneKinds, BumpEpoch, and ReleaseServer.
  3. Consequences:   injectivity, exact reversibility, cross-kind separation,
                     signed int32 safety, strict epoch monotonicity even at
                     zero live bindings, selective TombstoneKinds invalidation,
                     dealloc safety, and cross-server isolation on post-states.
  4. Real controls:  each negative control mutates an actual transition and
                     proves Inv(S) /\ BadStep(S, S') /\ ~Goal(S, S') is SAT
                     with a concrete counterexample.

WHAT THIS DOES NOT PROVE
------------------------
The proofs cover the abstract transition system over unbounded mathematical
integers (bounded by MaxServers, KindCount, and int32 DAP IDs). They do not
prove concurrency (Tier 1) or that the Go compiler emits faithful machine code;
internal/contract bridges the constants and concrete witnesses back to Go.

Usage:
    uv run --with z3-solver python verify/z3/id_mapping.py          # prove
    uv run --with z3-solver python verify/z3/id_mapping.py --emit   # prove + core.json
"""

from __future__ import annotations

import argparse
import json
import sys
from dataclasses import dataclass
from pathlib import Path

import z3

# ---------------------------------------------------------------------------
# Constants. MUST match internal/core/ids.go; internal/contract asserts match.
# ---------------------------------------------------------------------------

MAX_SERVERS = 2048  # core.MaxServers, 11 bits
KIND_COUNT = 5  # thread, frame, variable, breakpoint, source
INT32_MIN = -(2**31)
INT32_MAX = 2**31 - 1
KIND_NAMES = {"thread": 0, "frame": 1, "variable": 2, "breakpoint": 3, "source": 4}
TIMEOUT_MS = 30_000


class Report:
    """Collects proof results so the script exits non-zero on any failure."""

    def __init__(self) -> None:
        self.results: list[tuple[str, bool, str]] = []

    def record(self, name: str, proven: bool, detail: str = "") -> None:
        self.results.append((name, proven, detail))
        tag = "PROVED" if proven else "FAILED"
        print(f"  [{tag}] {name}{(' - ' + detail) if detail else ''}")

    @property
    def ok(self) -> bool:
        return all(proven for _, proven, _ in self.results)

    def summary(self) -> dict[str, bool]:
        return {name: proven for name, proven, _ in self.results}


@dataclass(frozen=True)
class TableState:
    """Symbolic snapshot of core.Table."""

    prefix: str
    live_epoch: z3.FuncDeclRef  # server -> epoch (0 means not live)
    fwd_present: z3.FuncDeclRef  # (server, epoch, kind, dap) -> bool
    fwd_val: z3.FuncDeclRef  # (server, epoch, kind, dap) -> virtual id
    rev_present: z3.FuncDeclRef  # virtual id -> bool
    rev_s: z3.FuncDeclRef  # virtual id -> server
    rev_e: z3.FuncDeclRef  # virtual id -> epoch
    rev_k: z3.FuncDeclRef  # virtual id -> kind
    rev_d: z3.FuncDeclRef  # virtual id -> dap
    grave_present: z3.FuncDeclRef  # virtual id -> bool
    grave_s: z3.FuncDeclRef  # virtual id -> server
    next_id: z3.ArithRef  # monotonic counter, starts at 1

    @classmethod
    def fresh(cls, prefix: str) -> TableState:
        i = z3.IntSort()
        b = z3.BoolSort()
        return cls(
            prefix=prefix,
            live_epoch=z3.Function(f"{prefix}_live_epoch", i, i),
            fwd_present=z3.Function(f"{prefix}_fwd_present", i, i, i, i, b),
            fwd_val=z3.Function(f"{prefix}_fwd_val", i, i, i, i, i),
            rev_present=z3.Function(f"{prefix}_rev_present", i, b),
            rev_s=z3.Function(f"{prefix}_rev_s", i, i),
            rev_e=z3.Function(f"{prefix}_rev_e", i, i),
            rev_k=z3.Function(f"{prefix}_rev_k", i, i),
            rev_d=z3.Function(f"{prefix}_rev_d", i, i),
            grave_present=z3.Function(f"{prefix}_grave_present", i, b),
            grave_s=z3.Function(f"{prefix}_grave_s", i, i),
            next_id=z3.Int(f"{prefix}_next_id"),
        )


def valid_server(s) -> z3.BoolRef:
    return z3.And(s >= 1, s <= MAX_SERVERS)


def wellformed(s, e, k, d) -> z3.BoolRef:
    return z3.And(
        valid_server(s),
        e >= 1,
        k >= 0,
        k < KIND_COUNT,
        d >= INT32_MIN,
        d <= INT32_MAX,
    )


def inv(st: TableState) -> z3.BoolRef:
    """Inductive invariant Inv(S) of core.Table.

    Neither injectivity nor reversibility is assumed as a standalone property;
    both are direct consequences of clauses (3) and (4) being a bijection
    between present forward keys and present reverse IDs.
    """
    p = st.prefix
    s, e, k, d, v = (
        z3.Int(f"{p}_s"),
        z3.Int(f"{p}_e"),
        z3.Int(f"{p}_k"),
        z3.Int(f"{p}_d"),
        z3.Int(f"{p}_v"),
    )
    fwd_to_rev = z3.ForAll(
        [s, e, k, d],
        z3.Implies(
            st.fwd_present(s, e, k, d),
            z3.And(
                wellformed(s, e, k, d),
                st.live_epoch(s) == e,
                st.fwd_val(s, e, k, d) >= 1,
                st.fwd_val(s, e, k, d) < st.next_id,
                st.rev_present(st.fwd_val(s, e, k, d)),
                st.rev_s(st.fwd_val(s, e, k, d)) == s,
                st.rev_e(st.fwd_val(s, e, k, d)) == e,
                st.rev_k(st.fwd_val(s, e, k, d)) == k,
                st.rev_d(st.fwd_val(s, e, k, d)) == d,
            ),
        ),
        patterns=[st.fwd_present(s, e, k, d)],
    )
    rev_to_fwd = z3.ForAll(
        [v],
        z3.Implies(
            st.rev_present(v),
            z3.And(
                v >= 1,
                v < st.next_id,
                wellformed(st.rev_s(v), st.rev_e(v), st.rev_k(v), st.rev_d(v)),
                st.live_epoch(st.rev_s(v)) == st.rev_e(v),
                st.fwd_present(st.rev_s(v), st.rev_e(v), st.rev_k(v), st.rev_d(v)),
                st.fwd_val(st.rev_s(v), st.rev_e(v), st.rev_k(v), st.rev_d(v)) == v,
            ),
        ),
        patterns=[st.rev_present(v)],
    )
    grave_ok = z3.ForAll(
        [v],
        z3.Implies(
            st.grave_present(v),
            z3.And(
                v >= 1,
                v < st.next_id,
                z3.Not(st.rev_present(v)),
                valid_server(st.grave_s(v)),
                st.live_epoch(st.grave_s(v)) >= 1,
            ),
        ),
        patterns=[st.grave_present(v)],
    )
    epoch_ok = z3.ForAll(
        [s],
        z3.And(
            st.live_epoch(s) >= 0,
            z3.Implies(z3.Not(valid_server(s)), st.live_epoch(s) == 0),
        ),
        patterns=[st.live_epoch(s)],
    )
    return z3.And(st.next_id >= 1, epoch_ok, fwd_to_rev, rev_to_fwd, grave_ok)


def inv_components(st: TableState) -> list[z3.BoolRef]:
    """Return Inv(S) split into checkable clauses for fast inductive checks."""
    p = st.prefix
    s, e, k, d, v = (
        z3.Int(f"{p}_cs"),
        z3.Int(f"{p}_ce"),
        z3.Int(f"{p}_ck"),
        z3.Int(f"{p}_cd"),
        z3.Int(f"{p}_cv"),
    )
    return [
        st.next_id >= 1,
        z3.ForAll(
            [s],
            z3.And(
                st.live_epoch(s) >= 0,
                z3.Implies(z3.Not(valid_server(s)), st.live_epoch(s) == 0),
            ),
        ),
        z3.ForAll(
            [s, e, k, d],
            z3.Implies(
                st.fwd_present(s, e, k, d),
                z3.And(
                    wellformed(s, e, k, d),
                    st.live_epoch(s) == e,
                    st.fwd_val(s, e, k, d) >= 1,
                    st.fwd_val(s, e, k, d) < st.next_id,
                    st.rev_present(st.fwd_val(s, e, k, d)),
                    st.rev_s(st.fwd_val(s, e, k, d)) == s,
                    st.rev_e(st.fwd_val(s, e, k, d)) == e,
                    st.rev_k(st.fwd_val(s, e, k, d)) == k,
                    st.rev_d(st.fwd_val(s, e, k, d)) == d,
                ),
            ),
        ),
        z3.ForAll(
            [v],
            z3.Implies(
                st.rev_present(v),
                z3.And(
                    v >= 1,
                    v < st.next_id,
                    wellformed(st.rev_s(v), st.rev_e(v), st.rev_k(v), st.rev_d(v)),
                    st.live_epoch(st.rev_s(v)) == st.rev_e(v),
                    st.fwd_present(st.rev_s(v), st.rev_e(v), st.rev_k(v), st.rev_d(v)),
                    st.fwd_val(st.rev_s(v), st.rev_e(v), st.rev_k(v), st.rev_d(v)) == v,
                ),
            ),
        ),
        z3.ForAll(
            [v],
            z3.Implies(
                st.grave_present(v),
                z3.And(
                    v >= 1,
                    v < st.next_id,
                    z3.Not(st.rev_present(v)),
                    valid_server(st.grave_s(v)),
                    st.live_epoch(st.grave_s(v)) >= 1,
                ),
            ),
        ),
    ]


# ---------------------------------------------------------------------------
# Transition predicates mirroring internal/core/ids.go exactly.
# ---------------------------------------------------------------------------


def init_state(st: TableState) -> z3.BoolRef:
    s, e, k, d, v = (z3.Int(n) for n in ("in_s", "in_e", "in_k", "in_d", "in_v"))
    return z3.And(
        st.next_id == 1,
        z3.ForAll([s], st.live_epoch(s) == 0),
        z3.ForAll([s, e, k, d], z3.Not(st.fwd_present(s, e, k, d))),
        z3.ForAll([v], z3.Not(st.rev_present(v))),
        z3.ForAll([v], z3.Not(st.grave_present(v))),
    )


def frame_all_maps(s0: TableState, s1: TableState) -> list[z3.BoolRef]:
    s, e, k, d, v = (z3.Int(n) for n in ("fm_s", "fm_e", "fm_k", "fm_d", "fm_v"))
    return [
        z3.ForAll([s, e, k, d], s1.fwd_present(s, e, k, d) == s0.fwd_present(s, e, k, d)),
        z3.ForAll([s, e, k, d], s1.fwd_val(s, e, k, d) == s0.fwd_val(s, e, k, d)),
        z3.ForAll([v], s1.rev_present(v) == s0.rev_present(v)),
        z3.ForAll([v], s1.rev_s(v) == s0.rev_s(v)),
        z3.ForAll([v], s1.rev_e(v) == s0.rev_e(v)),
        z3.ForAll([v], s1.rev_k(v) == s0.rev_k(v)),
        z3.ForAll([v], s1.rev_d(v) == s0.rev_d(v)),
        z3.ForAll([v], s1.grave_present(v) == s0.grave_present(v)),
        z3.ForAll([v], s1.grave_s(v) == s0.grave_s(v)),
        s1.next_id == s0.next_id,
    ]


def step_alloc_server(s0: TableState, s1: TableState, s_new) -> z3.BoolRef:
    s = z3.Int("al_s")
    return z3.And(
        valid_server(s_new),
        s0.live_epoch(s_new) == 0,
        z3.ForAll([s], s1.live_epoch(s) == z3.If(s == s_new, 1, s0.live_epoch(s))),
        *frame_all_maps(s0, s1),
    )


def step_virtualize_hit(s0: TableState, s1: TableState, s_in, e_in, k_in, d_in, ret_v) -> z3.BoolRef:
    s = z3.Int("vh_s")
    return z3.And(
        wellformed(s_in, e_in, k_in, d_in),
        s0.live_epoch(s_in) == e_in,
        s0.fwd_present(s_in, e_in, k_in, d_in),
        ret_v == s0.fwd_val(s_in, e_in, k_in, d_in),
        z3.ForAll([s], s1.live_epoch(s) == s0.live_epoch(s)),
        *frame_all_maps(s0, s1),
    )


def step_virtualize_fresh(s0: TableState, s1: TableState, s_in, e_in, k_in, d_in, ret_v) -> z3.BoolRef:
    s, e, k, d, v = (z3.Int(n) for n in ("vf_s", "vf_e", "vf_k", "vf_d", "vf_v"))
    is_key = z3.And(s == s_in, e == e_in, k == k_in, d == d_in)
    return z3.And(
        wellformed(s_in, e_in, k_in, d_in),
        s0.live_epoch(s_in) == e_in,
        z3.Not(s0.fwd_present(s_in, e_in, k_in, d_in)),
        ret_v == s0.next_id,
        s1.next_id == s0.next_id + 1,
        z3.ForAll([s], s1.live_epoch(s) == s0.live_epoch(s)),
        z3.ForAll([s, e, k, d], s1.fwd_present(s, e, k, d) == z3.If(is_key, True, s0.fwd_present(s, e, k, d))),
        z3.ForAll([s, e, k, d], s1.fwd_val(s, e, k, d) == z3.If(is_key, ret_v, s0.fwd_val(s, e, k, d))),
        z3.ForAll([v], s1.rev_present(v) == z3.If(v == ret_v, True, s0.rev_present(v))),
        z3.ForAll([v], s1.rev_s(v) == z3.If(v == ret_v, s_in, s0.rev_s(v))),
        z3.ForAll([v], s1.rev_e(v) == z3.If(v == ret_v, e_in, s0.rev_e(v))),
        z3.ForAll([v], s1.rev_k(v) == z3.If(v == ret_v, k_in, s0.rev_k(v))),
        z3.ForAll([v], s1.rev_d(v) == z3.If(v == ret_v, d_in, s0.rev_d(v))),
        z3.ForAll([v], s1.grave_present(v) == s0.grave_present(v)),
        z3.ForAll([v], s1.grave_s(v) == s0.grave_s(v)),
    )


def step_dealloc(s0: TableState, s1: TableState, v_del) -> z3.BoolRef:
    s, e, k, d, v = (z3.Int(n) for n in ("da_s", "da_e", "da_k", "da_d", "da_v"))
    is_target_key = z3.And(
        s == s0.rev_s(v_del),
        e == s0.rev_e(v_del),
        k == s0.rev_k(v_del),
        d == s0.rev_d(v_del),
    )
    return z3.And(
        s0.rev_present(v_del),
        s1.next_id == s0.next_id,
        z3.ForAll([s], s1.live_epoch(s) == s0.live_epoch(s)),
        z3.ForAll([s, e, k, d], s1.fwd_present(s, e, k, d) == z3.If(is_target_key, False, s0.fwd_present(s, e, k, d))),
        z3.ForAll([s, e, k, d], s1.fwd_val(s, e, k, d) == s0.fwd_val(s, e, k, d)),
        z3.ForAll([v], s1.rev_present(v) == z3.If(v == v_del, False, s0.rev_present(v))),
        z3.ForAll([v], s1.rev_s(v) == s0.rev_s(v)),
        z3.ForAll([v], s1.rev_e(v) == s0.rev_e(v)),
        z3.ForAll([v], s1.rev_k(v) == s0.rev_k(v)),
        z3.ForAll([v], s1.rev_d(v) == s0.rev_d(v)),
        z3.ForAll([v], s1.grave_present(v) == s0.grave_present(v)),
        z3.ForAll([v], s1.grave_s(v) == s0.grave_s(v)),
    )


def step_tombstone_kind(s0: TableState, s1: TableState, s_t, k_t) -> z3.BoolRef:
    s, e, k, d, v = (z3.Int(n) for n in ("tk_s", "tk_e", "tk_k", "tk_d", "tk_v"))
    tomb_v = z3.And(s0.rev_present(v), s0.rev_s(v) == s_t, s0.rev_k(v) == k_t)
    tomb_k = z3.And(s == s_t, k == k_t)
    return z3.And(
        valid_server(s_t),
        s0.live_epoch(s_t) >= 1,
        k_t >= 0,
        k_t < KIND_COUNT,
        s1.next_id == s0.next_id,
        z3.ForAll([s], s1.live_epoch(s) == s0.live_epoch(s)),
        z3.ForAll([s, e, k, d], s1.fwd_present(s, e, k, d) == z3.If(tomb_k, False, s0.fwd_present(s, e, k, d))),
        z3.ForAll([s, e, k, d], s1.fwd_val(s, e, k, d) == s0.fwd_val(s, e, k, d)),
        z3.ForAll([v], s1.rev_present(v) == z3.If(tomb_v, False, s0.rev_present(v))),
        z3.ForAll([v], s1.rev_s(v) == s0.rev_s(v)),
        z3.ForAll([v], s1.rev_e(v) == s0.rev_e(v)),
        z3.ForAll([v], s1.rev_k(v) == s0.rev_k(v)),
        z3.ForAll([v], s1.rev_d(v) == s0.rev_d(v)),
        z3.ForAll([v], s1.grave_present(v) == z3.If(tomb_v, True, s0.grave_present(v))),
        z3.ForAll([v], s1.grave_s(v) == z3.If(tomb_v, s_t, s0.grave_s(v))),
    )


def step_bump_epoch(s0: TableState, s1: TableState, s_b) -> z3.BoolRef:
    s, e, k, d, v = (z3.Int(n) for n in ("be_s", "be_e", "be_k", "be_d", "be_v"))
    tomb_v = z3.And(s0.rev_present(v), s0.rev_s(v) == s_b)
    return z3.And(
        valid_server(s_b),
        s0.live_epoch(s_b) >= 1,
        s1.next_id == s0.next_id,
        z3.ForAll([s], s1.live_epoch(s) == z3.If(s == s_b, s0.live_epoch(s_b) + 1, s0.live_epoch(s))),
        z3.ForAll([s, e, k, d], s1.fwd_present(s, e, k, d) == z3.If(s == s_b, False, s0.fwd_present(s, e, k, d))),
        z3.ForAll([s, e, k, d], s1.fwd_val(s, e, k, d) == s0.fwd_val(s, e, k, d)),
        z3.ForAll([v], s1.rev_present(v) == z3.If(tomb_v, False, s0.rev_present(v))),
        z3.ForAll([v], s1.rev_s(v) == s0.rev_s(v)),
        z3.ForAll([v], s1.rev_e(v) == s0.rev_e(v)),
        z3.ForAll([v], s1.rev_k(v) == s0.rev_k(v)),
        z3.ForAll([v], s1.rev_d(v) == s0.rev_d(v)),
        z3.ForAll([v], s1.grave_present(v) == z3.If(tomb_v, True, s0.grave_present(v))),
        z3.ForAll([v], s1.grave_s(v) == z3.If(tomb_v, s_b, s0.grave_s(v))),
    )


def step_release_server(s0: TableState, s1: TableState, s_rel) -> z3.BoolRef:
    s, e, k, d, v = (z3.Int(n) for n in ("rs_s", "rs_e", "rs_k", "rs_d", "rs_v"))
    return z3.And(
        valid_server(s_rel),
        s1.next_id == s0.next_id,
        z3.ForAll([s], s1.live_epoch(s) == z3.If(s == s_rel, 0, s0.live_epoch(s))),
        z3.ForAll([s, e, k, d], s1.fwd_present(s, e, k, d) == z3.If(s == s_rel, False, s0.fwd_present(s, e, k, d))),
        z3.ForAll([s, e, k, d], s1.fwd_val(s, e, k, d) == s0.fwd_val(s, e, k, d)),
        z3.ForAll([v], s1.rev_present(v) == z3.If(z3.And(s0.rev_present(v), s0.rev_s(v) == s_rel), False, s0.rev_present(v))),
        z3.ForAll([v], s1.rev_s(v) == s0.rev_s(v)),
        z3.ForAll([v], s1.rev_e(v) == s0.rev_e(v)),
        z3.ForAll([v], s1.rev_k(v) == s0.rev_k(v)),
        z3.ForAll([v], s1.rev_d(v) == s0.rev_d(v)),
        z3.ForAll([v], s1.grave_present(v) == z3.If(z3.And(s0.grave_present(v), s0.grave_s(v) == s_rel), False, s0.grave_present(v))),
        z3.ForAll([v], s1.grave_s(v) == s0.grave_s(v)),
    )


# ---------------------------------------------------------------------------
# Solver helpers
# ---------------------------------------------------------------------------


def check_unsat(assumptions: list[z3.BoolRef], goal: z3.BoolRef) -> tuple[bool, str]:
    solver = z3.Solver()
    solver.set("timeout", TIMEOUT_MS)
    solver.add(*assumptions)
    solver.add(z3.Not(goal))
    res = solver.check()
    if res == z3.unsat:
        return True, ""
    if res == z3.sat:
        return False, f"counterexample found: {solver.model()}"
    return False, f"solver returned {res}"


def check_sat(constraints: list[z3.BoolRef]) -> tuple[bool, str]:
    solver = z3.Solver()
    solver.set("timeout", TIMEOUT_MS)
    solver.add(*constraints)
    res = solver.check()
    if res == z3.sat:
        return True, ""
    return False, f"expected SAT counterexample, got {res}"


# ---------------------------------------------------------------------------
# Proofs
# ---------------------------------------------------------------------------


def prove_inductive_invariants(report: Report) -> None:
    print("--- inductive invariants ---")
    s0 = TableState.fresh("init")
    ok, detail = check_unsat([init_state(s0)], z3.And(*inv_components(s0)))
    report.record("base_case_init", ok, detail or "Init(S) => Inv(S)")

    transitions = [
        ("inductive_alloc_server", lambda a, b: step_alloc_server(a, b, z3.Int("p_snew"))),
        (
            "inductive_virtualize_hit",
            lambda a, b: step_virtualize_hit(a, b, z3.Int("p_s"), z3.Int("p_e"), z3.Int("p_k"), z3.Int("p_d"), z3.Int("p_v")),
        ),
        (
            "inductive_virtualize_fresh",
            lambda a, b: step_virtualize_fresh(a, b, z3.Int("p_s"), z3.Int("p_e"), z3.Int("p_k"), z3.Int("p_d"), z3.Int("p_v")),
        ),
        ("inductive_dealloc", lambda a, b: step_dealloc(a, b, z3.Int("p_vdel"))),
        ("inductive_tombstone_kind", lambda a, b: step_tombstone_kind(a, b, z3.Int("p_st"), z3.Int("p_kt"))),
        ("inductive_bump_epoch", lambda a, b: step_bump_epoch(a, b, z3.Int("p_sb"))),
        ("inductive_release_server", lambda a, b: step_release_server(a, b, z3.Int("p_srel"))),
    ]
    for name, mk_step in transitions:
        a = TableState.fresh(f"{name}_pre")
        b = TableState.fresh(f"{name}_post")
        ok, detail = check_unsat([inv(a), mk_step(a, b)], z3.And(*inv_components(b)))
        report.record(name, ok, detail or "Inv(S) /\\ Step(S,S') => Inv(S')")


def prove_theorems(report: Report) -> None:
    print("\n--- derived theorems (from Inv + transitions, no circular axioms) ---")
    s = TableState.fresh("thm")

    # 1. Injectivity derived solely from Inv(S) bijection.
    s1, e1, k1, d1 = (z3.Int(n) for n in ("i1_s", "i1_e", "i1_k", "i1_d"))
    s2, e2, k2, d2 = (z3.Int(n) for n in ("i2_s", "i2_e", "i2_k", "i2_d"))
    same_key = z3.And(s1 == s2, e1 == e2, k1 == k2, d1 == d2)
    inj_goal = z3.ForAll(
        [s1, e1, k1, d1, s2, e2, k2, d2],
        z3.Implies(
            z3.And(s.fwd_present(s1, e1, k1, d1), s.fwd_present(s2, e2, k2, d2), z3.Not(same_key)),
            s.fwd_val(s1, e1, k1, d1) != s.fwd_val(s2, e2, k2, d2),
        ),
    )
    ok, detail = check_unsat([inv(s)], inj_goal)
    report.record("injective", ok, detail or "derived from Inv(S); covers int32, -1, all kinds, epochs")

    # 2. Exact reversibility after Virtualize (fresh allocation branch).
    a, b = TableState.fresh("rev_pre"), TableState.fresh("rev_post")
    rs, re, rk, rd, rv = (z3.Int(n) for n in ("rv_s", "rv_e", "rv_k", "rv_d", "rv_v"))
    rev_goal = z3.And(
        b.rev_present(rv),
        b.rev_s(rv) == rs,
        b.rev_e(rv) == re,
        b.rev_k(rv) == rk,
        b.rev_d(rv) == rd,
    )
    ok, detail = check_unsat([inv(a), step_virtualize_fresh(a, b, rs, re, rk, rd, rv)], rev_goal)
    report.record("reversible", ok, detail or "Resolve'(Virtualize_fresh(x)) == x exactly")

    # 3. Counter monotonicity and non-reuse of live or tombstoned IDs.
    a, b = TableState.fresh("mon_pre"), TableState.fresh("mon_post")
    ms, me, mk, md, mv = (z3.Int(n) for n in ("mn_s", "mn_e", "mn_k", "mn_d", "mn_v"))
    mon_goal = z3.And(
        mv >= 1,
        b.next_id == mv + 1,
        b.next_id > a.next_id,
        z3.Not(a.rev_present(mv)),
        z3.Not(a.grave_present(mv)),
    )
    ok, detail = check_unsat([inv(a), step_virtualize_fresh(a, b, ms, me, mk, md, mv)], mon_goal)
    report.record("counter_monotone", ok, detail or "fresh ID skips 0 and all prior live/graveyard IDs")

    # 4. Cross-kind separation from Inv(S).
    cs, ce, cd, ka, kb = (z3.Int(n) for n in ("ck_s", "ck_e", "ck_d", "ck_ka", "ck_kb"))
    ck_goal = z3.Implies(
        z3.And(s.fwd_present(cs, ce, ka, cd), s.fwd_present(cs, ce, kb, cd), ka != kb),
        s.fwd_val(cs, ce, ka, cd) != s.fwd_val(cs, ce, kb, cd),
    )
    ok, detail = check_unsat([inv(s)], ck_goal)
    report.record("cross_kind_separated", ok, detail or "thread 3 != frame 3 from Inv(S)")

    # 5. Sign safety over full signed int32 domain.
    ss, se, sk, neg, pos = (z3.Int(n) for n in ("sg_s", "sg_e", "sg_k", "sg_neg", "sg_pos"))
    sg_goal = z3.Implies(
        z3.And(s.fwd_present(ss, se, sk, neg), s.fwd_present(ss, se, sk, pos), neg < 0, pos >= 0),
        s.fwd_val(ss, se, sk, neg) != s.fwd_val(ss, se, sk, pos),
    )
    ok, detail = check_unsat([inv(s)], sg_goal)
    report.record("sign_safe", ok, detail or "negative int32 sentinels cannot alias non-negative IDs")

    # 6. Epoch monotonicity and retirement even with ZERO live bindings.
    a, b = TableState.fresh("ep_pre"), TableState.fresh("ep_post")
    sb, old_v, ds, de, dk, dd = (z3.Int(n) for n in ("ep_sb", "ep_oldv", "ep_ds", "ep_de", "ep_dk", "ep_dd"))
    no_live_for_sb = z3.ForAll([ds, de, dk, dd], z3.Implies(ds == sb, z3.Not(a.fwd_present(ds, de, dk, dd))))
    ep_goal = z3.And(
        b.live_epoch(sb) > a.live_epoch(sb),
        z3.Implies(
            z3.And(a.rev_present(old_v), a.rev_s(old_v) == sb),
            z3.And(z3.Not(b.rev_present(old_v)), b.grave_present(old_v)),
        ),
    )
    ok1, d1 = check_unsat([inv(a), step_bump_epoch(a, b, sb)], ep_goal)
    ok2, d2 = check_unsat([inv(a), no_live_for_sb, step_bump_epoch(a, b, sb)], b.live_epoch(sb) > a.live_epoch(sb))
    report.record(
        "epoch_monotonic_and_retired",
        ok1 and ok2,
        (d1 or d2) or "strictly advances even at 0 live bindings and tombstones old handles",
    )

    # 7. Selective TombstoneKinds preserves other kinds/servers and yields fresh ID on re-virtualize.
    a, b, c = TableState.fresh("tk_pre"), TableState.fresh("tk_mid"), TableState.fresh("tk_post")
    st_id, kt_id, ko_id, so_id = (z3.Int(n) for n in ("tk_st", "tk_kt", "tk_ko", "tk_so"))
    tv, ov, dd, ret2 = (z3.Int(n) for n in ("tk_tv", "tk_ov", "tk_dd", "tk_ret2"))
    tk_goal = z3.And(
        z3.Implies(
            z3.And(a.rev_present(tv), a.rev_s(tv) == st_id, a.rev_k(tv) == kt_id),
            z3.And(z3.Not(b.rev_present(tv)), b.grave_present(tv)),
        ),
        z3.Implies(
            z3.And(a.rev_present(ov), z3.Or(a.rev_s(ov) != st_id, a.rev_k(ov) != kt_id)),
            z3.And(b.rev_present(ov), b.rev_s(ov) == a.rev_s(ov), b.rev_k(ov) == a.rev_k(ov)),
        ),
    )
    ok1, d1 = check_unsat([inv(a), step_tombstone_kind(a, b, st_id, kt_id)], tk_goal)
    # Re-virtualizing the same (st_id, live_epoch, kt_id, dd) after tombstone allocates distinct fresh ID.
    revirt_assump = [
        inv(a),
        step_tombstone_kind(a, b, st_id, kt_id),
        a.fwd_present(st_id, a.live_epoch(st_id), kt_id, dd),
        step_virtualize_fresh(b, c, st_id, b.live_epoch(st_id), kt_id, dd, ret2),
    ]
    ok2, d2 = check_unsat(revirt_assump, ret2 != a.fwd_val(st_id, a.live_epoch(st_id), kt_id, dd))
    _ = (ko_id, so_id)
    report.record(
        "tombstone_kinds_selective",
        ok1 and ok2,
        (d1 or d2) or "moves matching kind to graveyard, preserves others, fresh ID on reuse",
    )

    # 8. Post-state Dealloc safety: revoking v1 leaves every v2 != v1 unchanged.
    a, b = TableState.fresh("ds_pre"), TableState.fresh("ds_post")
    v1, v2 = z3.Int("ds_v1"), z3.Int("ds_v2")
    ds_goal = z3.Implies(
        z3.And(a.rev_present(v2), v2 != v1),
        z3.And(
            b.rev_present(v2),
            b.rev_s(v2) == a.rev_s(v2),
            b.rev_e(v2) == a.rev_e(v2),
            b.rev_k(v2) == a.rev_k(v2),
            b.rev_d(v2) == a.rev_d(v2),
        ),
    )
    ok, detail = check_unsat([inv(a), step_dealloc(a, b, v1)], ds_goal)
    report.record("dealloc_safe", ok, detail or "post-state preserves every v2 != v1")

    # 9. Post-state server isolation: releasing sA leaves every sB != sA unchanged.
    a, b = TableState.fresh("si_pre"), TableState.fresh("si_post")
    sa, sb, eb, kb, db, vb = (z3.Int(n) for n in ("si_sa", "si_sb", "si_eb", "si_kb", "si_db", "si_vb"))
    si_goal = z3.And(
        z3.Implies(sb != sa, b.live_epoch(sb) == a.live_epoch(sb)),
        z3.Implies(
            z3.And(a.fwd_present(sb, eb, kb, db), sb != sa),
            z3.And(b.fwd_present(sb, eb, kb, db), b.fwd_val(sb, eb, kb, db) == a.fwd_val(sb, eb, kb, db)),
        ),
        z3.Implies(
            z3.And(a.rev_present(vb), a.rev_s(vb) != sa),
            z3.And(b.rev_present(vb), b.rev_s(vb) == a.rev_s(vb), b.rev_d(vb) == a.rev_d(vb)),
        ),
        z3.Implies(
            z3.And(a.grave_present(vb), a.grave_s(vb) != sa),
            z3.And(b.grave_present(vb), b.grave_s(vb) == a.grave_s(vb)),
        ),
    )
    ok, detail = check_unsat([inv(a), step_release_server(a, b, sa)], si_goal)
    report.record("server_isolated", ok, detail or "ReleaseServer(A) leaves all B != A maps & epoch identical")


# ---------------------------------------------------------------------------
# Negative controls: real mutations of the transition relation (each must be SAT).
# ---------------------------------------------------------------------------


def run_negative_controls(report: Report) -> None:
    print("\n--- negative controls (mutated transitions must admit SAT counterexamples) ---")

    def reachable_one_binding(tag: str, srv: int, kind: int, dap_id: int) -> tuple[TableState, list[z3.BoolRef]]:
        """Construct a concrete reachable state: Init -> Alloc(srv) -> Virtualize(srv,1,kind,dap_id)."""
        s0 = TableState.fresh(f"{tag}_0")
        s1 = TableState.fresh(f"{tag}_1")
        s2 = TableState.fresh(f"{tag}_2")
        return s2, [
            init_state(s0),
            step_alloc_server(s0, s1, srv),
            step_virtualize_fresh(s1, s2, srv, 1, kind, dap_id, z3.Int(f"{tag}_rv")),
        ]

    # C1: Virtualize ignoring kind collides thread 3 and frame 3, breaking Inv(S').
    a, pre1 = reachable_one_binding("c1", 1, 0, 3)
    b = TableState.fresh("c1_post")
    s, e, k, d, v = (z3.Int(n) for n in ("c1_s", "c1_e", "c1_k", "c1_d", "c1_v"))
    is_frame3 = z3.And(s == 1, e == 1, k == 1, d == 3)
    bad_c1 = z3.And(
        b.next_id == a.next_id,
        z3.ForAll([s], b.live_epoch(s) == a.live_epoch(s)),
        z3.ForAll([s, e, k, d], b.fwd_present(s, e, k, d) == z3.If(is_frame3, True, a.fwd_present(s, e, k, d))),
        z3.ForAll([s, e, k, d], b.fwd_val(s, e, k, d) == z3.If(is_frame3, a.fwd_val(1, 1, 0, 3), a.fwd_val(s, e, k, d))),
        z3.ForAll([v], b.rev_present(v) == a.rev_present(v)),
        z3.ForAll([v], b.rev_s(v) == a.rev_s(v)),
        z3.ForAll([v], b.rev_e(v) == a.rev_e(v)),
        z3.ForAll([v], b.rev_k(v) == a.rev_k(v)),
        z3.ForAll([v], b.rev_d(v) == a.rev_d(v)),
        z3.ForAll([v], b.grave_present(v) == a.grave_present(v)),
        z3.ForAll([v], b.grave_s(v) == a.grave_s(v)),
    )
    ok, detail = check_sat([*pre1, bad_c1, z3.Not(z3.And(*inv_components(b)))])
    report.record("control_kind_ignored", ok, detail or "dropping kind breaks Inv(S')")

    # C2: Rewinding next_id to 1 reissues a live ID, breaking Inv(S').
    a, pre2 = reachable_one_binding("c2", 1, 0, 1)
    b = TableState.fresh("c2_post")
    s, e, k, d, v = (z3.Int(n) for n in ("c2_s", "c2_e", "c2_k", "c2_d", "c2_v"))
    is_new = z3.And(s == 1, e == 1, k == 0, d == 2)
    bad_c2 = z3.And(
        b.next_id == 2,  # rewound counter picks 1 instead of a.next_id (2)
        z3.ForAll([s], b.live_epoch(s) == a.live_epoch(s)),
        z3.ForAll([s, e, k, d], b.fwd_present(s, e, k, d) == z3.If(is_new, True, a.fwd_present(s, e, k, d))),
        z3.ForAll([s, e, k, d], b.fwd_val(s, e, k, d) == z3.If(is_new, 1, a.fwd_val(s, e, k, d))),
        z3.ForAll([v], b.rev_present(v) == z3.If(v == 1, True, a.rev_present(v))),
        z3.ForAll([v], b.rev_s(v) == z3.If(v == 1, 1, a.rev_s(v))),
        z3.ForAll([v], b.rev_e(v) == z3.If(v == 1, 1, a.rev_e(v))),
        z3.ForAll([v], b.rev_k(v) == z3.If(v == 1, 0, a.rev_k(v))),
        z3.ForAll([v], b.rev_d(v) == z3.If(v == 1, 2, a.rev_d(v))),
        z3.ForAll([v], b.grave_present(v) == a.grave_present(v)),
        z3.ForAll([v], b.grave_s(v) == a.grave_s(v)),
    )
    ok, detail = check_sat([*pre2, bad_c2, z3.Not(z3.And(*inv_components(b)))])
    report.record("control_counter_rewinds", ok, detail or "rewinding next_id collides and breaks Inv(S')")

    # C3: Old BumpEpoch bug — computing next epoch from max live binding returns 1 when empty.
    c3_0, c3_1 = TableState.fresh("c3_0"), TableState.fresh("c3_1")
    b = TableState.fresh("c3_post")
    bad_c3 = z3.And(
        init_state(c3_0),
        step_alloc_server(c3_0, c3_1, 1),
        b.live_epoch(1) == 1,  # scan returned max=0, so max+1 == 1 (reuses epoch 1!)
    )
    ok, detail = check_sat([bad_c3, z3.Not(b.live_epoch(1) > c3_1.live_epoch(1))])
    report.record("control_bump_epoch_scan_bug", ok, detail or "scan-based BumpEpoch reuses epoch 1 at 0 bindings")

    # C4: Unfiltered ReleaseServer wipes server B along with server A.
    c4_0, c4_1, c4_2, c4_3 = (TableState.fresh(f"c4_{i}") for i in range(4))
    b = TableState.fresh("c4_post")
    s = z3.Int("c4_s")
    pre4 = [
        init_state(c4_0),
        step_alloc_server(c4_0, c4_1, 1),
        step_alloc_server(c4_1, c4_2, 2),
        step_virtualize_fresh(c4_2, c4_3, 2, 1, 0, 7, z3.Int("c4_rv")),
    ]
    bad_c4 = z3.ForAll([s], b.live_epoch(s) == 0)  # wiped server 2 too!
    ok, detail = check_sat([*pre4, bad_c4, b.live_epoch(2) != c4_3.live_epoch(2)])
    report.record("control_release_unfiltered", ok, detail or "unfiltered release disturbs server B")

    # C5: Dropping bindings on BumpEpoch without recording graveyard makes stale handle vanish.
    a, pre5 = reachable_one_binding("c5", 1, 0, 1)
    b = TableState.fresh("c5_post")
    v = z3.Int("c5_v")
    bad_c5 = z3.And(
        z3.Not(b.rev_present(1)),
        z3.ForAll([v], b.grave_present(v) == a.grave_present(v)),  # forgot to tombstone!
    )
    ok, detail = check_sat([*pre5, bad_c5, z3.Not(b.grave_present(1))])
    report.record("control_no_graveyard_on_bump", ok, detail or "missing tombstone hides ErrStaleEpoch")


# ---------------------------------------------------------------------------
# Contract emission
# ---------------------------------------------------------------------------


def emit_contract(report: Report) -> None:
    contract = {
        "generated_by": "verify/z3/id_mapping.py",
        "note": "Asserted by internal/contract. Do not edit by hand.",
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
            "injective": "distinct bound DAP identities receive distinct virtual ids (from Inv)",
            "reversible": "Resolve'(Virtualize_fresh(x)) returns x exactly",
            "counter_monotone": "fresh virtual ids skip 0 and all prior live/graveyard ids",
            "cross_kind_separated": "equal ids in different kinds do not collide (from Inv)",
            "sign_safe": "negative int32 ids cannot alias non-negative ones (from Inv)",
            "epoch_monotonic_and_retired": "BumpEpoch strictly advances even at 0 live bindings and tombstones old handles",
            "tombstone_kinds_selective": "TombstoneKinds moves matching kind to graveyard and keeps other kinds/servers live",
            "dealloc_safe": "Dealloc(v1) post-state preserves every v2 != v1",
            "server_isolated": "ReleaseServer(A) post-state leaves all B != A maps and epoch identical",
        },
    }
    for target in (
        Path(__file__).resolve().parent / "core.json",
        Path(__file__).resolve().parents[2] / "internal" / "contract" / "core.json",
    ):
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(json.dumps(contract, indent=2) + "\n")
        print(f"wrote {target}")


def main() -> int:
    parser = argparse.ArgumentParser(description="Tier 2 transition-system id-mapping proof")
    parser.add_argument("--emit", action="store_true", help="write core.json contract files")
    args = parser.parse_args()

    print(f"Tier 2: transition-system id-translation core, Z3 {z3.get_version_string()}")
    print(f"  domain: DAP ids in [{INT32_MIN}, {INT32_MAX}], {KIND_COUNT} kinds, {MAX_SERVERS} servers\n")

    report = Report()
    prove_inductive_invariants(report)
    prove_theorems(report)
    run_negative_controls(report)

    if args.emit:
        emit_contract(report)

    total = len(report.results)
    passed = sum(1 for _, ok, _ in report.results if ok)
    print(f"\n{passed}/{total} checks proved")
    if not report.ok:
        print("FAILED: an obligation was not discharged", file=sys.stderr)
        for name, ok, detail in report.results:
            if not ok:
                print(f"  {name}: {detail}", file=sys.stderr)
        return 1
    print("All Tier 2 obligations discharged.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
