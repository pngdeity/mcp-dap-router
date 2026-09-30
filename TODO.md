# TODO

Open work. Completed work is described in `docs/tiers.md`, not kept here — a
closed item's value is its summary, which that document already carries.

## Blocked on other work in flight

- **Lifecycle model does not currently check clean, and cannot yet be checked.**
  The `lifecycle-clean` check is registered as SKIP in the verification driver,
  with the reason, so it stays visible. `DapLifecycle.cfg` names a
  `SPECIFICATION`, a settled constant set, and six safety invariants, all of
  which hold. The blocker is the `PROPERTIES OutboxDrains` liveness check:
  with it enabled, TLC's exhaustive search does not terminate — a run was
  stopped after passing 61M states generated / 7.4M distinct with the queue
  still growing. That is state-space growth, not slow convergence; the
  safety-only portion is cheap.

  The property itself is the right one. `OutboxDrains` is the router-side
  commitment — a token the router has *accepted* leaves the outbox — and it is
  true: whenever a token is in the outbox, `Pump(t) \/ PumpStale(t)` is enabled,
  so the model's `WF` fires it. The earlier `OutboxEventuallyDrains`, framed
  over `DOMAIN inflight`, was false for an unrelated reason: if the adapter
  never answers, `DAPRespond` is never enabled and no fairness can help, so
  that formulation conflated "the adapter is slow" with "the router wedged".
  Both are now documented in the model beside the definitions.

  The boundary model in the same tier passes all four of its runs.
  *Done when:* the liveness check completes within a bounded run — by reducing
  `MaxRequests`/`MaxServers`, adding a `CONSTRAINT`, or adopting Apalache for
  the temporal property — and `go run ./tools/verify -name lifecycle-clean`
  passes.

## Next: the imperative shell (Tier 3)

`internal/shell` is empty. Everything below depends on the internal API notes
in `docs/architecture.md` and on the generated DAP types in
`internal/protocol/dap`, both of which are in place.

- **Central connection.** Wrap the vendored MCP SDK's connection so the server
  can write notifications it does not natively support. The SDK exposes no
  server-side `SendNotification` and `AddSendingCustomMethod` exists only on
  `*Client`, so `notifications/dap/event` cannot be emitted through the public
  surface. The workaround is a custom `Connection` wrapper delegating to the
  SDK-internal connection, plus our own JSON-RPC write mutex. This is a real
  design risk, not a papercut: it is the one place the shell cannot rely on the
  SDK, and it needs a test that the wrapper's write path is serialised.
  *Done when:* a `notifications/dap/event` reaches a connected MCP client, and
  a concurrency test shows interleaved writes never corrupt a frame.

- **Adapter supervisor.** Spawn and reap DAP adapter processes, own their
  stdio, and drive `AllocServer` / `ReleaseServer` / `BumpEpoch` on the core
  table as adapters start, die, and restart. Crash and hang must both be
  handled: a crash is a process exit, a hang is an unresponsive adapter that
  only a timeout detects.
  *Done when:* an adapter killed mid-request leaves the router able to serve
  other adapters, and its handles report `ErrStaleEpoch` rather than resolving.

- **Session-explicit core API.** The SDK does not inject the calling
  `ServerSession` into a tool handler's context (`toolContextKey` is
  unexported, and there is no exported `ToolFromContext`), so the core API must
  take the session as an explicit argument rather than reading it from a
  context. Settle this signature before writing handlers, because it determines
  every handler's shape.
  *Done when:* the routing entry point's signature makes the session an
  explicit parameter and a handler can identify its caller.

- **MCP tool surface.** Expose the DAP operations the handoff's examples name
  (`evaluate`, `step`, plus initialize/attach/launch plumbing) as tools, routing
  every id through the core rather than passing DAP ids to the client.
  *Done when:* a client can launch an adapter, set a breakpoint, hit it, and
  evaluate in a frame, with every id the client sees being a `VirtualID`.

## The custody defect

`spec/boundary` proves a defect in the design the shell is about to implement:
the shared DAP client matches responses to requests by sequence number, but a
handler's awaited sequence lives on the Go call stack and is invisible to the
next handler. The model shows the defect is reachable and that the stated fix
makes it unreachable.

- **Implement the fix the boundary model describes**, and add a regression test
  that fails against a naive handler. The model names the specific shape:
  a handler that sends a request and discards the sequence without awaiting it
  leaves an orphan the next handler can consume.
  *Done when:* the regression test fails on the pre-fix handler and passes on
  the fixed one.

## Deferred

- **Re-check the Tier 2 control set after any change to `ids.go`.** The
  contract test asserts that the proof's constants match the implementation. If
  a change alters the allocator's *mechanism* rather than its constants, the
  conformance test may still pass while the proof becomes about a different
  algorithm. Re-run the script and re-derive, do not regenerate.
- **`Table.graveyard` growth.** Tombstones are dropped when a server is
  released, so the map is bounded by the number of restarts of live servers.
  This is fine at the current `MaxServers`; revisit if the server bound grows
  substantially.
- **Apalache.** Vendored at `bin/apalache/` but not wired into the verification
  driver. It would check the lifecycle model symbolically rather than by
  enumeration, which is what the current state-space growth suggests is needed.
  Decide whether to adopt it after the lifecycle model's bounds are settled.

## Repository hygiene

- **The verification driver was rewritten from shell to Go.** `verify.sh` is
  gone; the entry point is `go run ./tools/verify`. It takes `-list` to show the
  checks without running them, `-tier N` and `-name N` to run a subset, and `-v`
  to stream tool output. Each check is a table entry declaring its name, tier,
  description and expected output, so what counts as a pass is data in one place
  rather than a `grep` literal at each call site. A filtered run reports
  unselected checks as `SKIP` rather than omitting them, and exits 2 when every
  selected check was skipped, so a partial run cannot be mistaken for a full one.
  Current state: 8 passed, 0 failed, 1 skipped (the lifecycle model).

  Two bugs found while building it, both recorded here because they are easy to
  reintroduce:

  * **A negative control exits non-zero when it succeeds.** TLC exits 12 on an
    invariant violation, so a control doing its job looks to a shell script like
    a crash. The driver asserts a non-zero exit *and* the named invariant for
    controls, and the inverse for clean checks. Requiring exit zero for every
    check silently failed both of the boundary model's controls while their
    output plainly showed them firing.
  * **`-cleanup` races concurrent runs.** TLC deletes its state directory at the
    *start* of a run under that flag, so two overlapping checks of the same
    model destroy each other's state and die with "TLC threw an unexpected
    exception" — indistinguishable from a broken model. This was hit live while
    another agent edited `spec/boundary`. The flag is gone; the driver clears
    `spec/*/states` once up front instead. `docs/verification.md` repeats the
    warning for anyone invoking TLC by hand.

  The lifecycle check is registered as `SKIP` with its reason inline, not as a
  failing check: `DapLifecycle.cfg` cannot currently be checked, and a driver
  that fails on every run trains people to ignore it.
- **Nothing is committed yet.** The working tree has no commits and two agents
  are writing to the repository concurrently. The first commit should follow
  the other agent's work settling. The index was also stale — a 2.2MB jar was
  staged under `schema/tla/` after the live copy had been relocated to `bin/`;
  that entry has been unstaged, and the directory itself has since been deleted
  (see the duplicated-jar item below), so there is nothing left for the index to
  re-add.
- **Duplicated jars — resolved.** `bin/tla2tools.jar` and
  `schema/tla/tla2tools.jar` were byte-identical 2.2MB copies (both hashed to
  `936a2620…`). The `schema/tla/` copy was deleted and the pin in
  `schema/SHA256SUMS` repointed to `../bin/tla2tools.jar`, which is the copy the
  verification driver reads. `sha256sum -c` passes for all four pinned inputs.
  No `.gitignore` rule protects that path any more and none is needed: the
  directory is gone, and a rule for a path that cannot exist is worse than no
  rule, because it hides a genuine re-introduction.
