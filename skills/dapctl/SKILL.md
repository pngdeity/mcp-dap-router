---
name: dapctl
description: One-shot DAP state snapshots (`dapctl probe`) and interactive debugging (.NET/C#, Java/Kotlin/JVM via JDWP, C/C++/GDB & LLDB, Go/Delve, Python/debugpy, Node.js/TypeScript, Bun/bun-dap, Bash) via mcp-dap-router.
---

# `dapctl` — one-shot and interactive DAP debugging

Prefer failing tests, logs, or targeted assertions for ordinary logic bugs.
Reach for `dapctl` when you need runtime state from a compiled binary, a tight
loop with a conditional breakpoint, a live process attach, a post-mortem core
dump, or a managed runtime without a standalone debug CLI (`.NET` via
`netcoredbg`, Bun via `bun-dap`, Java/Kotlin/JVM via standalone `jdwp-dap`
without `jdt.ls`).

## Start with `dapctl probe`

For single-stop inspection, use `dapctl probe` first. It runs in-process (no
daemon spawned), bounds frames and variables, evaluates optional `--expr`
expressions at the stop, and always stops or detaches before exiting:

```bash
# Conditional breakpoint in a compiled C loop
dapctl probe --debugger gdb --mode binary --path ./loop \
  --break "$PWD/loop.c:5" --condition "i == 42" --expr i --expr acc --json

# Source-mapped TypeScript breakpoint inside `bun test`
dapctl probe --debugger bun --mode test --cwd "$PWD" \
  --path src/example.test.ts --break src/example.ts:42 --expr used --json

# Attach to a live process, select a caller frame, evaluate an expression, and detach cleanly
dapctl probe --debugger gdb --pid 12345 --stop-on-entry --frame-name wait_loop --expr "(char*)secret_token" --json

# Attach to a JVM started with -agentlib:jdwp=... (no jdt.ls; read-only dotted paths)
dapctl probe --debugger java --host 127.0.0.1 --port 5005 \
  --break "$PWD/App.java:42" --expr order.items[0].code --json
```

Use interactive daemon commands (`launch`, `attach`, `core`, `step`, `continue`,
`vars`, `eval`, `stop`, `shutdown`) only when you need multi-step exploration.

## Core rules

- **Preflight first:** Run `dapctl adapters` (no daemon required) to see which local backends are installed and ready, with paths, versions, and install hints.
- **Auto-spawn:** Interactive `launch`, `attach`, and `core` automatically start the detached Unix-socket daemon (`0600`) when no socket is listening. Pass `--no-autospawn` if you want to fail fast instead. `probe` runs in-process unless `--socket` is passed.
- **ID semantics:** `sessionId` is a `core.ServerID` (stable across `restart`). `threadId`, `frameId`, `variablesReference`, `sourceReference`, and breakpoint IDs are virtualized `core.VirtualID`s scoped to the session's `epoch`. Always pass returned IDs back verbatim.
- **JSON piping:** Pass `--json` and pipe through `jq` to extract fields cleanly without flooding context.
- **Capabilities first:** Run `dapctl info --session <id> --type capabilities` before calling `exception-bp`, `exception-info`, `disassemble`, `data-bp-info`, `data-bp`, `read-memory`, or conditional/hit-count/logpoint `bp` flags.
- **Env & remote attach:** Pass repeatable `--env KEY=VALUE` on `launch`/`probe` (GDB preserves inherited process env), or attach remotely with `--host`, `--port`, or `--target` on `attach`/`probe`.
- **Breakpoints & watchpoints:** `bp` accepts `--condition`, `--hit-condition`, and `--log-message`. Use `data-bp-info` then `data-bp --data-id <id> --access-type write` (or `--clear`) for watchpoints, and `read-memory --memory-ref <ref> --count <n>` for hex+ASCII dumps.
- **Virtual sources:** Use `dapctl source --session <id> --source-ref <src> [--start-line N --line-count M]` to inspect generated/in-memory code, and `bp --source-ref <src> --lines N` to set breakpoints inside it.
- **Relative paths & timeouts:** `probe`, `launch`, `attach`, `core`, and `bp` resolve relative paths against your caller cwd (override with `--cwd` on `probe`/`launch`). RPC calls default to `--timeout 60s` and propagate client deadlines into the daemon.
- **Nested inspection & restart:** Use `dapctl vars --session <id> --ref <ref>` to expand `[ref N]` structs/arrays/objects, and `dapctl restart --session <id>` to relaunch in place (bumping the epoch so prior handles fail with `ErrStaleEpoch`).
- **Clean up:** For interactive sessions, call `dapctl stop --session <id>` per session and `dapctl shutdown` when done.

## Interactive `.NET` example

```bash
dotnet build -c Debug -o /tmp/app ./MyApp.csproj
dapctl launch --debugger dotnet --mode binary --path /tmp/app/MyApp.dll \
  --break "$PWD/Program.cs:28" --full
dapctl eval --session 1 --frame <frameId> --expr "sum * 2"
dapctl step --session 1 --mode over
dapctl continue --session 1
dapctl stop --session 1
```

## Multi-session example (C/GDB + `.NET`/netcoredbg)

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

## Subcommands

`probe`, `adapters`, `version`, `launch`, `attach`, `core`, `sessions`, `context`, `vars`, `step`, `continue`, `pause`, `eval`, `bp`, `set-var`, `info`, `source`, `exception-bp`, `exception-info`, `disassemble`, `data-bp-info`, `data-bp`, `read-memory`, `restart`, `stop`, `shutdown`, `daemon`.
