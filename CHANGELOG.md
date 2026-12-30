> All notable changes to this project are documented here. The format is
> [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and this project
> adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
>
> Entries are written when a version is released, not while it is being built:
> release notes are for the people reading them later. Group changes under
> `Added`, `Changed`, `Deprecated`, `Removed`, `Fixed`, and `Security`, and
> write each as a user-visible statement rather than a commit subject.

## [Unreleased]

## [0.1.0] - 2026-12-30

### Added

- Local adapter preflight discovery (`workflow.ProbeAdapters`,
  `dapctl adapters`, daemon `adapters` RPC, and MCP `debug_adapters` tool)
  reporting availability, paths, versions, and install hints for all seven
  backends without starting a daemon.
- Build-time version metadata (`internal/version`) populated via `-ldflags`,
  exposed through `mcp-dap-router --version`, `dapctl version` / `--version`,
  and MCP `Implementation.Version`.
- Code Mode MCP readiness across all 23 tools: typed `OutputSchema` inference,
  populated `StructuredContent` alongside formatted `TextContent`, and
  `ToolAnnotations` (`ReadOnlyHint`, `DestructiveHint`, `IdempotentHint`,
  `OpenWorldHint`).
- Automated Unix release packaging (`scripts/package-release.sh`,
  `packaging/homebrew/mcp-dap-router.rb`, and tag-triggered GitHub Release job
  in `.github/workflows/go.yml`) shipping `linux`/`darwin` × `amd64`/`arm64`
  tarballs, `SHA256SUMS`, and rendered Homebrew formula assets.
- DAP `source` request support backed by a 5th session-scoped `core.IDKind`
  (`KindSource`, `core.KindCount = 5`) re-proved in Tier 2 Z3 (`22/22` checks)
  and regenerated into `core.json`: virtualizes `Source.SourceReference`
  across router event sanitization, frames, breakpoints, disassembly locations,
  and `loadedSources`; auto-populates virtual frame snippets via DAP `source`;
  supports windowed `debug_source` / `dapctl source` (22 MCP tools) and
  non-persisted `bp --source-ref`; covered by unit tests and live
  `vscode-js-debug` `vm.runInNewContext` E2E tests.
- LLDB (`lldb-dap`), Python (`debugpy`), and Node.js/TypeScript
  (`vscode-js-debug`) backends with optional `ChildBackendProvider` and
  `DelegatingBackend` adapter contracts, live E2E tests (including LLDB
  watchpoints/disassembly, `debugpy` subprocess `startDebugging` and remote
  `debugpy.listen` attach, `js-debug` delegated sessions and VLQ source maps,
  and polyglot Node+Python isolation), and CI installation in
  `.github/workflows/go.yml`.
- Non-blocking DAP reverse-request handling in `dapwire` and `router` (with
  clean `success: false` rejection for unsupported requests such as
  `runInTerminal`), plus `startDebugging` child-session spawning with
  `ParentID` lineage, breakpoint inheritance, `child_session_started` events,
  and inherited MCP `ServerSession` ownership.
- Launch `Env` overrides across all backends (merging `os.Environ()` for GDB
  because `launch.py` clears env when `env` is set) and remote `Attach`
  (`host`/`port`/`target`, including direct TCP dial for Delve).
- Capability-gated conditional breakpoints, hit counts, and logpoints
  (`condition`, `hitCondition`, `logMessage`), watchpoints / data breakpoints
  (`debug_data_breakpoint_info` / `dapctl data-bp-info` and
  `debug_data_breakpoints` / `dapctl data-bp`), memory inspection
  (`debug_read_memory` / `dapctl read-memory` with hex+ASCII dump), and
  `MemoryReference` / `InstructionPointerReference` surfacing across MCP
  (`23` tools + `2` prompts), daemon RPCs, and `dapctl`.
- `.NET` / C# backend (`adapter.NetCoreDbgBackend`) using `Samsung/netcoredbg`
  with live `.NET 10` single-session, exception info, and polyglot GDB+`.NET`
  multi-session isolation E2E tests.
- Capability-gated `SetExceptionBreakpoints`, `ExceptionInfo`, `Disassemble`,
  `Info("capabilities")`, and virtualized `StopResult.HitBreakpointIDs` in
  `internal/shell/workflow`.
- Nested variable expansion (`debug_variables` / `dapctl vars`), in-place
  session restart with epoch bump (`debug_restart` / `dapctl restart`), source
  snippets in `Context`/`StopResult`, explicit `cwd` support on launch across
  all adapters, and clearing function breakpoints via empty slice.
- Per-`ServerSession` ownership enforcement in the MCP server (filtering
  `debug_sessions` and `notifications/dap/event` and rejecting cross-client tool
  calls) and sanitized/virtualized `notifications/dap/event` bodies.
- Live Delve (`dlv v1.28.0`) E2E test suite, Bash subprocess stdio E2E test,
  `cmd/dapctl` and `cmd/mcp-dap-router` unit tests, and CI installation of
  `gdb`, `dlv`, `.NET 10`, and `netcoredbg`.
- Detached daemon auto-spawn (`daemon.EnsureRunning`) in `dapctl` `launch`,
  `attach`, and `core` (opt out with `--no-autospawn`), plus
  `skills/dapctl/SKILL.md`.
- GitHub Actions verification workflow (`.github/workflows/verify.yml`)
  running `go run ./tools/verify` (Tier 0–2 TLC, Apalache, and Z3) on every push and PR.

### Changed

- Targeted Unix platforms (`linux`/`darwin`) in `.github/workflows/go.yml` and
  `//go:build unix` for `daemon`, `cmd/dapctl`, and `cmd/mcp-dap-router` until
  after v1.0.

### Removed

- Removed initial bootstrap prompt files `handoff.md` and `supplement.md`.

### Fixed

- Resolved relative paths in `dapctl` against the caller's cwd (forwarding
  `--cwd` to the shared daemon), fixed explicit `--frame 0` handling in
  `context`/`eval`, and added client RPC deadlines (`--timeout 60s` and
  `conn.SetDeadline` in `daemon.Call`).
- Upgraded `.golangci.yml` and `.github/workflows/go.yml` to `golangci-lint` v2
  for Go 1.26 and resolved all `gosec` v2.31.0 and linter findings (including
  bounds-checking `SessionID` conversions in `workflow`).
- Fixed DAP 1.71.0 type generator to emit top-level properties, inline
  `*Response` bodies, and pointer optional scalars (preserving `frameId: 0`).
- Enabled Tier 1 `lifecycle-clean` with `OutboxDrains` liveness in `tools/verify`.

[Unreleased]: https://github.com/pngdeity/mcp-dap-router/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/pngdeity/mcp-dap-router/releases/tag/v0.1.0
