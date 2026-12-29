# mcp-dap-router

A formally guided, multi-session Debug Adapter Protocol (DAP) router with two
thin frontends sharing one verified core and imperative shell:

- **`cmd/mcp-dap-router`** — MCP stdio server (with serialized
  `notifications/dap/event` emission) and `--daemon --socket <path>` mode.
- **`cmd/dapctl`** — zero-context-tax Unix-socket CLI client for shell-capable
  agents and human terminal workflows.

The router's concurrency and identity logic is **specified and machine-checked**
in three tiers, each with a different tool and a different guarantee.

**Status: Tiers 0–3 are implemented and passing.** Per-tier detail is in
[`docs/tiers.md`](docs/tiers.md).

## The three tiers

| Tier | Subject                        | Method                                             | What it proves                                                                                                                                                                             |
| ---- | ------------------------------ | -------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| 0    | Module scaffold & shell        | `go build`, `go test`                              | The module, router, workflow, MCP/daemon frontends, and tests compile and pass (including real GDB E2E).                                                                                   |
| 1    | Lifecycle and response custody | TLA+, model-checked by TLC                         | No deadlock or lost-response race across spawning, crashing, and terminating adapters (`CrossServerIsolation`, `OutboxDrains`); no seq-blind response misrouting (`BoundaryCustodyFixed`). |
| 2    | The ID translation core        | Z3 (SMT)                                           | `(ServerID, DAP_ID) -> VirtualID` is injective and exactly reversible over the full int32 DAP id domain, for all four id kinds, across the whole server space.                             |
| 3    | The imperative shell           | Schema-generated DAP 1.71.0 types + race/E2E tests | Exhaustive types constrain shape (with pointer optional scalars so `frameId: 0` serializes); tests verify runtime isolation, custody, timeouts, and serialization.                         |

The split follows a *Functional Core, Imperative Shell* discipline: the pure
logic carries the proofs, and the I/O layer sits strictly under
`internal/shell/`. See [`docs/architecture.md`](docs/architecture.md).

## What is actually checked

`go run ./tools/verify` runs every formal-verification check and reports any
skipped check as `SKIP` rather than omitting it:

```bash
go run ./tools/verify            # everything (9 passed, 0 failed, 0 skipped)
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
  adapter/          GDB (14+/16+/18+), Delve, Bash, .NET (netcoredbg), and Pipe backends
  router/           Atomic pending[seq] custody router & multi-server supervisor
  workflow/         Shared macro-operations, VirtualID mapping, FlexInt, formatting
  mcp/              Thin MCP server (16 tools, 2 prompts) with SerializedConn notifications
  daemon/           Unix-socket JSON-RPC 2.0 server, client, and auto-spawn helper
cmd/mcp-dap-router/ Single binary: MCP stdio (default) or --daemon mode
cmd/dapctl/         Thin CLI frontend driving the shared daemon socket
skills/dapctl/      Zero-context-tax SKILL.md for shell-capable agents
testdata/c/         Minimal C fixtures for real GDB single/multi-session E2E tests
testdata/dotnet/    Minimal .NET 10 fixture for live netcoredbg & polyglot E2E tests
testdata/bash/      Minimal Bash fixture for Bash workflow & live adapter tests
tools/verify/       The verification driver
tools/gen-dap-*     Schema-to-Go generators
schema/             Pinned upstream schemas, with checksums
bin/                Vendored TLC and Apalache (git-ignored; see CONTRIBUTING.md)
```

## Frontends

### MCP stdio server (`mcp-dap-router`)

Exposes 16 tools (`debug_launch`, `debug_attach`, `debug_core`, `debug_sessions`,
`debug_context`, `debug_step`, `debug_continue`, `debug_pause`,
`debug_evaluate`, `debug_breakpoint`, `debug_set_variable`, `debug_info`,
`debug_exception_breakpoints`, `debug_exception_info`, `debug_disassemble`,
`debug_stop`) and 2 prompts (`debug-session`, `debug-polyglot`), forwarding
adapter events as `notifications/dap/event` through a write-serialized
`mcp.Connection` wrapper.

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

Full subcommand set: `launch`, `attach`, `core`, `sessions`, `context`, `step`,
`continue`, `pause`, `eval`, `bp`, `set-var`, `info`, `exception-bp`,
`exception-info`, `disassemble`, `stop`, `shutdown`, `daemon`.

Every ID crossing either frontend boundary is a `core.VirtualID`. Stale handles
from superseded epochs return `core.ErrStaleEpoch` distinctly from
`core.ErrUnknownID`.

## Known limitations

- **`lifecycle-clean` bounds:** TLC verifies all six safety invariants and
  `OutboxDrains` exhaustively at `MaxServers = 2, MaxHandles = 2, MaxRequests = 1`
  (199,547 states, ~4.5s). Larger request bounds (`MaxRequests = 2`) explode
  explicit-state search; Apalache is vendored for future symbolic checking.
- **Tier 3 is not formally proved:** Generated types and the `custody_test.go`
  / `isolation_test.go` / GDB E2E suite narrow the model-to-code gap, but TLC
  checks the TLA+ models rather than the Go runtime directly.
- **Tier 2 bounds:** The Z3 proof covers the pure counter-and-map algebra, not
  concurrency (see [`verify/z3/README.md`](verify/z3/README.md)).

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
