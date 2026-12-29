> All notable changes to this project are documented here. The format is
> [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and this project
> adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
>
> Entries are written when a version is released, not while it is being built:
> release notes are for the people reading them later. Group changes under
> `Added`, `Changed`, `Deprecated`, `Removed`, `Fixed`, and `Security`, and
> write each as a user-visible statement rather than a commit subject.

## [Unreleased]

### Added

- `.NET` / C# backend (`adapter.NetCoreDbgBackend`) using `Samsung/netcoredbg`
  with live `.NET 10` single-session, exception info, and polyglot GDB+`.NET`
  multi-session isolation E2E tests.
- Capability-gated `SetExceptionBreakpoints`, `ExceptionInfo`, `Disassemble`,
  `Info("capabilities")`, and virtualized `StopResult.HitBreakpointIDs` in
  `internal/shell/workflow`, exposed across MCP (`16` tools + `2` prompts) and
  `dapctl`.
- Detached daemon auto-spawn (`daemon.EnsureRunning`) in `dapctl` `launch`,
  `attach`, and `core` (opt out with `--no-autospawn`), plus
  `skills/dapctl/SKILL.md`.
- GitHub Actions formal verification workflow (`.github/workflows/verify.yml`)
  running `go run ./tools/verify` (Tier 0–2 TLC + Z3) on every push and PR.

### Fixed

- Upgraded `.golangci.yml` and `.github/workflows/go.yml` to `golangci-lint` v2
  for Go 1.26 and resolved all `gosec` v2.31.0 and linter findings (including
  bounds-checking `SessionID` conversions in `workflow`).
- Fixed DAP 1.71.0 type generator to emit top-level properties, inline
  `*Response` bodies, and pointer optional scalars (preserving `frameId: 0`).
- Enabled Tier 1 `lifecycle-clean` with `OutboxDrains` liveness in `tools/verify`.

[Unreleased]: https://github.com/pngdeity/mcp-dap-server-formally-verified/compare/v0.1.0...HEAD
