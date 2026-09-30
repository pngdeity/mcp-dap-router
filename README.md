# mcp-dap-router

An MCP server that multiplexes to one or more backend Debug Adapter Protocol
servers: it accepts synchronous tool calls from an MCP client and demultiplexes
asynchronous events (`stopped`, `exited`, `output`) from independent debug
adapters back to that client.

The distinguishing feature of this repository is not the router. It is that the
router's concurrency and identity logic is **specified and machine-checked
before the I/O is written**, in three tiers, each with a different tool and a
different guarantee.

**Status: Tiers 0-2 are done and pass. Tier 3 (the network shell) is
unimplemented. Nothing is committed yet.** Per-tier detail is in
[`docs/tiers.md`](docs/tiers.md).

## The three tiers

| Tier | Subject | Method | What it proves |
| --- | --- | --- | --- |
| 0 | Module scaffold | `go build`, `go test` | The thing compiles and its tests pass. |
| 1 | Lifecycle and response custody | TLA+, model-checked by TLC | No deadlock or lost-response race across spawning, crashing, and terminating adapters; a response can never be consumed by a frame that is not awaiting it. |
| 2 | The ID translation core | Z3 (SMT) | `(ServerID, DAP_ID) -> MCP_ID` is injective and exactly reversible over the full int32 DAP id domain, for all four id kinds, across the whole server space. |
| 3 | The imperative shell | Generated types, no proofs | Nothing. Types constrain shape, not behaviour. |

The split follows a *Functional Core, Imperative Shell* discipline: the pure
logic carries the proofs, and the I/O layer is kept thin enough that typing it
exhaustively is the reasonable substitute for proving it. Why the tiers divide
this way, and what each one is trusted for, is in
[`docs/architecture.md`](docs/architecture.md).

## What is actually checked

`go run ./tools/verify` runs everything and is the single entry point. It
reports skipped checks as `SKIP` rather than omitting them, so a filtered run is
never mistaken for a full one, and it exits non-zero if no check is runnable —
"no evidence" is not "verified".

```
go run ./tools/verify            # everything
go run ./tools/verify -list      # what would run
go run ./tools/verify -tier 1    # one tier
go run ./tools/verify -name z3-id-mapping
go run ./tools/verify -v         # stream tool output
```

Currently: 21 Go tests pass across 6 packages; all four boundary-model TLC runs
produce their expected verdicts; the Z3 script discharges nine obligations with
five negative controls; and the `lifecycle-clean` check is reported as `SKIP`
(see [Known gaps](#known-gaps)).

### The negative-control discipline

Every safety property in this repository is paired with a control that asserts
the **negation** of that property against a deliberately broken model, and
requires the tool to report a violation.

This is not ceremony. A property a broken model also satisfies proves nothing,
and this project has already had to fix one such proof: an early version of the
Tier 2 theorem asserted injectivity as a hypothesis and then "proved" the goal
by matching that hypothesis against itself. The current version derives
injectivity from the allocator's mechanism instead, and the check that exposed
the circularity is recorded in [`verify/z3/README.md`](verify/z3/README.md) so
it is not reintroduced. A passing property is reported here only after a mutant
has been shown to fail it.

## Layout

```
spec/lifecycle/     TLA+ router lifecycle model: spawn, crash, dispatch, pump
spec/boundary/      TLA+ response-custody model: the shared-read-stream defect
verify/z3/          The Z3 proof of the ID translation, and its method notes
internal/core/      The pure allocator the Tier 2 proof is about
internal/contract/  Conformance bridge: embeds the proof's output, asserts it
internal/protocol/  Generated DAP types (198 structs) and command dispatch
internal/shell/     Tier 3. Empty.
tools/verify/       The verification driver
tools/gen-dap-*     Schema-to-Go generators
schema/             Pinned upstream schemas, with checksums
bin/                Vendored TLC and Apalache. Git-ignored; see CONTRIBUTING.
```

The two models are deliberately separate subjects, not two attempts at one.
`spec/lifecycle` is about the router's own state machine across many adapters.
`spec/boundary` is about a single adapter and a single shared read stream, and
comes from reading the shell's actual response handling. Keeping them apart is
what lets each be stated in the vocabulary its subject needs.

## Getting started

Prerequisites are Go 1.27, a JDK (25 is what this is developed against), `uv`,
and `git`. TLC is **not** installed system-wide — it is fetched into `bin/`,
which is git-ignored, so a fresh clone must re-fetch it. Setup, pinned download
commands (including Apalache, which is vendored for symbolic model checking but
is not yet driven by the verifier), and every version this was verified against
are in [`CONTRIBUTING.md`](CONTRIBUTING.md).

If TLC fails with *"Multiple garbage collectors selected"*, that is the missing
`JDK_JAVA_OPTIONS` override, not a broken model. The one-line fix is in
`CONTRIBUTING.md`.

## Known gaps

Stated here rather than left for a reader to discover:

- **The lifecycle model does not have a green exhaustive run.** Its six safety
  invariants hold, but the `OutboxDrains` liveness property causes TLC's search
  not to terminate (past 61M states generated, queue still growing). The
  property is believed true — whenever a token is in the outbox, `Pump(t)` is
  enabled, so the model's weak fairness fires it — but *believed* is not
  checked, and the driver reports it as `SKIP` rather than passing it. The
  `SKIP` reason string in `tools/verify/main.go` predates the model's current
  state and is itself stale; `TODO.md` carries the accurate account. See
  [`TODO.md`](TODO.md).
- **`internal/shell` is empty.** There is no MCP server, adapter supervisor,
  central connection, or codec. Tier 3's types exist; its behaviour does not.
- **Tier 3 proves nothing.** Generated types constrain shape. They do not
  establish that the shell uses them correctly, and no tier covers the network.
- **The models are not the code.** TLC checks the TLA+ transcription of the
  design, not the Go. The bridge that narrows this gap is
  `internal/contract/`, which embeds the Z3 proof's output, asserts it against
  the compiled constants at test time, and so fails if the implementation drifts
  from the model. That bridge covers Tier 2 only; for Tier 1 the correspondence
  is argued by review.
- **Tier 2 bounds.** The proof is over an abstract counter-and-map algebra, not
  over the Go implementation, and it says nothing about concurrency. Its domain
  and the circularity check that shaped it are recorded in
  [`verify/z3/README.md`](verify/z3/README.md).

## Documentation

| Document | Covers |
| --- | --- |
| [`docs/architecture.md`](docs/architecture.md) | The core/shell split, trust boundaries, why the tiers divide as they do. |
| [`docs/verification.md`](docs/verification.md) | Running each tier by hand; what each does and does not prove. |
| [`docs/tiers.md`](docs/tiers.md) | Per-tier status. |
| [`CONTRIBUTING.md`](CONTRIBUTING.md) | Toolchain setup, and notes for anyone editing the models. |
| [`TODO.md`](TODO.md) | Open work. |
| [`verify/z3/README.md`](verify/z3/README.md) | The Tier 2 proof method, its domain, its negative controls. |
| [`handoff.md`](handoff.md), [`supplement.md`](supplement.md) | The original specification this project was built to. Inputs, not project documentation. |

## License

Apache License 2.0. See [`LICENSE.md`](LICENSE.md).
