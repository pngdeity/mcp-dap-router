# Tasks

<!-- Agent contract
     Read this file before asking what to work on.
     Claim a task by appending (@agent-id) to its line, before starting.
     Remove a task only when its Verification command succeeds. Your belief that
     it works is not evidence.
     Add work you discover under the tier it belongs to, with an ID and a
     Verification command. Default to P2 when unsure.
     Do not reprioritize someone else's task. Record the concern in its Details
     and leave the priority alone.
-->

<!-- A task is a checkbox plus nested metadata fields, as in the P1 example.
     Completed tasks are removed, never checked off: put `closes <id>` in the
     commit and git log becomes the archive.
     Priority: P0 broken or users blocked. P1 planned work. P2 valuable, not
     blocking. P3 someday, kept for reference.
     Full field reference: README, Task tracking section.
-->

<!-- policy: Run tests before every commit. Never skip CI checks.
     policy: Prefer fixing root causes over symptoms. -->

## P0

## P1

## P2

- [ ] Wire Apalache symbolic check for `spec/lifecycle` into `tools/verify`
  - **ID**: apalache-lifecycle-check
  - **Tags**: verification, tla
  - **Details**: Apalache is vendored at `bin/apalache/` but not yet wired into
    `tools/verify`. Wiring it would allow checking `DapLifecycle.tla` at larger
    `MaxRequests` bounds symbolically beyond TLC's explicit-state bound
    (`MaxServers=2, MaxHandles=2, MaxRequests=1`).
  - **Acceptance**: `tools/verify` runs Apalache on the annotated lifecycle spec
    at larger bounds and passes without weakening existing TLC checks.
  - **Verification**: `go run ./tools/verify`
  - **Files**: `spec/lifecycle/`, `tools/verify/main.go`
  - **Touches**: `spec/lifecycle/`, `tools/verify/`

- [ ] Add non-CLI DAP adapters behind `internal/shell/adapter.Backend`
  - **ID**: additional-dap-adapters
  - **Tags**: adapter, shell
  - **Details**: Add adapters whose native CLI debuggers are weak or absent
    (e.g., `netcoredbg` for .NET, `vscode-js-debug` for Node.js/TypeScript)
    behind `internal/shell/adapter.Backend`.
  - **Acceptance**: Each added adapter implements `adapter.Backend` with unit
    tests covering launch ordering and teardown.
  - **Verification**: `go test -race ./internal/shell/adapter/...`
  - **Files**: `internal/shell/adapter/`
  - **Touches**: `internal/shell/adapter/`

- [ ] Auto-spawn daemon mode in `dapctl`
  - **ID**: dapctl-autospawn-daemon
  - **Tags**: cli, daemon
  - **Details**: Optionally start `mcp-dap-router --daemon` automatically when
    `dapctl launch` cannot connect to an existing socket.
  - **Acceptance**: Running `dapctl launch` without a pre-started daemon spawns
    one cleanly on the configured socket and passes unit/integration tests.
  - **Verification**: `go test -race ./internal/shell/daemon/... ./cmd/dapctl/...`
  - **Files**: `cmd/dapctl/`, `internal/shell/daemon/`
  - **Touches**: `cmd/dapctl/`, `internal/shell/daemon/`

- [ ] Expose exception breakpoints and disassembly tools
  - **ID**: exception-bp-and-disasm
  - **Tags**: workflow, mcp, cli
  - **Details**: Expose `setExceptionBreakpoints`, `exceptionInfo`, and
    `disassemble` through `internal/shell/workflow`, `internal/shell/mcp`, and
    `cmd/dapctl`, gated on adapter capabilities.
  - **Acceptance**: Tools are capability-gated and covered by workflow and
    frontend tests.
  - **Verification**: `go test -race ./internal/shell/...`
  - **Files**: `internal/shell/workflow/`, `internal/shell/mcp/`, `cmd/dapctl/`
  - **Touches**: `internal/shell/workflow/`, `internal/shell/mcp/`, `cmd/dapctl/`

## P3

- [ ] Re-check Tier 2 control set after any mechanism change to `ids.go`
  - **ID**: tier2-ids-recheck
  - **Tags**: verification, z3
  - **Details**: If a change alters the allocator's mechanism rather than its
    constants, re-run `verify/z3/id_mapping.py` and re-derive the theorem rather
    than only regenerating `core.json`.
  - **Acceptance**: All Tier 2 Z3 obligations and negative controls pass.
  - **Verification**: `go run ./tools/verify --tier 2`
  - **Files**: `internal/core/ids.go`, `verify/z3/id_mapping.py`
  - **Touches**: `verify/z3/`

- [ ] Revisit `Table.graveyard` growth if long-lived sessions restart thousands of times
  - **ID**: table-graveyard-growth
  - **Tags**: core, memory
  - **Details**: Tombstones are dropped when a server is released, so the map
    stays bounded by restarts of live servers. Revisit only if long-lived
    sessions restart thousands of times without release.
  - **Acceptance**: Bounds analysis or eviction strategy documented and verified
    against `internal/core` purity and Tier 2 invariants.
  - **Verification**: `go test -race ./internal/core/... && go run ./tools/verify --tier 2`
  - **Files**: `internal/core/`
  - **Touches**: `internal/core/`
