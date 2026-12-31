---
name: dapctl
description: Interactive, multi-session polyglot debugging (.NET/C#, C/C++/GDB & LLDB, Go/Delve, Python/debugpy, Node.js/TypeScript, Bun/bun-dap, Bash) using mcp-dap-router via the zero-context-tax dapctl CLI.
---

# `dapctl` — interactive DAP debugging

Use `dapctl` when you need stateful interactive stepping, live process attach, non-CLI runtimes (`.NET` via `netcoredbg`), or simultaneous multi-process/polyglot debugging. For simple one-shot native checks, prefer failing tests, logs, or `gdb -batch`.

## Core rules

- **Preflight first:** Run `dapctl adapters` (no daemon required) to see which local backends are installed and ready, with paths, versions, and install hints.
- **Auto-spawn:** `launch`, `attach`, and `core` automatically start the detached Unix-socket daemon (`0600`) when no socket is listening. Pass `--no-autospawn` if you want to fail fast instead.
- **VirtualIDs only:** Every `sessionId`, `threadId`, `frameId`, `variablesReference`, `sourceReference`, and breakpoint ID returned by `dapctl` is virtualized and epoch-scoped. Always pass those IDs back verbatim.
- **JSON piping:** Pass `--json` and pipe through `jq` to extract fields cleanly without flooding context.
- **Capabilities first:** Run `dapctl info --session <id> --type capabilities` before calling `exception-bp`, `exception-info`, `disassemble`, `data-bp-info`, `data-bp`, `read-memory`, or conditional/hit-count/logpoint `bp` flags.
- **Env & remote attach:** Pass repeatable `--env KEY=VALUE` on `launch` (GDB preserves inherited process env), or attach remotely with `--host`, `--port`, or `--target` on `attach`.
- **Breakpoints & watchpoints:** `bp` accepts `--condition`, `--hit-condition`, and `--log-message`. Use `data-bp-info` then `data-bp --data-id <id> --access-type write` (or `--clear`) for watchpoints, and `read-memory --memory-ref <ref> --count <n>` for hex+ASCII dumps.
- **Virtual sources:** Use `dapctl source --session <id> --source-ref <src> [--start-line N --line-count M]` to inspect generated/in-memory code, and `bp --source-ref <src> --lines N` to set breakpoints inside it.
- **Relative paths & timeouts:** `launch`, `attach`, `core`, and `bp` resolve relative paths against your caller cwd (override with `--cwd` on `launch`), and RPC calls default to `--timeout 60s`.
- **Nested inspection & restart:** Use `dapctl vars --session <id> --ref <ref>` to expand `[ref N]` structs/arrays/objects, and `dapctl restart --session <id>` to relaunch in place (bumping the epoch so prior handles fail with `ErrStaleEpoch`).
- **Clean up:** Call `dapctl stop --session <id>` per session and `dapctl shutdown` when done.

## Single-session `.NET` example

```bash
dotnet build -c Debug -o /tmp/app ./MyApp.csproj
dapctl launch --debugger dotnet --mode binary --path /tmp/app/MyApp.dll \
  --break "$PWD/Program.cs:28" --full
dapctl eval --session 1 --frame <frameId> --expr "sum * 2"
dapctl step --session 1 --mode over
dapctl continue --session 1
dapctl stop --session 1
```

## Polyglot multi-session example (C/GDB + `.NET`/netcoredbg)

```bash
C_JSON=$(dapctl launch --debugger gdb --mode binary --path ./worker --break "$PWD/worker.c:30" --json)
CS_JSON=$(dapctl launch --debugger dotnet --mode binary --path /tmp/app/MyApp.dll --break "$PWD/Program.cs:28" --json)
dapctl sessions
dapctl eval --session "$(jq -r .sessionId <<<"$C_JSON")" --frame "$(jq -r .topFrame.id <<<"$C_JSON")" --expr "local.x"
dapctl eval --session "$(jq -r .sessionId <<<"$CS_JSON")" --frame "$(jq -r .topFrame.id <<<"$CS_JSON")" --expr "product"
dapctl stop --session "$(jq -r .sessionId <<<"$C_JSON")"
# Session 2 (.NET) remains live and unaffected.
dapctl stop --session "$(jq -r .sessionId <<<"$CS_JSON")"
dapctl shutdown
```

## Bun (`bun test`) example

```bash
dapctl launch --debugger bun --mode test --cwd "$PWD" \
  --path src/example.test.ts --break src/example.ts:42 --full --json
dapctl eval --session 1 --frame <frameId> --expr "used"
dapctl step --session 1 --mode over --full
dapctl continue --session 1
dapctl stop --session 1
```

## Subcommands

`adapters`, `version`, `launch`, `attach`, `core`, `sessions`, `context`, `vars`, `step`, `continue`, `pause`, `eval`, `bp`, `set-var`, `info`, `source`, `exception-bp`, `exception-info`, `disassemble`, `data-bp-info`, `data-bp`, `read-memory`, `restart`, `stop`, `shutdown`, `daemon`.
