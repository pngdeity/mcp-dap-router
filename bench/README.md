# Falsification benchmark harness

Reproducible harness for testing whether `dapctl probe` or interactive `dapctl`
stepping outperforms plain shell/test loops on stratified debugging tasks.

## Tasks (`tasks.json`)

1. **`logic-ts-offbyone`** (control): Bun/TS logic bug with a failing `bun test`.
   Expected winner: `shell` arm.
2. **`c-loop-corruption`**: Compiled C binary processing 50,000 records with a
   rare conditional state corruption at a specific record index.
3. **`live-attach-hang`**: Live C process holding a runtime-generated token in a
   local variable while blocked in a wait loop (`PR_SET_PTRACER_ANY` enabled so
   non-root `--pid` attach works under `yama.ptrace_scope=1`).
4. **`bun-closure-sourcemap`**: TypeScript module with nested closures where a
   rare state bug triggers inside a closure (inline source map via `bun-dap`).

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
