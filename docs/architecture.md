# Architecture

The project is a multi-session Debug Adapter Protocol (DAP) router with MCP
and CLI (`dapctl`) frontends that multiplexes onto N backend DAP adapters. It
follows a Functional Core / Imperative Shell split, with the pure core's
identity invariants checked by Z3 and the router's concurrency models checked
by TLA+ (TLC and Apalache). This document records the shape that split took and
the reasoning behind it, so the division is not re-litigated every time a new
piece of I/O wants to live somewhere convenient.

## The two halves

**Functional Core** (`internal/core`) is pure. Every function takes a state
value and returns a new state value, plus a description of the effects the
caller must perform. It performs no I/O, holds no locks, reads no clock, and
consumes no entropy. Its only import is `errors` and `fmt`.

**Imperative Shell** (`internal/shell`, `internal/contract`) owns everything
that touches the world: the MCP transport, adapter process supervision, JSON
decoding, timeouts, and the session table that makes concurrent tool calls safe.

The boundary is enforced mechanically, not by convention.
`internal/core/purity_test.go` parses every non-test file in the package and
fails the build if one imports `encoding/json`, `context`, `net`, `os`, `io`,
`sync`, `time`, `log`, `reflect`, `unsafe`, or any of the other seventeen
forbidden packages. The check is deliberately vacuous-proof: it fails if it
finds no files to check.

That check has already caught a real violation. The Tier 2 contract assertion
was first written inside `internal/core` because that is where the constants it
checks live; the purity test rejected it for importing `encoding/json`, and it
moved to `internal/contract`. Decoding JSON is shell work, and the test was
right.

## Why the purity matters

Purity is load-bearing, not stylistic. It is what makes the Tier 2 obligations
statable as a closed-form theorem: a function whose only inputs are its
arguments and whose only output is a value has a domain that can be quantified
over in Z3. A function that reads a clock or a socket does not, and any proof
about it would have to model the environment instead of the logic.

The same argument applies to Tier 1. The lifecycle model reasons about state
transitions among servers, clients, and in-flight requests; if the core could
mutate shared state behind the model's back, the model would describe a
different system.

## The three tiers and why they split that way

| Tier | Artefact                                  | Proves                                                                                            | Mechanism                           |
| ---- | ----------------------------------------- | ------------------------------------------------------------------------------------------------- | ----------------------------------- |
| 1    | `spec/lifecycle`, `spec/boundary`         | No deadlock or lost-request race when servers crash, hang, or emit events during a client request | TLA+ model checked by TLC           |
| 2    | `verify/z3/id_mapping.py`                 | The id translation is injective and exactly reversible                                            | Z3 over the full int32 domain       |
| 3    | `internal/protocol/dap`, `internal/shell` | Nothing; exhaustive types carry the obligation                                                    | Generated from the official schemas |

The split follows the shape of the risk. Concurrency defects are about
*interleavings*, so they need a model checker that explores them. Identifier
defects are about *domains*, so they need an SMT solver that quantifies over
them. Wire-format defects are about *exhaustiveness*, and that is a job for the
compiler.

Tier 3 has no proof by mandate, and the generated types are what make that
acceptable: `internal/protocol/dap/dispatch.gen.go` is a set of exhaustive
switches, so a DAP command or event the generator does not know about is a
compile error rather than a runtime surprise.

## Trust boundaries

Three boundaries matter, and each is handled by exactly one tier.

**The MCP client is untrusted.** It supplies virtual ids that may be stale,
from a dead session, or fabricated. The core answers with a typed error
(`ErrUnknownID`, `ErrStaleEpoch`, `ErrUnknownServer`) rather than a wrong
binding, and the distinction between stale and garbage is preserved
deliberately so the shell can tell the client to re-fetch rather than give up.

**DAP adapters are untrusted and unreliably alive.** They crash, hang, and
restart with reused ids. The core's epoch mechanism keeps a handle from a dead
incarnation from silently naming a new object, and the TLA+ models cover the
crash and hang interleavings.

**The schemas and tool jars are trusted inputs with pinned checksums.**
`schema/SHA256SUMS` records the hash of each acquired schema and of the vendored
`bin/tla2tools.jar`; regenerating the types from a tampered schema, or running a
substituted model checker, would be detected by `sha256sum -c`.

## Session state and the custody defect

One subtlety is worth recording because it is not visible in the type
signatures. The DAP client is shared across MCP tool handlers, guarded by one
`sync.Mutex`, and DAP responses are matched to requests by sequence number.
Because a handler's "I am waiting for sequence q" state lives on the Go call
stack, the *next* handler cannot see it. A handler that consumes an
out-of-order response, or discards a sequence without waiting for it, corrupts
the response-to-request matching for everyone.

This is modelled in `spec/boundary` and is a genuine defect class, distinct
from the router-level orphans the lifecycle model covers. In Tier 3 it is
prevented by `internal/shell/router`'s explicit `pending[seq]` custody map
(covered by `custody_test.go`).

## Per-session capability gating

Because a single router multiplexes heterogeneous adapters simultaneously (for
example, GDB native DAP alongside `.NET` `netcoredbg` and Delve), toggling tools
globally in MCP would corrupt the surface for other live sessions. Instead,
optional operations (`SetExceptionBreakpoints`, `ExceptionInfo`, `Disassemble`,
conditional/hit-count/logpoint breakpoints, `DataBreakpointInfo`,
`SetDataBreakpoints`, `ReadMemory`) stay registered and gate per call against
the target session's advertised `dap.Capabilities`. Callers can inspect a
session's flags via `Info(type="capabilities")` (exposed as `debug_info` and
`dapctl info`).

`Source` (`debug_source` / `dapctl source`) retrieves virtual, generated, or
in-memory source text via DAP `source` using the 5th `core.IDKind`
(`KindSource`), which is session-scoped (surviving `Continue`/`Step` resume
and retired on `BumpEpoch`/`ReleaseServer`). `Source.SourceReference` values are virtualized across router event
sanitization, stack frames, breakpoints, disassembly locations, and
`loadedSources`; breakpoints set against a `sourceReference` are intentionally
not persisted across `Restart`.

## Code mode readiness

The router intentionally does **not** embed a JS/Python execution sandbox
inside its `ptrace`-capable static binaries; Code Mode belongs in the host
harness where multiple MCP servers compose together. Instead, every MCP tool
in `internal/shell/mcp` registers a concrete typed output struct via
`mcp.AddTool[In, Out]` (emitting `outputSchema` and `structuredContent`
alongside formatted `TextContent`) and declares accurate `ToolAnnotations` so
Code Mode hosts get typed bindings and permission hints out of the box.

## Reverse requests and child sessions

Adapters may initiate DAP reverse requests (for example, `startDebugging` or
`runInTerminal`) while a session is active. `router.managedServer` dispatches
each incoming `request` frame in a bounded goroutine so `pump()` never stalls
and cannot deadlock waiting on responses produced by the child handshake.
Unsupported reverse requests receive a clean `success: false` response.
`startDebugging` spawns a linked child session with `ParentID` recorded on the
router (and inherited by MCP `ServerSession` ownership checks), inherits the
parent's tracked breakpoints, and emits a `child_session_started` event.

Adapters whose child sessions connect back to an adapter-managed TCP socket
(`debugpy`, `vscode-js-debug`) implement the optional `ChildBackendProvider`
interface. Coordinator adapters whose target execution happens solely on the
spawned child session (`vscode-js-debug`) also implement `DelegatingBackend`:
`Launch` returns the child session directly, `Restart` reports that delegated
sessions must be stopped and relaunched, and `Stop` tears down the parent
bootstrap process once its last child session exits.

## One-shot `probe` vs interactive daemon

`workflow.Service.Probe` exposes a single-shot inspection lifecycle: launch,
attach, or open a core dump; install breakpoints or exception filters before
`configurationDone`; wait for the first stop; capture bounded stack frames,
source snippet, scopes/variables (capped at `MaxVarsPerScope`, reporting clipped
scopes in `TruncatedScopes`), optional `exceptionInfo`, and optional expression
evaluations (isolated per expression); and unconditionally stop or detach before
returning.

In `cmd/dapctl`, `dapctl probe` runs **in-process** by default (no daemon
spawned and no persistent socket state). Passing `--socket <path>` routes the
probe through the Unix-socket daemon (`"probe"` JSON-RPC method), and MCP
exposes the same operation as `debug_probe`.

## Daemon deadline propagation & per-thread stops

`daemon.Request` carries an optional `timeout_ms` field derived from the
caller's `ctx.Deadline()`, and `daemon.Server.dispatchRequest` wraps each
request in its own `context.WithTimeout` so `--timeout` values both below and
above `workflow`'s 30s `defaultOpTimeout` apply accurately.

In `internal/shell/router`, `managedServer` tracks stopped threads individually
(`stoppedThreads map[core.DAPID]threadStopState`) rather than collapsing stop
state to a single boolean. When a `ContinuedEvent` (or `ContinueResponse`)
reports `allThreadsContinued: false`, only that thread is cleared, and live
`KindFrame`/`KindVariable` handles are tombstoned only once no threads remain
stopped.

## Environment and remote attach

`LaunchParams.Env` applies per-session environment overrides across all
backends; `GDBBackend` merges `os.Environ()` first because GNU GDB's native DAP
`launch.py` calls `inf.clear_env()` whenever `env` is present. `AttachParams`
accepts either a local `processId` or remote `host`/`port`/`target` parameters
(dialling Delve's TCP DAP server directly when `RemoteAddr` is set).
