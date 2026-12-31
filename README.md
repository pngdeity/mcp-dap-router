# mcp-dap-router

A multi-session Debug Adapter Protocol (DAP) router with two thin frontends
sharing one core and imperative shell:

- **`cmd/mcp-dap-router`** — MCP stdio server (with serialized
  `notifications/dap/event` emission) and `--daemon --socket <path>` mode.
- **`cmd/dapctl`** — zero-context-tax Unix-socket CLI client for shell-capable
  agents and human terminal workflows.

Supports GDB (14+/16+/18+), LLDB (`lldb-dap`), Delve, Python (`debugpy`),
Node.js/TypeScript (`vscode-js-debug`), Bun (`bun-dap`), Bash, and `.NET`
(`netcoredbg`). Its concurrency and identity logic are additionally
model-checked with TLA+ (TLC + Apalache) and proved with Z3 as part of CI.

Per-tier detail is in [`docs/tiers.md`](docs/tiers.md).

## Verification layers

| Tier | Subject                        | Method                                             | What it checks                                                                                                                                                                                                 |
| ---- | ------------------------------ | -------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 0    | Module scaffold & shell        | `go build`, `go test`                              | The module, router, workflow, MCP/daemon frontends, and tests compile and pass (including live GDB and `.NET` E2E).                                                                                            |
| 1    | Lifecycle and response custody | TLA+ (TLC + Apalache)                              | `CrossServerIsolation`, `OutboxDrains`, non-vacuity orphan control, Apalache symbolic check at `MaxRequests=2`, and concurrent `pending[seq]` custody (`BoundaryCustodyConcurrent`).                           |
| 2    | The ID translation core        | Z3 (SMT) transition system                         | Inductive invariant `Inv(S)` over all 7 `core.Table` transitions; derives injectivity, exact reversibility, epoch monotonicity (even at 0 live bindings), and `TombstoneKinds` selectivity.                    |
| 3    | The imperative shell           | Schema-generated DAP 1.71.0 types + race/E2E tests | Generated `dap.*Arguments` and `dispatch.gen.go` event bodies (preserving `frameId: 0`); tests verify runtime isolation, custody, event sanitization, timeouts, fast-fail launch, respawn, and daemon locking. |

The split follows a *Functional Core, Imperative Shell* discipline: the pure
logic carries the proofs, and the I/O layer sits strictly under
`internal/shell/`. See [`docs/architecture.md`](docs/architecture.md).

## What is actually checked

`go run ./tools/verify` runs every verification check and reports any skipped
check as `SKIP` rather than omitting it:

```bash
go run ./tools/verify            # everything (12 passed, 0 failed, 0 skipped)
go run ./tools/verify -list      # what would run
go run ./tools/verify -tier 1    # one tier
go run ./tools/verify -name z3-id-mapping
go run ./tools/verify -v         # stream tool output
```

For full race-enabled tests including real GDB end-to-end tests:

```bash
go test -race ./internal/...
go build ./cmd/mcp-dap-router ./cmd/dapctl
```

## Layout

```
spec/lifecycle/     TLA+ router lifecycle model: spawn, crash, dispatch, pump
spec/boundary/      TLA+ response-custody model: the shared-read-stream defect
verify/z3/          The Z3 proof of the ID translation, and its method notes
internal/core/      Pure allocator (zero I/O, zero locks) proved by Tier 2
internal/contract/  Conformance bridge: embeds core.json and asserts internal/core
internal/protocol/  Generated DAP 1.71.0 types (232 types) and dispatch tables
internal/shell/
  dapwire/          Content-Length framing & typed envelope codec
  adapter/          GDB, LLDB, Delve, Python (debugpy), Node/TS (js-debug), Bun (bun-dap), Bash, .NET, and Pipe backends
  router/           Atomic pending[seq] custody router & multi-server supervisor
  workflow/         Shared macro-operations, VirtualID mapping, source snippets, restart, FlexInt
  mcp/              Thin MCP server (23 tools, 2 prompts) with Code Mode schemas & ownership
  daemon/           Unix-socket JSON-RPC 2.0 server, client, and auto-spawn helper (unix)
cmd/mcp-dap-router/ Single binary: MCP stdio (default) or --daemon mode (unix)
cmd/dapctl/         Thin CLI frontend driving the shared daemon socket (unix)
skills/dapctl/      Zero-context-tax SKILL.md for shell-capable agents
testdata/c/         Minimal C fixtures for real GDB single/multi-session E2E tests
testdata/go/        Minimal Go fixture for live Delve E2E tests
testdata/dotnet/    Minimal .NET 10 fixture for live netcoredbg & polyglot E2E tests
testdata/bash/      Minimal Bash fixture for Bash workflow & live adapter tests
tools/verify/       The verification driver
tools/gen-dap-*     Schema-to-Go generators
schema/             Pinned upstream schemas, with checksums
bin/                Vendored TLC and Apalache (git-ignored; see CONTRIBUTING.md)
```

## Installation

Unix platforms (`linux`/`darwin`, `amd64`/`arm64`) are supported for v0.1.x.

### Quick install (Linux / macOS)

Downloads the latest release tarball, verifies `SHA256SUMS`, installs
`mcp-dap-router` and `dapctl` into `~/.local/bin`, and symlinks the `dapctl`
skill for detected OpenCode, Gemini, and `.agents` directories:

```bash
curl -fsSL https://raw.githubusercontent.com/pngdeity/mcp-dap-router/main/scripts/install.sh | sh
```

### GitHub releases (recommended)

Download the archive for your OS/arch and `SHA256SUMS` from the
[Releases](https://github.com/pngdeity/mcp-dap-router/releases) page, verify the
checksum, and extract `mcp-dap-router`, `dapctl`, and `skills/dapctl/SKILL.md`:

```bash
sha256sum -c --ignore-missing SHA256SUMS
tar -xzf mcp-dap-router_<version>_<os>_<arch>.tar.gz
install -m 0755 mcp-dap-router_<version>_<os>_<arch>/mcp-dap-router ~/.local/bin/
install -m 0755 mcp-dap-router_<version>_<os>_<arch>/dapctl ~/.local/bin/
```

### Homebrew formula

Each GitHub Release attaches a rendered `mcp-dap-router.rb` formula with pinned
SHA256 checksums:

```bash
curl -fsSLO https://github.com/pngdeity/mcp-dap-router/releases/download/v0.1.0/mcp-dap-router.rb
brew install ./mcp-dap-router.rb
```

### Go install (from source)

```bash
go install github.com/pngdeity/mcp-dap-router/cmd/mcp-dap-router@v0.1.0
go install github.com/pngdeity/mcp-dap-router/cmd/dapctl@v0.1.0
```

### Verify installed debug adapters

Debug adapters (`gdb`, `lldb-dap`, `dlv`, `debugpy`, `vscode-js-debug`,
`netcoredbg`, `shell-debug-adapter`) are external dependencies. Run the
preflight check (no daemon required):

```bash
dapctl adapters
dapctl version
mcp-dap-router --version
```

### MCP client config

```json
{
  "mcpServers": {
    "mcp-dap-router": {
      "command": "mcp-dap-router"
    }
  }
}
```

## Frontends

### MCP stdio server (`mcp-dap-router`)

Exposes 23 tools (`debug_launch`, `debug_attach`, `debug_core`, `debug_sessions`,
`debug_adapters`, `debug_context`, `debug_variables`, `debug_step`,
`debug_continue`, `debug_pause`, `debug_evaluate`, `debug_breakpoint`,
`debug_set_variable`, `debug_info`, `debug_source`,
`debug_exception_breakpoints`, `debug_exception_info`, `debug_disassemble`,
`debug_data_breakpoint_info`, `debug_data_breakpoints`, `debug_read_memory`,
`debug_restart`, `debug_stop`) and 2 prompts (`debug-session`,
`debug-polyglot`). Every tool publishes JSON `inputSchema` and `outputSchema`,
returns typed `structuredContent` alongside formatted `TextContent` (for Code
Mode hosts and chat-mode clients alike), and carries accurate
`ToolAnnotations`. The server enforces per-`ServerSession` ownership (including
child sessions spawned via `startDebugging` reverse requests) and forwards
adapter events as sanitized `notifications/dap/event` frames through a
write-serialized `mcp.Connection` wrapper.

### Daemon + `dapctl` CLI

`dapctl launch`, `attach`, and `core` automatically spawn the detached
Unix-socket daemon (`0600`) when no socket is listening (opt out with
`--no-autospawn`). See [`skills/dapctl/SKILL.md`](skills/dapctl/SKILL.md) for
zero-context-tax agent usage.

```bash
dapctl launch --debugger dotnet --mode binary --path ./app/MyApp.dll --break Program.cs:28 --full
dapctl launch --debugger gdb --mode binary --path ./prog --break main.c:30
dapctl sessions
dapctl info --session 1 --type capabilities
dapctl eval --session 1 --frame 3 --expr "sum * 2"
dapctl step --session 1 --mode over
dapctl stop --session 1
dapctl shutdown
```

Full subcommand set: `adapters`, `version`, `launch`, `attach`, `core`,
`sessions`, `context`, `vars`, `step`, `continue`, `pause`, `eval`, `bp`,
`set-var`, `info`, `source`, `exception-bp`, `exception-info`, `disassemble`,
`data-bp-info`, `data-bp`, `read-memory`, `restart`, `stop`, `shutdown`,
`daemon`.

`launch` accepts repeatable `--env KEY=VALUE` overrides (preserving inherited
process environment on GDB), `attach` accepts local `--pid` or remote
`--host`/`--port`/`--target`, and `bp` supports `--condition`,
`--hit-condition`, and `--log-message` (capability-gated).

Client-side path flags resolve against the caller's cwd (or `--cwd` on
`launch`), RPC calls default to `--timeout 60s`, and Unix (`linux`/`darwin`)
platforms are targeted until after v1.0.

Every ID crossing either frontend boundary (including `notifications/dap/event`
bodies) is a `core.VirtualID`. Stale handles from superseded epochs return
`core.ErrStaleEpoch` distinctly from `core.ErrUnknownID`.

## Known limitations

- **`lifecycle-clean` & `lifecycle-apalache` bounds:** TLC checks all safety
  invariants and `OutboxDrains` exhaustively at
  `MaxServers = 2, MaxHandles = 2, MaxRequests = 1`. Apalache checks safety
  symbolically at `MaxServers = 2, MaxHandles = 2, MaxRequests = 2` up to length
  6.
- **Tier 3 is tested, not proved:** Generated `dap.*Arguments` structs,
  `dispatch.gen.go`, and the race/custody/isolation/E2E test suite narrow the
  model-to-code gap, but TLC/Apalache check the TLA+ models rather than the Go
  runtime directly.
- **Tier 2 bounds:** The Z3 transition-system proof covers the pure
  counter-and-map algebra, not concurrency (see [`verify/z3/README.md`](verify/z3/README.md)).

## Documentation

| Document                                       | Covers                                                                   |
| ---------------------------------------------- | ------------------------------------------------------------------------ |
| [`docs/architecture.md`](docs/architecture.md) | The core/shell split, trust boundaries, why the tiers divide as they do. |
| [`docs/verification.md`](docs/verification.md) | Running each tier by hand; what each does and does not prove.            |
| [`docs/tiers.md`](docs/tiers.md)               | Per-tier status.                                                         |
| [`CONTRIBUTING.md`](CONTRIBUTING.md)           | Toolchain setup, and notes for anyone editing the models.                |
| [`TASKS.md`](TASKS.md)                         | Remaining future work.                                                   |
| [`verify/z3/README.md`](verify/z3/README.md)   | The Tier 2 proof method, its domain, its negative controls.              |

## License

Apache License 2.0. See [`LICENSE`](LICENSE).
