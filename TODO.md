# TODO

Open future work. Completed Tiers 0–3 work is recorded in
[`docs/tiers.md`](docs/tiers.md).

## Future / optional

- **Apalache symbolic check for `spec/lifecycle`:** Apalache is vendored at
  `bin/apalache/` but not yet wired into `tools/verify`. Wiring it would allow
  checking `DapLifecycle.tla` at larger `MaxRequests` bounds symbolically
  beyond TLC's explicit-state bound (`MaxServers=2, MaxHandles=2, MaxRequests=1`).
- **Additional non-CLI DAP adapters:** Add adapters whose native CLI debuggers
  are weak or absent (e.g., `netcoredbg` for .NET, `vscode-js-debug` for
  Node.js/TypeScript) behind `internal/shell/adapter.Backend`.
- **Auto-spawn daemon mode in `dapctl`:** Optionally start
  `mcp-dap-router --daemon` automatically when `dapctl launch` cannot connect to
  an existing socket.
- **Exception breakpoints & disassembly tools:** Expose `setExceptionBreakpoints`,
  `exceptionInfo`, and `disassemble` through `internal/shell/workflow`,
  `internal/shell/mcp`, and `cmd/dapctl` (capability-gated).
- **Re-check the Tier 2 control set after any change to `ids.go`:** If a change
  alters the allocator's *mechanism* rather than its constants, re-run
  `verify/z3/id_mapping.py` and re-derive the theorem rather than only
  regenerating `core.json`.
- **`Table.graveyard` growth:** Tombstones are dropped when a server is released,
  so the map stays bounded by restarts of live servers. Revisit only if long-lived
  sessions restart thousands of times without release.
