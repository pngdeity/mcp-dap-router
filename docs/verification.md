# Verification

Everything is driven by one program:

```
go run ./tools/verify
```

It runs each check the project has and exits non-zero if any fails. Output
looks like:

```
=== Tier 0 ===
  PASS  go-build                   the module compiles
  PASS  go-test                    unit tests pass, including the Functional Core purity boundary and the Tier 2 contract conformance

=== Tier 1 ===
  SKIP  lifecycle-clean            lifecycle model checks clean under the full invariant set
          reason: the model is under active revision: ...
  PASS  custody-clean              boundary custody model checks clean
          6081 states generated
  PASS  custody-defect-reachable   the custody defect is reachable (non-vacuity witness for the next control)
          138 states generated
  PASS  custody-orphan-reachable   the orphan state is reachable (positive control)
          2 states generated
  PASS  custody-fix-holds          the stated fix makes the defect unreachable
          35 states generated

=== Tier 2 ===
  PASS  z3-id-mapping              injectivity, reversibility and the supporting obligations are discharged
  PASS  contract-conformance       the proved constants and behaviours match internal/core

=== Summary ===
  8 passed, 0 failed, 1 skipped
```

`SKIP` means the check was not run and is not counted as a pass. All 12 checks
currently run and pass with 0 skips when `bin/tla2tools.jar`, `bin/apalache/`,
and `uv` are present.

## Running the tiers individually

The driver is Go, so there is nothing to install: `go run` builds and runs it.
Each check is also runnable by hand with the commands below, which is what to
reach for when a check fails and `-v` is not enough.

**Filtering**

```
go run ./tools/verify -list           # list checks without running them
go run ./tools/verify -tier 2         # only Tier 2
go run ./tools/verify -name z3-id-mapping
go run ./tools/verify -v              # stream tool output
```

A partial run reports skipped checks as `SKIP` rather than omitting them, so a
filtered run is never mistaken for a full one. If a filter selects nothing
runnable the driver exits 2, since "no evidence" is not "verified".

**Tier 0**

```
go build ./...
go test ./...
```

**Tier 1** — TLC over the models in `spec/lifecycle` and `spec/boundary`. Each
run needs a `-config` pointing at a `.cfg` in the same directory, and the
`JDK_JAVA_OPTIONS` override below is mandatory on this host:

```
export JDK_JAVA_OPTIONS="-Djava.util.prefs.userRoot=${HOME}/.config/java"
java -cp bin/tla2tools.jar tlc2.TLC -config spec/boundary/BoundaryCustody.cfg \
    -workers 4 -nowarning spec/boundary/BoundaryCustody.tla
```

The override exists because the inherited value on this host sets
`-XX:+UseG1GC`, which conflicts with TLC's own `-XX:+UseParallelGC` request; the
JVM aborts with "Multiple garbage collectors selected" rather than running.

Note the absence of `-cleanup`. TLC deletes the state directory at the *start*
of a run under that flag, so overlapping runs of the same model destroy each
other's state and die with "TLC threw an unexpected exception" — a failure that
looks exactly like a broken model. The driver deletes state directories once up
front instead. If you invoke TLC by hand, do the same: `rm -rf
spec/*/states` afterwards.

Parse a model without checking it:

```
java -cp bin/tla2tools.jar tla2sany.SANY spec/lifecycle/DapLifecycle.tla
```

**Tier 2**

```
uv run --with z3-solver python verify/z3/id_mapping.py           # prove
uv run --with z3-solver python verify/z3/id_mapping.py --emit    # prove and rewrite core.json
```

`--emit` is what regenerates `core.json` in both `verify/z3/` and
`internal/contract/`. See `verify/z3/README.md` for the proof's method, its
domain, and the circularity check that shaped it.

## The negative-control discipline

A proof or model check is only worth the counterexample it would have found.
Every invariant in this project is therefore paired with a control that asserts
the *negation* of the property against a deliberately broken model, and requires
the tool to report a violation.

Tier 2 has five transition-mutation controls (`control_kind_ignored`,
`control_counter_rewinds`, `control_bump_epoch_scan_bug`,
`control_release_unfiltered`, `control_no_graveyard_on_bump`). If a control
ever stops finding its counterexample, the corresponding proof has become
vacuous and the run fails.

Tier 1 has matching controls for both models (`lifecycle-orphan-control`,
`custody-defect-reachable`, `custody-orphan-reachable`) alongside the fixed
and concurrent custody checks (`custody-fix-holds`, `custody-concurrent-holds`)
and the Apalache symbolic check (`lifecycle-apalache`).

## What each tier does not prove

Stating these is part of the contract, not an afterthought.

* **Tier 1 does not prove the Go code.** It proves properties of a model. The
  model's relationship to `internal/shell` is still to be established.
* **Tier 1 liveness is bounded.** Unbounded-fairness claims such as "every
  `evaluate` eventually gets a response even if the adapter hangs" are only
  meaningful with a fairness assumption the model states explicitly. Where a
  property is checked under an assumption, the assumption is named in the
  model.
* **Tier 2 does not prove the implementation.** The Z3 theorem is over an
  abstract counter-and-map algebra. That `internal/core/ids.go` implements that
  algebra is established by `internal/contract`'s conformance tests, which
  sample. Model proof plus a conformance assertion is the standard division of
  labour.
* **Tier 2 does not prove concurrency.** The allocator is assumed to be called
  from one context at a time; the shell's single-writer discipline must provide
  that, and Tier 1 is what checks the interleavings.
* **Tier 3 proves nothing.** Exhaustive generated types make unknown DAP
  commands and events a compile error, which is a strong guarantee, but it is a
  guarantee about *shape*, not about behaviour.

## Regenerating the generated artefacts

DAP types and dispatch tables are generated by hand-written generators, not
off-the-shelf ones: the DAP schema is draft-04 with no `$id`, and 108 of its
192 definitions are unreachable from the schema root, so a standard generator
silently under-generates.

```
go run ./tools/gen-dap-types
go run ./tools/gen-dap-dispatch
```

Both need `GOFLAGS=-mod=mod`. The outputs are committed, so running them is
only necessary after changing a generator or re-acquiring a schema. After
re-acquiring, verify the checksums first:

```
cd schema && sha256sum -c SHA256SUMS
```
