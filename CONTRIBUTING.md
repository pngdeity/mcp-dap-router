# Contributing

## Prerequisites

| Tool  | Version used here | Needed for                                                |
| ----- | ----------------- | --------------------------------------------------------- |
| Go    | 1.27.1            | Tier 0, and the verification driver itself                |
| JDK   | 25                | Tier 1 (TLC and Apalache are Java programs)               |
| `uv`  | 0.12.20           | Tier 2 (supplies `z3-solver` on demand)                   |
| `git` | any               | `tools/verify` locates the repo root with `git rev-parse` |

`z3-solver` is **not** a prerequisite: the driver invokes `uv run --with z3-solver`,
which resolves it into a throwaway environment. `uv` must be on `PATH`, but
nothing needs installing into a virtualenv.

There is no `npm`, `pip`, or system package manager step. Nothing here should be
installed system-wide.

## Getting the toolchain

`bin/` is **gitignored** — the jars are large and re-fetchable, so they are not
in history. A fresh clone has no `bin/` and Tier 1 will not run until you
create it. `schema/SHA256SUMS` pins the checksums, so the absence of these
binaries from history is verifiable rather than a trust gap.

```bash
cd "$(git rev-parse --show-toplevel)"
mkdir -p bin

# TLC / SANY (TLA+ tools), ~2.2 MB
curl -fsSL -o bin/tla2tools.jar \
  https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar

# Apalache (symbolic model checker), ~183 MB compressed
curl -fsSL -o /tmp/apalache.tgz \
  https://github.com/apalache-mc/apalache/releases/download/v0.62.2/apalache.tgz
tar xzf /tmp/apalache.tgz -C bin && rm /tmp/apalache.tgz

# netcoredbg (.NET / C# DAP adapter), optional for live .NET E2E tests
curl -fsSL -o /tmp/netcoredbg-linux-amd64.tar.gz \
  https://github.com/Samsung/netcoredbg/releases/download/3.2.0-1092/netcoredbg-linux-amd64.tar.gz
# sha256: 080eb3b2d2152465f599d3b33d1ee6e747794e11cc0a3773ec689f5e5f2c5afa
tar -xzf /tmp/netcoredbg-linux-amd64.tar.gz -C bin && rm /tmp/netcoredbg-linux-amd64.tar.gz
```

Then verify what you got:

```bash
sha256sum bin/tla2tools.jar
# 936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88

java -cp bin/tla2tools.jar tlc2.TLC -help | rg 'Version'   # expect TLC 2.19
./bin/apalache/bin/apalache-mc version                     # expect 0.62.2
```

The `tla2tools.jar` checksum is also recorded in `schema/SHA256SUMS`. Apalache
is not yet pinned there; if you rely on it, add its checksum.

Only TLC is needed to run the checks the driver performs today. Apalache is
installed for symbolic checking, but the modules in `spec/` currently lack the
`VARIABLE` type annotations it requires, so it will refuse them as-is.

### The mandatory `JDK_JAVA_OPTIONS` override

Every JVM invocation in this repository must override `JDK_JAVA_OPTIONS`:

```bash
export JDK_JAVA_OPTIONS="-Djava.util.prefs.userRoot=${HOME}/.config/java"
```

The inherited value on this host sets `-XX:+UseG1GC`, which conflicts with
TLC's own `-XX:+UseParallelGC` request. Without the override the JVM aborts
with "Multiple garbage collectors selected" before TLC starts — a failure that
looks nothing like a model problem, so it is worth recognising.

## Running the checks

```
go run ./tools/verify            # everything
go run ./tools/verify -list      # list checks, run nothing
go run ./tools/verify -tier 1    # one tier
go run ./tools/verify -name z3-id-mapping
go run ./tools/verify -v         # stream tool output
```

The driver is the single entry point. `go run` builds it, so there is nothing
to install for the driver itself — but it shells out to `java` and `uv`, which
must be present for the tiers that need them. A filtered run reports skipped
checks as `SKIP` rather than omitting them.

Individual commands, and what each tier does and does not prove, are in
`docs/verification.md`.

## Notes for anyone editing the models

- **Do not pass `-cleanup` to TLC.** It deletes the state directory at the
  *start* of a run, so overlapping runs destroy each other and die with "TLC
  threw an unexpected exception" — a failure that mimics a broken model.
  Delete `spec/*/states` yourself, once, up front.
- **Every invariant needs a negative control.** An invariant with no control
  that asserts its negation against a deliberately broken model is not
  evidence. See the "negative-control discipline" section of
  `docs/verification.md`.
- **State counts drift.** TLC's exploration order affects the generated count,
  so the expected verdict matters and the state number is informational. If you
  see a different count from the one in `docs/`, check the verdict first.
- `spec/lifecycle/DapLifecycle.cfg` checks cleanly with `OutboxDrains` enabled
  at `MaxServers=2, MaxHandles=2, MaxRequests=1`; larger request bounds require
  symbolic checking. See `TASKS.md`.

## Scope

This repository was assembled from two independent lines of formalisation that
converged on the same system:

- `spec/boundary/` — response custody at the MCP/DAP boundary
- `spec/lifecycle/` — the DAP session lifecycle and the multiplexing router

They stay separate because they model different things and are checked
independently; see `docs/architecture.md` for the split and `docs/README.md`
for the map.
