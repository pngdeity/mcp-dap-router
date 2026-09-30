# Tier status

Where each tier stands. This is a status document: for the *how*, read
`verification.md`; for the *why*, read `architecture.md`.

## Tier 0 — foundation

**Done.** Repository scaffolded, module `github.com/pngdeity/mcp-dap-router`
(Go 1.27), single dependency `github.com/modelcontextprotocol/go-sdk v1.8.0`.
`go build ./...` and `go test ./...` are clean.

## Tier 1 — concurrency modelling (TLA+)

**Two models, both drafted.**

`spec/lifecycle` models the router's own lifecycle: server spawn, crash,
termination, request dispatch, response pumping, client disconnect. Its safety
invariants include `CrossServerIsolation`, the handoff's named requirement that
a terminated event on server A must not disturb server B. It checks the
router-side commitment `OutboxDrains` as a liveness property.

`spec/boundary` models a different and more concrete defect: the shell's shared
DAP client matches responses to requests by sequence number, but a handler's
"awaiting sequence q" state lives on the Go call stack and is invisible to the
next handler. The model has three policies (`skip`, `ignore`, `drop`) and shows
that the defect is reachable, that the orphan state is a real state, and that
the stated fix makes the defect unreachable. All four boundary runs pass.

**Not attested to by this document:** the lifecycle model's final bounds and
its full run result. The model is the subject of concurrent work and
`go run ./tools/verify` currently reports its clean-check run as SKIP. See the model's
own directory for its current bounds, and `TODO.md` for the open item.

## Tier 2 — the functional core (Z3)

**Done and verified.** `verify/z3/id_mapping.py` discharges nine obligations
over the full int32 DAP id domain, all four id kinds, and the full server space:
injectivity, reversibility, counter monotonicity, cross-kind separation, sign
safety, epoch retirement, dealloc safety, server isolation, and bounds. Five
negative controls confirm none of the proofs is vacuous.

The proof is *not* circular: an earlier version asserted injectivity as a
hypothesis and "proved" the goal by matching that hypothesis against itself.
The current version derives injectivity from the allocator's mechanism (a
monotonic counter plus an explicit map) instead. The check that exposed the
circularity is recorded in `verify/z3/README.md` so it is not reintroduced.

`internal/core` implements the allocator these obligations are about:
`Table.Virtualize`, `Table.Resolve`, `Table.BumpEpoch`, `Table.ReleaseServer`.
Eleven behavioural tests pass, plus the purity test.

## Tier 3 — the imperative shell (types)

**Types done, shell not started.** The generated DAP types are complete: 203
types from 187 concrete definitions, covering all 108 definitions unreachable
from the schema root, plus an exhaustive dispatch table of 45 commands and 17
events. `go vet` is clean.

`internal/shell` is empty. The MCP server, adapter supervisor, central
connection, and codec are all unimplemented. See `TODO.md`.

## Cross-cutting

**The Tier 2 proof is wired to the implementation.** `core.json` is generated
by the proof script, embedded via `go:embed` in `internal/contract`, and
asserted at test time against the constants and behaviours compiled into
`internal/core`. If the implementation drifts from the model, the tests fail
rather than the proof quietly becoming irrelevant.

**Nothing is committed.** The repository has no commits yet.
