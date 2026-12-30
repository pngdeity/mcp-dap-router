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
  - `dapwire`: `Content-Length` framing, typed envelope/request/response helpers
    (including reverse-request `Arguments`), mutex-serialized writes.
  - `adapter`: clean `Spawn(ctx, stderr) (io.ReadWriteCloser, error)` + idempotent
    `Close()` contract with per-session `Cwd` and `Env` (merging `os.Environ()`
    for GDB) across GDB (14/15 and 16+/18+ launch ordering, plus remote
    `Target`), LLDB (`lldb-dap` stdio with remote `gdb-remote` attach and core
    dumps), Delve (loopback-only TCP, remote `RemoteAddr` attach, and
    `ResolveDelvePath`), Python (`debugpy` stdio, remote `debugpy.listen`
    attach, and `ChildBackendProvider` subprocess `startDebugging`),
    Node.js/TypeScript (`vscode-js-debug` loopback-only TCP server,
    `DelegatingBackend` + `ChildBackendProvider`, and inspector remote attach),
    Bash (`shell-debug-adapter` and `vscode-bash-debug`), `.NET` (`netcoredbg`),
    and `PipeBackend`.
  - `router`: atomic `pending[seq]` custody transport (`BoundaryCustodyFixed`),
    non-blocking async reverse-request dispatch (`SetReverseRequestHandler`,
    clean `success: false` rejection for unsupported requests), parent/child
    session lineage (`ParentID` / `EmitChildStarted`), single draining reader
    pump (`OutboxDrains`), per-server epoch/isolation management
    (`CrossServerIsolation`), in-place `Respawn` with epoch bump,
    sanitized/virtualized `RouterEvent.Body`, and best-effort `cancel` on timeout.
  - `workflow`: shared agent-ergonomic macro-operations (`Launch` with `Env`,
    `Attach` local or remote, `Core`, `Context` with disk or virtual DAP
    `source` snippets and `InstructionPointerReference`, `Source` with
    line-range windowing and byte capping, `Variables` with `MemoryReference`,
    `Step`, `Continue`, `Pause`, `Evaluate` with `MemoryReference`,
    capability-gated `SetBreakpoints` supporting
    `condition`/`hitCondition`/`logMessage` and session-scoped
    `sourceReference`, `SetVariable`, `Info`, `SetExceptionBreakpoints`,
    `ExceptionInfo`, `Disassemble`, `DataBreakpointInfo`,
    `SetDataBreakpoints`, `ReadMemory` with hex+ASCII dump, `Restart`, `Stop`,
    `ListSessions`), `startDebugging` child-session spawning
    (`ChildBackendProvider` + `DelegatingBackend` bootstrap routing and
    cleanup) with breakpoint inheritance, virtualized `HitBreakpointIDs` and
    `SourceReference` handles (`KindSource`), `FlexInt`, `OutputEvent`
    capture, and `PresentationHint` formatting.
  - `mcp`: thin MCP server with 23 session-explicit tools, 2 prompts, typed
    `OutputSchema` / `StructuredContent` / `ToolAnnotations` (Code Mode ready),
    per-`ServerSession` ownership isolation (inherited by `startDebugging` child
    sessions via `ownerOf` and recorded on delegated parent bootstrap sessions),
    and write-serialized `SerializedConn` / `NotifyTransport` emitting sanitized
    `notifications/dap/event`.
  - `daemon`: Unix-socket (`0600`) newline-delimited JSON-RPC 2.0 server,
    client (honoring context deadlines), and detached `EnsureRunning` auto-spawn
    helper powering `cmd/dapctl` (`//go:build unix` until after v1.0).
- **Binaries, packaging & skill:** `internal/version` (build-time `-ldflags`
  metadata), `cmd/mcp-dap-router` (MCP stdio default, `--daemon`, `--version`),
  `cmd/dapctl` (full CLI parity including daemon-free `adapters` preflight and
  `version`, auto-spawn, `--cwd`, `--env`, `--lldb`, `--python`, `--js-debug`,
  `--node`, remote `attach`, conditional `bp` and `--source-ref`, `source`,
  `data-bp-info`, `data-bp`, `read-memory`, `--timeout`, `--frame 0` forwarding,
  `vars`, `restart`), `scripts/package-release.sh`,
  `packaging/homebrew/mcp-dap-router.rb`, and `skills/dapctl/SKILL.md`.
- **Tests:** custody defect/fix & non-blocking reverse-request regression
  (`custody_test.go`), adapter `Env`/remote attach/`lldb-dap`/`debugpy`/
  `js-debug` (`adapter_test.go`), cross-server isolation, event sanitization,
  `Respawn`, & stale epochs (`isolation_test.go`), hang timeout & crash
  unblocking (`timeout_test.go`), concurrent MCP frame serialization,
  multi-client ownership & `startDebugging` child ownership inheritance
  (`connection_test.go`), Unix-socket round-trip, deadline & auto-spawn
  (`daemon_test.go`), capability gating, conditional/logpoint/data-BP/
  `readMemory`, `startDebugging`, delegating parent/child cleanup, and
  unsupported reverse-request rejection (`capabilities_test.go`), `cmd/dapctl`
  & `cmd/mcp-dap-router` tests, live GDB single-/multi-session/attach/restart/
  env/conditional-BP/`readMemory` E2E (`e2e_gdb_test.go`), live LLDB (`lldb-dap`)
  env/conditional-BP/watchpoint/`readMemory`/disassemble/restart E2E
  (`e2e_lldb_test.go`), live Delve single-session/variables/restart/env/
  conditional-BP/watchpoint/`readMemory` E2E (`e2e_delve_test.go`), live Python
  (`debugpy`) launch/variables/restart, subprocess `startDebugging`, and remote
  `debugpy.listen` attach E2E (`e2e_python_test.go`), live Node/TS
  (`vscode-js-debug`) delegated launch/variables, VLQ source map, virtual
  `vm.runInNewContext` `source` request, and polyglot Node+Python isolation
  E2E (`e2e_jsdebug_test.go`), live `.NET 10`
  (`netcoredbg`) single-session, variables, exception, and polyglot GDB+`.NET`
  multi-session isolation E2E (`e2e_dotnet_test.go`), and Bash workflow + real
  subprocess stdio E2E tests (`e2e_bash_test.go`).
