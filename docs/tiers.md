# Tier status

Where each tier stands. This is a status document: for the *how*, read
`verification.md`; for the *why*, read `architecture.md`.

## Tier 0 — foundation

**Done and verified.** Module `github.com/pngdeity/mcp-dap-router` (Go 1.27),
dependency `github.com/modelcontextprotocol/go-sdk v1.8.0` (with populated
`go.sum`). `go build ./...`, `go vet ./...`, and `go test -race ./...` pass.

## Tier 1 — concurrency modelling (TLA+)

**Done and verified.** Both models pass all checks in `go run ./tools/verify`:

- `spec/lifecycle` (`lifecycle-clean`): passes all six safety invariants
  (including `CrossServerIsolation`) and `PROPERTIES OutboxDrains` exhaustively
  at `MaxServers = 2, MaxHandles = 2, MaxRequests = 1` (199,547 states generated,
  ~4.5s in TLC).
- `spec/boundary`: all four runs (`custody-clean`, `custody-defect-reachable`,
  `custody-orphan-reachable`, `custody-fix-holds`) pass their expected verdicts.

## Tier 2 — the functional core (Z3)

**Done and verified.** `verify/z3/id_mapping.py` discharges nine obligations
over the full int32 DAP id domain, all four id kinds, and the full server space
with five negative controls.

`internal/core` implements `Table.Virtualize`, `Table.Resolve`,
`Table.BumpEpoch`, and `Table.ReleaseServer` with mechanical purity enforcement
(`internal/core/purity_test.go`). `internal/contract` embeds `core.json` and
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
    and `PipeBackend`.
  - `router`: atomic `pending[seq]` custody transport (`BoundaryCustodyFixed`),
    single draining reader pump (`OutboxDrains`), per-server epoch/isolation
    management (`CrossServerIsolation`), best-effort `cancel` on timeout.
  - `workflow`: shared agent-ergonomic macro-operations (`Launch`, `Attach`,
    `Core`, `Context`, `Step`, `Continue`, `Pause`, `Evaluate`, `SetBreakpoints`,
    `SetVariable`, `Info`, `Stop`, `ListSessions`), `FlexInt`, `OutputEvent`
    capture, and `PresentationHint` formatting.
  - `mcp`: thin MCP server with session-explicit handlers and write-serialized
    `SerializedConn` / `NotifyTransport` emitting `notifications/dap/event`.
  - `daemon`: Unix-socket (`0600`) newline-delimited JSON-RPC 2.0 server and
    client powering `cmd/dapctl`.
- **Binaries (`cmd/`):** `cmd/mcp-dap-router` (MCP stdio default + `--daemon`)
  and `cmd/dapctl`.
- **Tests:** custody defect/fix regression (`custody_test.go`), cross-server
  isolation & stale epochs (`isolation_test.go`), hang timeout & crash unblocking
  (`timeout_test.go`), concurrent MCP frame serialization (`connection_test.go`),
  Unix-socket round-trip (`daemon_test.go`), and live GDB 18.1 single- and
  multi-session E2E (`e2e_gdb_test.go`).
