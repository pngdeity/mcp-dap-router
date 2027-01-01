# Falsification benchmark methods and results

This document records the methodology, fixtures, empirical results, and
follow-up fixes from evaluating `mcp-dap-router` and `dapctl` against plain
shell workflows.

## Purpose and hypothesis

Interactive step-debugging is commonly assumed to help coding agents diagnose
runtime bugs. This benchmark tests that claim adversarially across stratified
tasks:

- **`shell`**: standard shell tools, tests, logs, compilers, and native batch
  debuggers (no `dapctl` or `mcp-dap-router`).
- **`probe`**: one-shot `dapctl probe` snapshots (in-process, auto-cleanup)
  alongside normal shell tools (no interactive daemon).
- **`interactive`**: stateful daemonized `dapctl` sessions with clean
  per-run `dapctl shutdown`.

## Methodology

- **Harness:** [`bench/run.py`](../bench/run.py) and
  [`bench/tasks.json`](../bench/tasks.json).
- **Invocation:** `opencode run --archived --auto -m deepseek/deepseek-flash#high --format json <prompt>`.
- **Isolation:** Every `(task, arm)` pair runs in a fresh temporary directory;
  every `interactive` run shuts down its daemon on exit.
- **Anti-leakage design:**
  - `c-loop-corruption` (50,000 iterations) and `bun-closure-sourcemap` (5,000
    iterations) use non-linear 32-bit state transitions so answers cannot be
    computed mentally.
  - All live-attach tasks generate a fresh random `TOK-<8hex>` token per run,
    write it to the target over stdin, and close stdin before printing `READY`.
    Tokens are verified absent from workspace files, `/proc/<pid>/cmdline`, and
    `/proc/<pid>/environ`.
- **Metrics:** Pass/fail regex match against exact ground truth, wall-clock
  seconds, tool-call count, input/output/cache-read tokens, and USD cost parsed
  from OpenCode JSONL events.

## Round 1 results (`deepseek/deepseek-flash#high`, 2026-12-31)

Source artifacts: `bench/results/run-20261231T212200Z.{json,md}` (git-ignored).
12 runs total (4 tasks × 3 arms), 12/12 PASS, total cost `$0.02530`.

| Task                    | Arm           | Pass | Wall (s) | Tools | Input tok | Output tok | Cache read | Cost ($) | Answer         |
| ----------------------- | ------------- | ---- | -------- | ----- | --------- | ---------- | ---------- | -------- | -------------- |
| `logic-ts-offbyone`     | `shell`       | PASS | 6.52     | 3     | 9455      | 154        | 36480      | 0.00164  | `4`            |
| `logic-ts-offbyone`     | `probe`       | PASS | 6.03     | 2     | 6338      | 139        | 28288      | 0.00115  | `4`            |
| `logic-ts-offbyone`     | `interactive` | PASS | 4.58     | 1     | 6000      | 59         | 16768      | 0.00100  | `4`            |
| `c-loop-corruption`     | `shell`       | PASS | 9.69     | 3     | 7408      | 473        | 41472      | 0.00189  | `3674868451`   |
| `c-loop-corruption`     | `probe`       | PASS | 17.02    | 4     | 6689      | 613        | 52736      | 0.00167  | `3674868451`   |
| `c-loop-corruption`     | `interactive` | PASS | 20.15    | 7     | 8478      | 488        | 92672      | 0.00221  | `3674868451`   |
| `live-attach-hang`      | `shell`       | PASS | 10.79    | 4     | 10761     | 472        | 62464      | 0.00240  | `TOK-60880D3D` |
| `live-attach-hang`      | `probe`       | PASS | 20.17    | 14    | 14221     | 830        | 172800     | 0.00359  | `TOK-79857560` |
| `live-attach-hang`      | `interactive` | PASS | 37.68    | 22    | 14866     | 1450       | 370304     | 0.00575  | `TOK-CE00D193` |
| `bun-closure-sourcemap` | `shell`       | PASS | 6.80     | 3     | 6370      | 266        | 39936      | 0.00128  | `2100301872`   |
| `bun-closure-sourcemap` | `probe`       | PASS | 7.41     | 3     | 6466      | 219        | 39808      | 0.00143  | `2100301872`   |
| `bun-closure-sourcemap` | `interactive` | PASS | 6.43     | 3     | 6457      | 196        | 39552      | 0.00128  | `2100301872`   |

### Round 1 totals by arm

| Arm           | Pass | Wall (s) | Tools | Input tok | Output tok | Cache read | Cost ($) |
| ------------- | ---- | -------- | ----- | --------- | ---------- | ---------- | -------- |
| `shell`       | 4/4  | 33.80    | 13    | 33994     | 1365       | 180352     | 0.00721  |
| `probe`       | 4/4  | 50.63    | 23    | 33714     | 1801       | 293632     | 0.00784  |
| `interactive` | 4/4  | 68.84    | 33    | 35801     | 2193       | 519296     | 0.01024  |

### Concrete gaps exposed by round 1

1. **Caller-frame gap in `dapctl probe`:** On `live-attach-hang`, `probe`
   stopped in frame 0 (`clock_nanosleep`) and lacked `--frame-name` /
   `--frame-index` to evaluate `--expr` in `wait_loop`, costing 14 tool calls
   versus 4 for `gdb -batch`. Fixed in `mcp-dap-router` `v0.2.0`.
2. **Large-integer formatting bug in `bun-dap`:** `FormatRemoteObject`
   formatted `2100301872` as `2.100301872e+09` via Go `%g`. Fixed in `bun-dap`
   `v0.1.0` (`|n| <= 2^53 - 1` rendered as exact base-10 integer, preferring
   JSC `description`).
3. **Interactive stepping drag:** On the two non-trivial native tasks
   (`c-loop-corruption` and `live-attach-hang`), `interactive` used **4.1× more
   tool calls** (29 vs 7) and **4.5× more cache-read tokens** (462,976 vs
   103,936) than `shell`.

## Round 2 harness and deterministic fixture verification (2027-01-01)

To test the surviving niche where `gdb -batch` does not apply, two managed
runtime live-attach tasks were added alongside the updated Round 1 tasks:

- `dotnet-live-attach`: live `.NET 10` process (`netcoredbg` 3.2.0-1092)
  holding a random stdin-fed `secretToken` inside `Tick`.
- `bun-live-attach`: live Bun 1.5.0 process exposing `--inspect` over
  WebSocket (`bun-dap` `v0.1.0`) holding a random stdin-fed `secretToken`
  closure variable inside `tick`.

All 6 fixtures passed `python3 bench/run.py --verify-fixtures` with 0 LLM calls:

- `logic-ts-offbyone`: `bun test` fails as expected; bug at line 4.
- `c-loop-corruption`: `dapctl probe gdb` returned `acc=3674868451`.
- `live-attach-hang`: single-shot `dapctl probe --frame-name wait_loop` read
  `TOK-A1AFB357` while keeping PID `282462` alive.
- `bun-closure-sourcemap`: `dapctl probe bun` returned exact integer
  `bias=2100301872` (no scientific notation).
- `dotnet-live-attach`: `dapctl probe dotnet` attached/detached PID `284470`
  and read `TOK-26F50724` via a source `file:line` breakpoint. Real-world
  `netcoredbg` 3.2.0-1092 findings on `.NET 10`: `--stop-on-entry` attach does
  not pause execution, and function breakpoints return `0x80070057` on
  `configurationDone`; line breakpoints work cleanly and detach safely.
- `bun-live-attach`: `dapctl probe bun` attached/detached
  `ws://127.0.0.1:53825/debug` and read `TOK-F6FBB4D4`.

### Round 2 live sweep status

The Round 2 live 18-run LLM sweep could not execute in this environment because
`opencode auth list` returned `No authenticated integrations`
(`provider.no-route: Model unavailable: deepseek/deepseek-flash`). Once OpenCode
provider auth is active, run:

```bash
python3 bench/run.py --arm shell probe interactive --model deepseek/deepseek-flash#high
```

## Verdict

1. **Ordinary logic bugs and C/C++ tasks:** `shell` won Round 1 on wall time
   (33.80s), tool calls (13), cache-read tokens (180k), and cost (`$0.00721`).
   `gdb -batch` already handles one-shot native attach cleanly.
2. **Interactive multi-turn stepping for agents:** Consistently the slowest and
   most expensive arm (`68.84s`, `33` tools, `519k` cache-read tokens,
   `$0.01024`). Its primary role in `mcp-dap-router` is as a finished,
   formally-modeled multi-adapter reference implementation rather than a
   daily-driver agent speedup.
3. **One-shot `dapctl probe`:** Narrow practical niche — live inspection on
   managed runtimes without a native batch CLI (`.NET` via `netcoredbg`, Bun via
   `bun-dap`). Round 2's live sweep remains the final empirical check on that
   niche.
4. **`bun-dap`:** Highest standalone practical utility today — fills a real gap
   for human Neovim, Helix, and Zed users while Bun lacks a standalone DAP
   binary, independent of the AI-agent thesis.
