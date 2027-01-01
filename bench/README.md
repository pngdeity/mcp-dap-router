# Falsification benchmark harness

Reproducible harness for testing whether `dapctl probe` or interactive `dapctl`
stepping outperforms plain shell/test loops on stratified debugging tasks. See
[`docs/benchmark.md`](../docs/benchmark.md) for methodology, Round 1 empirical
results, fixture verification notes, and the current verdict.

## Tasks (`tasks.json`)

1. **`logic-ts-offbyone`** (control): Bun/TS logic bug with a failing `bun test`.
   Expected winner: `shell` arm.
2. **`c-loop-corruption`**: Compiled C binary running a 50,000-iteration
   non-linear xorshift/mix loop; asks for `acc` at iteration `i == 37421`.
3. **`live-attach-hang`**: Live C process holding a random per-run token read
   from stdin (source deleted; never in argv/env/disk) inside `wait_loop`
   (`PR_SET_PTRACER_ANY` enabled so non-root `--pid` attach works under
   `yama.ptrace_scope=1`).
4. **`bun-closure-sourcemap`**: TypeScript module running 5,000 iterations of a
   non-linear closure state update; asks for captured `bias` when
   `step === 3141` (inline source map via `bun-dap`).
5. **`dotnet-live-attach`**: Live `.NET 10` process (`netcoredbg`) holding a
   random stdin-fed `secretToken` inside `Tick` (no token on disk, argv, or
   env).
6. **`bun-live-attach`**: Live Bun process exposing `--inspect` over WebSocket
   (`bun-dap`) holding a random stdin-fed `secretToken` closure variable inside
   `tick`.

## Arms

- **`shell`**: Standard shell tools, tests, logs, compilers (no `dapctl`).
- **`probe`**: One-shot `dapctl probe` snapshots (in-process, auto-cleanup).
- **`interactive`**: Interactive `dapctl` daemon stepping session.

## Usage

Verify every fixture and ground-truth probe/test command with zero LLM API calls:

```bash
python3 bench/run.py --verify-fixtures
```

Inspect the exact `opencode run` commands that would execute:

```bash
python3 bench/run.py --dry-run
```

Run a live sweep (incurs LLM API cost; default model `deepseek/deepseek-flash#high`):

```bash
python3 bench/run.py --arm shell probe interactive --model deepseek/deepseek-flash#high
```

Results (JSON + Markdown scorecard) are written under `bench/results/`
(git-ignored).
