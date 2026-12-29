# Tier status

Where each tier stands. This is a status document: for the *how*, read
`verification.md`; for the *why*, read `architecture.md`.

## Tier 0 — foundation

**Done and verified.** Module `github.com/pngdeity/mcp-dap-router` (Go 1.26),
dependency `github.com/modelcontextprotocol/go-sdk v1.9.1` (with populated
`go.sum`). `go build ./...`, `go vet ./...`, and `go test -race ./...` pass.

## Tier 1 — concurrency modelling (TLA+)

**Done and verified.** Both models pass all checks in `go run ./tools/verify`:

- `spec/lifecycle`:
  - `lifecycle-clean`: passes all safety invariants (including non-vacuous
    `AnsweredWasInflight` via `everIssued` and epoch-guarded `Pump`) plus
    `PROPERTIES OutboxDrains` exhaustively at
    `MaxServers = 2, MaxHandles = 2, MaxRequests = 1` in TLC.
  - `lifecycle-orphan-control`: confirms unissued orphan injection violates
    `NoOrphanResponses`.
  - `lifecycle-apalache`: checks `SafetyInvariants` symbolically in Apalache at
    `MaxServers = 2, MaxHandles = 2, MaxRequests = 2` (length 6).
- `spec/boundary`: all five runs (`custody-clean`, `custody-defect-reachable`,
  `custody-orphan-reachable`, `custody-fix-holds`, `custody-concurrent-holds`)
  pass their expected verdicts, including the concurrent `pending[seq]` model.

## Tier 2 — the functional core (Z3)

**Done and verified.** `verify/z3/id_mapping.py` proves an inductive
transition-system invariant `Inv(S)` across `Init` and all seven `core.Table`
transitions, derives nine post-state theorems (injectivity, reversibility,
counter monotonicity, cross-kind separation, signed int32 safety, strict epoch
monotonicity even at zero live bindings, selective `TombstoneKinds`, dealloc
safety, and cross-server isolation), and runs five transition-mutation negative
controls (`22/22` checks proved).

`internal/core` tracks per-server epochs directly (`map[ServerID]Epoch`),
validates epochs in `Virtualize`, advances epochs monotonically in `BumpEpoch`
even with zero live bindings, and implements `TombstoneKinds`, enforced pure by
`internal/core/purity_test.go`. `internal/contract` embeds `core.json` and
verifies compiled constants and behaviors at test time.

## Tier 3 — the imperative shell

**Done and verified.**

- **Protocol types (`internal/protocol/dap`):** Fixed `tools/gen-dap-types` so
  top-level object properties and inline `*Response` bodies are emitted (232
  types across 192 definitions, including `Message`), optional numeric/bool/struct
  fields use pointers so `frameId: 0` serializes explicitly, and
  `LaunchRequestArguments`/`AttachRequestArguments` remain open `map[string]any`.
  Verified by `internal/protocol/dap/dap_test.go`.
- **Shell packages (`internal/shell/`):**
  - `dapwire`: `Content-Length` framing, typed envelope/request/response helpers,
    mutex-serialized writes.
  - `adapter`: clean `Spawn(ctx, stderr) (io.ReadWriteCloser, error)` + idempotent
    `Close()` contract for GDB (14/15 and 16+/18+ launch ordering), Delve
    (loopback-only TCP), Bash (`shell-debug-adapter` and `vscode-bash-debug`),
    `.NET` (`netcoredbg`), and `PipeBackend`.
  - `router`: atomic `pending[seq]` custody transport (`BoundaryCustodyFixed`),
    single draining reader pump (`OutboxDrains`), per-server epoch/isolation
    management (`CrossServerIsolation`), best-effort `cancel` on timeout.
  - `workflow`: shared agent-ergonomic macro-operations (`Launch`, `Attach`,
    `Core`, `Context`, `Step`, `Continue`, `Pause`, `Evaluate`, `SetBreakpoints`,
    `SetVariable`, `Info`, `SetExceptionBreakpoints`, `ExceptionInfo`,
    `Disassemble`, `Stop`, `ListSessions`), virtualized `HitBreakpointIDs`,
    `FlexInt`, `OutputEvent` capture, and `PresentationHint` formatting.
  - `mcp`: thin MCP server with 16 session-explicit tools, 2 prompts, and
    write-serialized `SerializedConn` / `NotifyTransport` emitting
    `notifications/dap/event`.
  - `daemon`: Unix-socket (`0600`) newline-delimited JSON-RPC 2.0 server,
    client, and detached `EnsureRunning` auto-spawn helper powering `cmd/dapctl`.
- **Binaries & skill:** `cmd/mcp-dap-router` (MCP stdio default + `--daemon`),
  `cmd/dapctl` (full CLI parity with auto-spawn), and `skills/dapctl/SKILL.md`.
- **Tests:** custody defect/fix regression (`custody_test.go`), cross-server
  isolation & stale epochs (`isolation_test.go`), hang timeout & crash unblocking
  (`timeout_test.go`), concurrent MCP frame serialization (`connection_test.go`),
  Unix-socket round-trip & auto-spawn (`daemon_test.go`), capability gating
  (`capabilities_test.go`), live GDB 18.1 single- and multi-session E2E
  (`e2e_gdb_test.go`), live `.NET 10` (`netcoredbg`) single-session, exception,
  and polyglot GDB+`.NET` multi-session isolation E2E (`e2e_dotnet_test.go`),
  and deterministic Bash workflow tests (`e2e_bash_test.go`).
